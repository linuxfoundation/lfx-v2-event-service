// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package cvent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
)

const (
	eventID    = "6b0e14bf-42c2-4621-a35c-9d0b3eeb8042"
	contactID  = "1f6e0c2a-5b7d-4c8e-9a0b-3d2e1f4c5a6b"
	itemID     = "b293b391-7fa0-46b9-bd66-01d3e0b2814d"
	typeID     = "50221cf5-5496-4c34-9ec0-3b52b1bf1204"
	pathID     = "896e8b55-7fee-49ee-9e75-5c50cf250074"
	attendeeID = "6b741040-0000-4000-8000-000000000001"
	questionID = "11111111-1111-1111-1111-111111111111"
)

// fakeCvent serves a token endpoint and API routes handled by api.
type fakeCvent struct {
	tokenCalls atomic.Int32
	expiresIn  float64
	tokenDelay time.Duration

	mu    sync.Mutex
	calls []string
	auth  []string
	sent  []time.Time // arrival of every request, token requests included
	api   func(w http.ResponseWriter, r *http.Request, n int)
	// tokenBody, when set, answers token requests instead.
	tokenBody func(w http.ResponseWriter)
}

func (f *fakeCvent) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.sent = append(f.sent, time.Now())
	f.mu.Unlock()
	if r.URL.Path == "/ea/oauth2/token" {
		n := f.tokenCalls.Add(1)
		time.Sleep(f.tokenDelay)
		if f.tokenBody != nil {
			f.tokenBody(w)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"access_token": "tok-" + string(rune('0'+n)), "expires_in": f.expiresIn})
		return
	}
	f.mu.Lock()
	f.calls = append(f.calls, r.Method+" "+r.URL.RequestURI())
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	n := len(f.calls)
	f.mu.Unlock()
	f.api(w, r, n)
}

func (f *fakeCvent) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func newTestClient(t *testing.T, api func(w http.ResponseWriter, r *http.Request, n int)) (*Client, *fakeCvent, *[]time.Duration) {
	t.Helper()
	fake := &fakeCvent{api: api, expiresIn: 3600}
	srv := httptest.NewTLSServer(fake)
	t.Cleanup(srv.Close)
	c, err := New(Config{
		ClientID:          "id",
		ClientSecret:      "secret",
		BaseURL:           srv.URL + "/ea/",
		Timeout:           time.Second,
		RequestsPerSecond: 1000,
		HTTPClient:        srv.Client(),
	})
	require.NoError(t, err)
	var mu sync.Mutex
	slept := &[]time.Duration{}
	c.sleep = func(_ context.Context, d time.Duration) error {
		mu.Lock()
		defer mu.Unlock()
		*slept = append(*slept, d)
		return nil
	}
	return c, fake, slept
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func event(w http.ResponseWriter, _ *http.Request, _ int) {
	writeJSON(w, http.StatusOK, map[string]any{"id": eventID, "title": "Test"})
}

func newAttendee() NewAttendee {
	return NewAttendee{
		EventID:            eventID,
		ContactID:          contactID,
		AdmissionItemID:    itemID,
		RegistrationTypeID: typeID,
		RegistrationPathID: pathID,
	}
}

// captureLogs sends the default logger to a buffer for the rest of the test.
func captureLogs(t *testing.T) *strings.Builder {
	t.Helper()
	var logs strings.Builder
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &logs
}

func reason(t *testing.T, err error) Reason {
	t.Helper()
	var e *Error
	require.ErrorAs(t, err, &e)
	return e.Reason
}

func TestNewRequiresHTTPSAndCredentials(t *testing.T) {
	valid := Config{BaseURL: "https://api-platform.cvent.com/ea", ClientID: "id", ClientSecret: "s", Timeout: time.Second, RequestsPerSecond: 5}
	c, err := New(valid)
	require.NoError(t, err)
	assert.Equal(t, "https://api-platform.cvent.com/ea/oauth2/token", c.tokenURL, "the token URL follows the regional host")

	for name, change := range map[string]func(*Config){
		"http":         func(c *Config) { c.BaseURL = "http://api-platform.cvent.com/ea" },
		"no secret":    func(c *Config) { c.ClientSecret = "" },
		"no timeout":   func(c *Config) { c.Timeout = 0 },
		"no rate":      func(c *Config) { c.RequestsPerSecond = 0 },
		"query in URL": func(c *Config) { c.BaseURL += "?x=1" },
	} {
		cfg := valid
		change(&cfg)
		_, err := New(cfg)
		assert.Error(t, err, name)
	}
}

func TestTokenIsSharedAndReused(t *testing.T) {
	c, fake, _ := newTestClient(t, event)
	fake.tokenDelay = 50 * time.Millisecond

	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			_, err := c.GetEvent(context.Background(), eventID)
			assert.NoError(t, err)
		})
	}
	wg.Wait()
	_, err := c.GetEvent(context.Background(), eventID)
	require.NoError(t, err)

	assert.EqualValues(t, 1, fake.tokenCalls.Load(), "concurrent callers share one token fetch")
}

func TestTokenFetchSurvivesACallerGivingUp(t *testing.T) {
	c, fake, _ := newTestClient(t, event)
	fake.tokenDelay = 100 * time.Millisecond

	impatient, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		time.Sleep(5 * time.Millisecond)
		_, err := c.GetEvent(context.Background(), eventID)
		done <- err
	}()
	_, err := c.GetEvent(impatient, eventID)

	assert.Error(t, err)
	assert.NoError(t, <-done, "the shared fetch is not cancelled with the first caller")
	assert.EqualValues(t, 1, fake.tokenCalls.Load())
}

func TestTokenIsRenewedBeforeItExpires(t *testing.T) {
	c, fake, _ := newTestClient(t, event)
	fake.expiresIn = 150 // renewed 60s early, so it is good for 90s
	now := time.Now()
	c.now = func() time.Time { return now }

	_, err := c.GetEvent(context.Background(), eventID)
	require.NoError(t, err)
	now = now.Add(91 * time.Second)
	_, err = c.GetEvent(context.Background(), eventID)
	require.NoError(t, err)

	assert.EqualValues(t, 2, fake.tokenCalls.Load())
}

func TestReadRetriesOnceWithAFreshTokenAfter401(t *testing.T) {
	c, fake, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, n int) {
		if n == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		event(w, r, n)
	})

	_, err := c.GetEvent(context.Background(), eventID)

	require.NoError(t, err)
	assert.EqualValues(t, 2, fake.tokenCalls.Load())
	assert.Equal(t, []string{"Bearer tok-1", "Bearer tok-2"}, fake.auth)

	always, alwaysFake, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	_, err = always.GetEvent(context.Background(), eventID)
	assert.Equal(t, ReasonUnauthorized, reason(t, err))
	assert.Equal(t, 2, alwaysFake.callCount(), "only one refresh")
}

func TestInvalidateKeepsANewerToken(t *testing.T) {
	cache := &MemoryTokenCache{}
	ctx := context.Background()
	require.NoError(t, cache.Put(ctx, Token{Value: "new"}))

	require.NoError(t, cache.Invalidate(ctx, "old"))
	tok, ok, _ := cache.Get(ctx)
	assert.True(t, ok)
	assert.Equal(t, "new", tok.Value)

	require.NoError(t, cache.Invalidate(ctx, "new"))
	_, ok, _ = cache.Get(ctx)
	assert.False(t, ok)
}

func TestReadRateLimitFollowsCventBackoff(t *testing.T) {
	c, fake, slept := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"message": "Too Many Requests"})
	})

	_, err := c.GetEvent(context.Background(), eventID)

	assert.Equal(t, ReasonRateLimited, reason(t, err))
	assert.Equal(t, readMaxAttempts, fake.callCount(), "five attempts in all")
	require.Len(t, *slept, readMaxAttempts-1)
	for i, base := range []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second} {
		d := (*slept)[i]
		assert.True(t, d > base && d <= base+time.Second, "delay %d is %s, want %s plus 1-1000ms", i, d, base)
	}
}

func TestReadRateLimitRecovers(t *testing.T) {
	c, fake, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, n int) {
		if n == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		event(w, r, n)
	})

	_, err := c.GetEvent(context.Background(), eventID)

	require.NoError(t, err)
	assert.Equal(t, 2, fake.callCount())
}

func TestDailyQuotaIsNotRetried(t *testing.T) {
	c, fake, slept := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"message": "Limit Exceeded"})
	})

	_, err := c.GetEvent(context.Background(), eventID)

	assert.Equal(t, ReasonQuotaExhausted, reason(t, err))
	assert.Equal(t, 1, fake.callCount())
	assert.Empty(t, *slept)
}

func TestServerErrorIsRetriedForReadsOnly(t *testing.T) {
	failing := func(w http.ResponseWriter, _ *http.Request, _ int) { w.WriteHeader(http.StatusBadGateway) }

	reads, readFake, _ := newTestClient(t, failing)
	_, err := reads.GetEvent(context.Background(), eventID)
	assert.Equal(t, ReasonServerError, reason(t, err))
	assert.Equal(t, transientMaxAttempts, readFake.callCount())

	writes, writeFake, _ := newTestClient(t, failing)
	_, err = writes.CreateAttendee(context.Background(), newAttendee())
	assert.Equal(t, ReasonOutcomeUnknown, reason(t, err), "a write that may have been processed is unknown")
	assert.Equal(t, 1, writeFake.callCount(), "and never replayed")
}

func TestWritesAreSentOnce(t *testing.T) {
	cases := map[string]struct {
		handler func(w http.ResponseWriter, r *http.Request, n int)
		want    Reason
	}{
		"per-second 429": {
			handler: func(w http.ResponseWriter, _ *http.Request, _ int) { w.WriteHeader(http.StatusTooManyRequests) },
			want:    ReasonRateLimited,
		},
		"401": {
			handler: func(w http.ResponseWriter, _ *http.Request, _ int) { w.WriteHeader(http.StatusUnauthorized) },
			want:    ReasonUnauthorized,
		},
		"400": {
			handler: func(w http.ResponseWriter, _ *http.Request, _ int) { w.WriteHeader(http.StatusBadRequest) },
			want:    ReasonRejected,
		},
		"unreadable 2xx": {
			handler: func(w http.ResponseWriter, _ *http.Request, _ int) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("<html>"))
			},
			want: ReasonOutcomeUnknown,
		},
		"timeout": {
			handler: func(_ http.ResponseWriter, r *http.Request, _ int) {
				select {
				case <-r.Context().Done():
				case <-time.After(2 * time.Second):
				}
			},
			want: ReasonOutcomeUnknown,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c, fake, slept := newTestClient(t, tc.handler)
			c.http.Timeout = 200 * time.Millisecond

			_, err := c.CreateAttendee(context.Background(), newAttendee())

			assert.Equal(t, tc.want, reason(t, err))
			assert.Equal(t, 1, fake.callCount())
			assert.Empty(t, *slept)
		})
	}
}

func TestReadTimeoutIsRetriedThenReported(t *testing.T) {
	c, fake, _ := newTestClient(t, func(_ http.ResponseWriter, r *http.Request, _ int) {
		<-r.Context().Done()
	})
	c.http.Timeout = 50 * time.Millisecond

	_, err := c.GetEvent(context.Background(), eventID)

	assert.Equal(t, ReasonNetwork, reason(t, err))
	assert.Equal(t, transientMaxAttempts, fake.callCount())
}

func TestCreateAttendeeSendsTheProvenShape(t *testing.T) {
	var got []map[string]any
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &got)
		writeJSON(w, http.StatusMultiStatus, []any{map[string]any{"status": 201, "data": map[string]any{"id": attendeeID}}})
	})
	a := newAttendee()
	a.Answers = []Answer{{QuestionID: questionID, Values: []string{"Vegetarian"}}}
	a.ReferenceID = "utm_source=sharekit"

	id, err := c.CreateAttendee(context.Background(), a)

	require.NoError(t, err)
	assert.Equal(t, attendeeID, id)
	require.Len(t, got, 1, "Cvent takes an array")
	assert.Equal(t, "Accepted", got[0]["status"])
	assert.Equal(t, false, got[0]["sendEmail"])
	assert.Equal(t, "utm_source=sharekit", got[0]["referenceId"])
	assert.Equal(t, []any{map[string]any{"question": map[string]any{"id": questionID}, "value": []any{"Vegetarian"}}}, got[0]["answers"])
	assert.Equal(t, map[string]any{"id": pathID}, got[0]["registrationPath"])
}

func TestMultiStatusItemResults(t *testing.T) {
	cases := map[string]struct {
		items []any
		want  Reason
	}{
		"item 400 is rejected": {
			items: []any{map[string]any{"status": 400, "message": "Invalid answer 'Vegetarian' for a@b.org"}},
			want:  ReasonItemRejected,
		},
		"item 400 with null data is rejected": {
			items: []any{map[string]any{"status": 400, "data": nil}},
			want:  ReasonItemRejected,
		},
		"item 400 with data that is not an object is not read": {
			items: []any{map[string]any{"status": 400, "data": "x"}},
			want:  ReasonOutcomeUnknown,
		},
		"item 2xx with a number id is not read": {
			items: []any{map[string]any{"status": 201, "data": map[string]any{"id": 123}}},
			want:  ReasonOutcomeUnknown,
		},
		"item 2xx with null data may have been created": {
			items: []any{map[string]any{"status": 201, "data": nil}},
			want:  ReasonOutcomeUnknown,
		},
		"item that is not an object is not read": {
			items: []any{"created"},
			want:  ReasonOutcomeUnknown,
		},
		"item 500 may have been created": {
			items: []any{map[string]any{"status": 500}},
			want:  ReasonOutcomeUnknown,
		},
		"item 2xx without an id may have been created": {
			items: []any{map[string]any{"status": 201}},
			want:  ReasonOutcomeUnknown,
		},
		"no items": {
			items: []any{},
			want:  ReasonOutcomeUnknown,
		},
		"unexpected item count": {
			items: []any{
				map[string]any{"status": 201, "data": map[string]any{"id": attendeeID}},
				map[string]any{"status": 201, "data": map[string]any{"id": attendeeID}},
			},
			want: ReasonOutcomeUnknown,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeJSON(w, http.StatusMultiStatus, tc.items)
			})
			logs := captureLogs(t)
			a := newAttendee()
			a.Answers = []Answer{{QuestionID: questionID, Values: []string{"Vegetarian"}}}

			_, err := c.CreateAttendee(context.Background(), a)

			assert.Equal(t, tc.want, reason(t, err))
			assert.NotContains(t, logs.String(), "Vegetarian", "upstream messages are not logged")
			assert.NotContains(t, logs.String(), "a@b.org")
		})
	}
}

func TestFilterValuesAreQuotedAndKeptOutOfLogs(t *testing.T) {
	c, fake, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{
			map[string]any{"id": contactID, "email": "O'Brien@Example.org"},
			map[string]any{"id": "other", "email": "someone-else@example.org"},
		}})
	})

	contacts, err := c.ListContactsByEmail(context.Background(), "o'brien@example.org")

	require.NoError(t, err)
	assert.Equal(t, "GET /ea/contacts?filter=email%20eq%20%27o%27%27brien%40example.org%27", fake.calls[0])
	require.Len(t, contacts, 1, "a contact with a different email is not returned")
	assert.Equal(t, contactID, contacts[0].ID)

	failing, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.WriteHeader(http.StatusBadGateway)
	})
	logs := captureLogs(t)
	_, err = failing.ListContactsByEmail(context.Background(), "o'brien@example.org")
	assert.Equal(t, ReasonServerError, reason(t, err))
	assert.Contains(t, logs.String(), "cvent_path=/contacts ")
	assert.NotContains(t, strings.ToLower(logs.String()), "brien", "filter values are not logged")
	assert.NotContains(t, logs.String(), "tok-", "tokens are not logged")
}

func TestListFollowsEveryPage(t *testing.T) {
	c, fake, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		next := ""
		if r.URL.Query().Get("token") == "" {
			next = "page-2"
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"data":   []any{map[string]any{"id": itemID, "name": "Admission " + r.URL.Query().Get("token")}},
			"paging": map[string]any{"nextToken": next},
		})
	})

	items, err := c.ListAdmissionItems(context.Background(), eventID)

	require.NoError(t, err)
	assert.Len(t, items, 2)
	assert.Contains(t, fake.calls[1], "&token=page-2")
}

func TestIncompleteListsAreNeverReturned(t *testing.T) {
	cases := map[string]func(w http.ResponseWriter, r *http.Request, n int){
		"a later page fails": func(w http.ResponseWriter, _ *http.Request, n int) {
			if n > 1 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"data":   []any{map[string]any{"id": itemID, "name": "Admission"}},
				"paging": map[string]any{"nextToken": "page-2"},
			})
		},
		"a page has no data": func(w http.ResponseWriter, _ *http.Request, n int) {
			if n > 1 {
				writeJSON(w, http.StatusOK, map[string]any{})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"data":   []any{map[string]any{"id": itemID, "name": "Admission"}},
				"paging": map[string]any{"nextToken": "page-2"},
			})
		},
		"a page token repeats": func(w http.ResponseWriter, _ *http.Request, _ int) {
			writeJSON(w, http.StatusOK, map[string]any{
				"data":   []any{map[string]any{"id": itemID, "name": "Admission"}},
				"paging": map[string]any{"nextToken": "same"},
			})
		},
		"the list never ends": func(w http.ResponseWriter, _ *http.Request, n int) {
			writeJSON(w, http.StatusOK, map[string]any{
				"data":   []any{map[string]any{"id": itemID, "name": "Admission"}},
				"paging": map[string]any{"nextToken": "page-" + strings.Repeat("x", n)},
			})
		},
	}
	for name, handler := range cases {
		t.Run(name, func(t *testing.T) {
			c, _, _ := newTestClient(t, handler)

			items, err := c.ListAdmissionItems(context.Background(), eventID)

			assert.Error(t, err)
			assert.Nil(t, items)
		})
	}
}

func TestFeeItemsAreNeverGuessed(t *testing.T) {
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, n int) {
		fee := map[string]any{"id": "fee-1", "name": "Attendee", "product": map[string]any{"id": itemID}}
		if n > 1 {
			fee["amount"] = 0
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{fee}})
	})

	_, err := c.ListFeeItems(context.Background(), eventID)
	assert.Equal(t, ReasonBadResponse, reason(t, err), "a fee without an amount is not free")

	fees, err := c.ListFeeItems(context.Background(), eventID)
	require.NoError(t, err)
	require.Len(t, fees, 1)
	assert.Empty(t, fees[0].Currency, "a missing currency is not assumed")
	assert.Nil(t, fees[0].Active, "a missing active flag is not assumed")
}

func TestFeeRegistrationTypesAreReadOrTheReadFails(t *testing.T) {
	const sponsor = "d72be681-6c46-43f9-92c2-523a71656f46"
	tests := []struct {
		name  string
		types any // nil leaves the field out
		want  []string
		fails bool
	}{
		{"absent: every type", nil, nil, false},
		{"null: every type", "null", nil, false},
		{"empty: every type", []any{}, []string{}, false},
		{"listed", []any{sponsor}, []string{sponsor}, false},
		{"not a list", map[string]any{"id": sponsor}, nil, true},
		{"objects, not IDs", []any{map[string]any{"id": sponsor}}, nil, true},
		{"not an ID", []any{"Sponsor"}, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
				fee := map[string]any{"id": "fee-1", "name": "Sponsor", "amount": 10, "currency": "USD",
					"active": true, "product": map[string]any{"id": itemID}}
				switch tt.types {
				case nil:
				case "null":
					fee["registrationTypes"] = nil
				default:
					fee["registrationTypes"] = tt.types
				}
				writeJSON(w, http.StatusOK, map[string]any{"data": []any{fee}})
			})

			fees, err := c.ListFeeItems(context.Background(), eventID)
			if tt.fails {
				assert.Equal(t, ReasonBadResponse, reason(t, err), "a fee is never taken to apply to fewer types")
				return
			}
			require.NoError(t, err)
			require.Len(t, fees, 1)
			assert.Equal(t, tt.want, fees[0].RegistrationTypeIDs)
		})
	}
}

func TestQuestionsCarryTheirObservedTagAndChoices(t *testing.T) {
	const choiceQ = "22222222-2222-2222-2222-222222222222"
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		switch r.URL.Path {
		case "/ea/event-questions":
			writeJSON(w, http.StatusOK, map[string]any{"data": []any{
				map[string]any{"id": questionID, "text": "Badge photo", "type": "FileUpload", "tag": "required"},
				map[string]any{"id": choiceQ, "text": "Dietary", "type": "SingleChoice", "tag": []any{"unexpected"}},
			}})
		case "/ea/event-questions/" + questionID + "/choices":
			w.WriteHeader(http.StatusNotFound)
		default:
			writeJSON(w, http.StatusOK, map[string]any{"data": []any{
				map[string]any{"id": "c-1", "text": "Vegan"}, map[string]any{"text": "Other"},
			}})
		}
	})

	questions, err := c.ListQuestions(context.Background(), eventID)

	require.NoError(t, err)
	require.Len(t, questions, 2)
	assert.Equal(t, "required", questions[0].Tag)
	assert.Empty(t, questions[0].Choices, "a question without choices is not a failed read")
	assert.True(t, questions[0].ChoicesNotFound, "but the caller can tell it apart")
	assert.False(t, questions[1].ChoicesNotFound)
	assert.Empty(t, questions[1].Tag, "an unexpected tag shape is ignored, not fatal")
	assert.Equal(t, []Choice{{ID: "c-1", Text: "Vegan"}, {Text: "Other"}}, questions[1].Choices)
}

func TestTextQuestionsSpendNoChoicesRead(t *testing.T) {
	const (
		oneLine    = "33333333-3333-3333-3333-333333333333"
		commentBox = "44444444-4444-4444-4444-444444444444"
		choiceQ    = "55555555-5555-5555-5555-555555555555"
	)
	var choiceReads []string
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		if r.URL.Path == "/ea/event-questions" {
			writeJSON(w, http.StatusOK, map[string]any{"data": []any{
				map[string]any{"id": oneLine, "text": "Job title", "type": "OpenEndedTextOneLine"},
				map[string]any{"id": commentBox, "text": "Anything else?", "type": "OpenEndedTextCommentBox"},
				map[string]any{"id": choiceQ, "text": "Dietary", "type": "MultiChoice"},
			}})
			return
		}
		choiceReads = append(choiceReads, r.URL.Path)
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{map[string]any{"id": "c-1", "text": "Vegan"}}})
	})

	questions, err := c.ListQuestions(context.Background(), eventID)

	require.NoError(t, err)
	require.Len(t, questions, 3)
	assert.Equal(t, []string{"/ea/event-questions/" + choiceQ + "/choices"}, choiceReads,
		"only the choice question's choices are read")
	for _, q := range questions[:2] {
		assert.Empty(t, q.Choices)
		assert.False(t, q.ChoicesNotFound, "the same as the empty list Cvent answers, so the form revision is unchanged")
	}
	assert.Equal(t, []Choice{{ID: "c-1", Text: "Vegan"}}, questions[2].Choices)
}

func TestAttendeesForAnotherContactOrEventAreIgnored(t *testing.T) {
	const otherEvent = "99999999-9999-9999-9999-999999999999"
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{
			map[string]any{"id": "a-1", "confirmationNumber": "F7NXDLNVHF9",
				"event": map[string]any{"id": strings.ToUpper(eventID)}, "contact": map[string]any{"id": strings.ToUpper(contactID)}},
			map[string]any{"id": "a-2", "confirmationNumber": "OTHER",
				"event": map[string]any{"id": eventID}, "contact": map[string]any{"id": "someone-else"}},
			map[string]any{"id": "a-3", "confirmationNumber": "OTHER-EVENT",
				"event": map[string]any{"id": otherEvent}, "contact": map[string]any{"id": contactID}},
		}})
	})

	attendees, err := c.ListAttendeesForContact(context.Background(), eventID, contactID)

	require.NoError(t, err)
	require.Len(t, attendees, 1, "matched case-insensitively; other contacts and events dropped")
	assert.Equal(t, "F7NXDLNVHF9", attendees[0].ConfirmationNumber)
}

func TestEventAttendeesAreTheEventsAcceptedOnes(t *testing.T) {
	const otherEvent = "99999999-9999-9999-9999-999999999999"
	c, fake, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{
			map[string]any{"id": "a-1", "confirmationNumber": "F7NXDLNVHF9", "status": "Accepted",
				"event": map[string]any{"id": strings.ToUpper(eventID)}, "contact": map[string]any{"id": contactID, "sourceId": "jdoe"}},
			map[string]any{"id": "a-2", "status": "Cancelled",
				"event": map[string]any{"id": eventID}, "contact": map[string]any{"id": contactID}},
			map[string]any{"id": "a-3", "status": "Accepted",
				"event": map[string]any{"id": otherEvent}, "contact": map[string]any{"id": contactID}},
			map[string]any{"id": "a-4", "status": "ACCEPTED",
				"event": map[string]any{"id": eventID}, "contact": map[string]any{"id": contactID}},
		}})
	})

	attendees, err := c.ListEventAttendees(context.Background(), eventID)

	require.NoError(t, err)
	require.Len(t, attendees, 2, "a filter Cvent ignored cannot return other statuses or events")
	assert.Equal(t, "a-1", attendees[0].ID)
	assert.Equal(t, "a-4", attendees[1].ID, "the status in any case, as elsewhere")
	assert.Equal(t, "jdoe", attendees[0].ContactSourceID, "the embedded contact's sourceId")
	assert.Contains(t, fake.calls[0], "/ea/attendees?filter=event.id%20eq%20%27"+eventID+"%27%20and%20status%20eq%20%27Accepted%27&limit=200")
}

func TestAnEventAttendeeWithoutEventOrStatusIsABadResponse(t *testing.T) {
	for _, attendee := range []map[string]any{
		{"id": "a-1", "status": "Accepted"},
		{"id": "a-1", "event": map[string]any{"id": eventID}},
		{"status": "Accepted", "event": map[string]any{"id": eventID}},
	} {
		c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
			writeJSON(w, http.StatusOK, map[string]any{"data": []any{attendee}})
		})
		_, err := c.ListEventAttendees(context.Background(), eventID)
		assert.Equal(t, ReasonBadResponse, reason(t, err), "%v", attendee)
	}
	c, _, _ := newTestClient(t, nil)
	_, err := c.ListEventAttendees(context.Background(), "not-an-id")
	assert.Equal(t, ReasonInvalidInput, reason(t, err))
}

func TestOrdersWithoutReadableAmountsAreNeverAZeroBalance(t *testing.T) {
	c, fake, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, n int) {
		order := map[string]any{"id": "o-1", "attendee": map[string]any{"id": attendeeID}, "amountOrdered": 0, "amountPaid": 0}
		if n == 2 {
			order["amountDue"] = 0
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{
			order,
			map[string]any{"id": "o-2", "attendee": map[string]any{"id": "someone-else"}, "amountOrdered": 5, "amountPaid": 0, "amountDue": 5},
		}})
	})

	_, err := c.ListOrdersForAttendee(context.Background(), eventID, attendeeID)
	assert.Equal(t, ReasonBadResponse, reason(t, err), "a missing amountDue is not read as 0")

	orders, err := c.ListOrdersForAttendee(context.Background(), eventID, attendeeID)
	require.NoError(t, err)
	require.Len(t, orders, 1, "another attendee's order is dropped")
	assert.Equal(t, 0.0, orders[0].AmountDue)
	assert.Contains(t, fake.calls[0], "/ea/events/"+eventID+"/orders?filter=attendee.id%20eq%20%27"+attendeeID+"%27")
}

func TestInvalidInputMakesNoCalls(t *testing.T) {
	c, fake, _ := newTestClient(t, event)

	_, err := c.GetEvent(context.Background(), "../contacts")
	assert.Equal(t, ReasonInvalidInput, reason(t, err))

	a := newAttendee()
	a.Answers = []Answer{{QuestionID: "not-an-id", Values: []string{"x"}}}
	_, err = c.CreateAttendee(context.Background(), a)
	assert.Equal(t, ReasonInvalidInput, reason(t, err))

	a = newAttendee()
	a.ReferenceID = strings.Repeat("u", MaxReferenceIDLength+1)
	_, err = c.CreateAttendee(context.Background(), a)
	assert.Equal(t, ReasonInvalidInput, reason(t, err))

	assert.Zero(t, fake.callCount())
	assert.Zero(t, fake.tokenCalls.Load())
}

func TestContactsAreListedBySourceID(t *testing.T) {
	c, fake, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{
			map[string]any{"id": contactID, "email": "old@example.org", "sourceId": "jdoe"},
			map[string]any{"id": "other", "email": "jdoe@example.org", "sourceId": "JDoe"},
		}})
	})

	contacts, err := c.ListContactsBySourceID(context.Background(), "jdoe")

	require.NoError(t, err)
	assert.Equal(t, "GET /ea/contacts?filter=sourceId%20eq%20%27jdoe%27", fake.calls[0])
	require.Len(t, contacts, 1, "only an exact sourceId match is returned, whatever its email")
	assert.Equal(t, contactID, contacts[0].ID)
}

func TestContactsSayWhetherTheyHaveBothNames(t *testing.T) {
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{
			map[string]any{"id": "a", "email": "j@example.org", "sourceId": "jdoe", "firstName": "Jane", "lastName": "Doe"},
			map[string]any{"id": "b", "email": "j@example.org", "sourceId": "jdoe", "firstName": "Jane"},
			map[string]any{"id": "c", "email": "j@example.org", "sourceId": "jdoe", "firstName": " ", "lastName": "Doe"},
		}})
	})

	contacts, err := c.ListContactsBySourceID(context.Background(), "jdoe")

	require.NoError(t, err)
	require.Len(t, contacts, 3)
	assert.True(t, contacts[0].Named)
	assert.False(t, contacts[1].Named, "Cvent refuses to register a contact without a last name")
	assert.False(t, contacts[2].Named, "a blank name is no name")
}

func TestLookupsWithoutIdentityFailInsteadOfLookingEmpty(t *testing.T) {
	cases := map[string]struct {
		item   map[string]any
		lookup func(c *Client) error
	}{
		"contact without id": {
			item: map[string]any{"email": "o'brien@example.org"},
			lookup: func(c *Client) error {
				_, err := c.ListContactsByEmail(context.Background(), "o'brien@example.org")
				return err
			},
		},
		"contact without email": {
			item: map[string]any{"id": contactID},
			lookup: func(c *Client) error {
				_, err := c.ListContactsByEmail(context.Background(), "o'brien@example.org")
				return err
			},
		},
		"contact without source id": {
			item: map[string]any{"id": contactID, "email": "o'brien@example.org"},
			lookup: func(c *Client) error {
				_, err := c.ListContactsBySourceID(context.Background(), "jdoe")
				return err
			},
		},
		"attendee without contact": {
			item: map[string]any{"id": attendeeID, "event": map[string]any{"id": eventID}},
			lookup: func(c *Client) error {
				_, err := c.ListAttendeesForContact(context.Background(), eventID, contactID)
				return err
			},
		},
		"attendee without event": {
			item: map[string]any{"id": attendeeID, "contact": map[string]any{"id": contactID}},
			lookup: func(c *Client) error {
				_, err := c.ListAttendeesForContact(context.Background(), eventID, contactID)
				return err
			},
		},
		"order without attendee id": {
			item: map[string]any{"id": "o-1", "attendee": map[string]any{"id": ""}, "amountOrdered": 0, "amountPaid": 0, "amountDue": 0},
			lookup: func(c *Client) error {
				_, err := c.ListOrdersForAttendee(context.Background(), eventID, attendeeID)
				return err
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeJSON(w, http.StatusOK, map[string]any{"data": []any{tc.item}})
			})

			assert.Equal(t, ReasonBadResponse, reason(t, tc.lookup(c)))
		})
	}
}

func TestReadCutOffAfterHeadersIsRetried(t *testing.T) {
	c, fake, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, n int) {
		if n == 1 {
			// Promise more than is sent: the server then closes the connection.
			w.Header().Set("Content-Length", "1000")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":`))
			return
		}
		event(w, r, n)
	})

	_, err := c.GetEvent(context.Background(), eventID)

	require.NoError(t, err)
	assert.Equal(t, 2, fake.callCount())

	malformed, malformedFake, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<html>"))
	})
	_, err = malformed.GetEvent(context.Background(), eventID)
	assert.Equal(t, ReasonBadResponse, reason(t, err), "a complete but malformed body is not retried")
	assert.Equal(t, 1, malformedFake.callCount())
}

func TestUnreadableTokenIsAnOutageNotBadData(t *testing.T) {
	for name, tc := range map[string]struct {
		body   func(w http.ResponseWriter)
		reason Reason
	}{
		"cut off": {func(w http.ResponseWriter) {
			w.Header().Set("Content-Length", "1000")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"access_token":`))
		}, ReasonNetwork},
		"malformed": {func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<html>"))
		}, ReasonServerError},
	} {
		t.Run(name, func(t *testing.T) {
			c, fake, _ := newTestClient(t, event)
			fake.tokenBody = tc.body

			_, err := c.GetEvent(context.Background(), eventID)

			assert.Equal(t, tc.reason, reason(t, err), "callers must not take it for unreadable event data")
			assert.Zero(t, fake.callCount())
		})
	}
}

// lateCache misses on its first read, as for a caller that checked just
// before another caller's fetch stored a token.
type lateCache struct {
	MemoryTokenCache
	reads atomic.Int32
}

func (l *lateCache) Get(ctx context.Context) (Token, bool, error) {
	if l.reads.Add(1) == 1 {
		return Token{}, false, nil
	}
	return l.MemoryTokenCache.Get(ctx)
}

func TestTokenIsRecheckedBeforeFetching(t *testing.T) {
	c, fake, _ := newTestClient(t, event)
	cache := &lateCache{}
	require.NoError(t, cache.Put(context.Background(), Token{Value: "tok-cached", ExpiresAt: time.Now().Add(time.Hour)}))
	c.tokens = cache

	_, err := c.GetEvent(context.Background(), eventID)

	require.NoError(t, err)
	assert.Zero(t, fake.tokenCalls.Load(), "the token stored meanwhile is used")
	assert.Equal(t, []string{"Bearer tok-cached"}, fake.auth)
}

func TestChoicesPageVanishingFailsTheRead(t *testing.T) {
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		switch {
		case r.URL.Path == "/ea/event-questions":
			writeJSON(w, http.StatusOK, map[string]any{"data": []any{
				map[string]any{"id": questionID, "text": "Dietary", "type": "SingleChoice"},
			}})
		case r.URL.Query().Get("token") == "":
			writeJSON(w, http.StatusOK, map[string]any{
				"data":   []any{map[string]any{"id": "c-1", "text": "Vegan"}},
				"paging": map[string]any{"nextToken": "page-2"},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	questions, err := c.ListQuestions(context.Background(), eventID)

	assert.Equal(t, ReasonBadResponse, reason(t, err), "choices already read are not dropped as 'no choices'")
	assert.Nil(t, questions)
}

func TestCreateContactSendsOptionalFieldsOnlyWhenSet(t *testing.T) {
	for name, tc := range map[string]struct {
		contact NewContact
		want    map[string]any
	}{
		"all fields": {
			NewContact{Email: "ada@example.org", FirstName: "Ada", LastName: "Lovelace", SourceID: "lfid-user",
				Company: "Analytical Engines", Title: "Programmer", WorkAddress: Address{Address1: "12 St James's Sq",
					Address2: "Floor 2", City: "London", RegionCode: "LND", PostalCode: "SW1Y 4JH", CountryCode: "GB"}},
			map[string]any{"email": "ada@example.org", "firstName": "Ada", "lastName": "Lovelace", "sourceId": "lfid-user",
				"company": "Analytical Engines", "title": "Programmer", "workAddress": map[string]any{
					"address1": "12 St James's Sq", "address2": "Floor 2", "city": "London", "regionCode": "LND",
					"postalCode": "SW1Y 4JH", "countryCode": "GB"}},
		},
		"partial address": {
			NewContact{Email: "ada@example.org", SourceID: "lfid-user", WorkAddress: Address{City: "London", CountryCode: "GB"}},
			map[string]any{"email": "ada@example.org", "sourceId": "lfid-user",
				"workAddress": map[string]any{"city": "London", "countryCode": "GB"}},
		},
		"email and source id only": {
			NewContact{Email: "ada@example.org", SourceID: "lfid-user"},
			map[string]any{"email": "ada@example.org", "sourceId": "lfid-user"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var got []map[string]any
			c, fake, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, _ int) {
				body, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(body, &got)
				writeJSON(w, http.StatusMultiStatus, []any{map[string]any{"status": 201, "data": map[string]any{"id": contactID}}})
			})

			id, err := c.CreateContact(context.Background(), tc.contact)

			require.NoError(t, err)
			assert.Equal(t, contactID, id)
			assert.Equal(t, "POST /ea/contacts", fake.calls[0])
			assert.Equal(t, []map[string]any{tc.want}, got, "empty optional fields are left out, not sent blank")
		})
	}
}

func TestGetAttendee(t *testing.T) {
	c, fake, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, n int) {
		if n == 2 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id": attendeeID, "confirmationNumber": "F7NXDLNVHF9", "referenceId": "utm_source=x",
			"status": "Accepted", "event": map[string]any{"id": eventID}, "contact": map[string]any{"id": contactID},
			"admissionItem": map[string]any{"id": itemID, "name": "General"}, "guest": true,
		})
	})

	a, err := c.GetAttendee(context.Background(), attendeeID)
	require.NoError(t, err)
	assert.Equal(t, &Attendee{
		ID: attendeeID, ConfirmationNumber: "F7NXDLNVHF9", EventID: eventID, ContactID: contactID,
		ReferenceID: "utm_source=x", Status: "Accepted", AdmissionItemID: itemID, AdmissionItemName: "General",
		Guest: true,
	}, a)

	_, err = c.GetAttendee(context.Background(), attendeeID)
	assert.Equal(t, ReasonNotFound, reason(t, err), "a fresh attendee may not be readable yet")
	assert.Equal(t, 2, fake.callCount(), "a 404 is not retried here; the caller polls")
}

func TestGetContact(t *testing.T) {
	c, fake, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, n int) {
		switch n {
		case 1:
			assert.Equal(t, "/ea/contacts/"+contactID, r.URL.Path)
			writeJSON(w, http.StatusOK, map[string]any{"id": contactID, "email": "jane@example.com",
				"sourceId": "jdoe", "firstName": "Jane", "lastName": "Doe", "company": "Acme", "title": "CTO",
				"workAddress": map[string]any{"address1": "1 Main St", "address2": "Suite 2", "city": "Springfield",
					"regionCode": "IL", "postalCode": "62701", "countryCode": "US", "country": "United States"}})
		case 2:
			writeJSON(w, http.StatusOK, map[string]any{"id": attendeeID, "sourceId": "jdoe"})
		default:
			writeJSON(w, http.StatusOK, map[string]any{"email": "jane@example.com"})
		}
	})

	got, err := c.GetContact(context.Background(), contactID)
	require.NoError(t, err)
	assert.Equal(t, &Contact{ID: contactID, Email: "jane@example.com", SourceID: "jdoe",
		Named: true, HasFirstName: true, HasLastName: true,
		Details: Details{FirstName: "Jane", LastName: "Doe", Company: "Acme", Title: "CTO",
			WorkAddress: Address{Address1: "1 Main St", Address2: "Suite 2", City: "Springfield",
				RegionCode: "IL", PostalCode: "62701", CountryCode: "US"}}}, got, "the details Cvent holds are kept")

	_, err = c.GetContact(context.Background(), contactID)
	assert.Equal(t, ReasonBadResponse, reason(t, err), "another contact is never taken for this one")
	_, err = c.GetContact(context.Background(), contactID)
	assert.Equal(t, ReasonBadResponse, reason(t, err), "a contact without an id fails the read")
	_, err = c.GetContact(context.Background(), "not-an-id")
	assert.Equal(t, ReasonInvalidInput, reason(t, err))
	assert.Equal(t, 3, fake.callCount())
}

func TestListRegistrationTypes(t *testing.T) {
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, n int) {
		types := []any{
			map[string]any{"id": DefaultRegistrationTypeID, "name": "Default"},
			map[string]any{"id": typeID, "name": "Attendee", "code": "ATT", "openForRegistration": true,
				"registrationPath": map[string]any{"id": pathID}},
		}
		if n == 2 {
			types = append(types, map[string]any{"name": "No id"})
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": types})
	})

	got, err := c.ListRegistrationTypes(context.Background(), eventID)
	require.NoError(t, err)
	assert.Equal(t, []RegistrationType{
		{ID: DefaultRegistrationTypeID, Name: "Default"},
		{ID: typeID, Name: "Attendee", Code: "ATT", PathID: pathID, OpenForRegistration: true},
	}, got, "the default type is returned for the caller to skip")

	_, err = c.ListRegistrationTypes(context.Background(), eventID)
	assert.Equal(t, ReasonBadResponse, reason(t, err), "a type without an id fails the read")
}

func TestRedirectsAreNeverFollowed(t *testing.T) {
	redirect := func(w http.ResponseWriter, r *http.Request, _ int) {
		http.Redirect(w, r, "/ea/elsewhere", http.StatusSeeOther)
	}

	// newTestClient supplies an http.Client that would follow redirects.
	reads, readFake, _ := newTestClient(t, redirect)
	_, err := reads.GetEvent(context.Background(), eventID)
	assert.Equal(t, ReasonBadResponse, reason(t, err))
	assert.Equal(t, 1, readFake.callCount(), "the redirect is not followed with the token")

	writes, writeFake, _ := newTestClient(t, redirect)
	_, err = writes.CreateAttendee(context.Background(), newAttendee())
	assert.Equal(t, ReasonOutcomeUnknown, reason(t, err), "a redirect after a POST may follow a committed write")
	assert.Equal(t, 1, writeFake.callCount())
}

type countingLimiter struct{ waits atomic.Int32 }

func (l *countingLimiter) Wait(context.Context) error {
	l.waits.Add(1)
	return nil
}

func TestTokenRequestsArePaced(t *testing.T) {
	c, fake, _ := newTestClient(t, event)
	limiter := &countingLimiter{}
	c.limiter = limiter

	_, err := c.GetEvent(context.Background(), eventID)

	require.NoError(t, err)
	assert.EqualValues(t, 1, fake.tokenCalls.Load())
	assert.EqualValues(t, 2, limiter.waits.Load(), "the token request and the read are both paced")
}

func TestMixedFailuresShareOneReadBudget(t *testing.T) {
	// 401, 429, 503, 429, 503, ... would allow 1+4+2 = 7+ requests with
	// separate budgets; the read stops at readMaxAttempts.
	statuses := []int{http.StatusUnauthorized, http.StatusTooManyRequests, http.StatusServiceUnavailable,
		http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusTooManyRequests, http.StatusTooManyRequests}
	c, fake, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, n int) {
		w.WriteHeader(statuses[min(n, len(statuses))-1])
	})

	_, err := c.GetEvent(context.Background(), eventID)

	assert.Error(t, err)
	assert.Equal(t, readMaxAttempts, fake.callCount())
}

// clockLimiter moves the client's clock forward on one Wait, as a long
// queue at the limiter would.
type clockLimiter struct {
	now     *time.Time
	advance time.Duration
	on      int32
	waits   atomic.Int32
}

func (l *clockLimiter) Wait(context.Context) error {
	if l.waits.Add(1) == l.on {
		*l.now = l.now.Add(l.advance)
	}
	return nil
}

func TestTokenCannotExpireWhileWaitingOnTheLimiter(t *testing.T) {
	for name, call := range map[string]func(c *Client) error{
		"read": func(c *Client) error { _, err := c.GetEvent(context.Background(), eventID); return err },
		"write": func(c *Client) error {
			_, err := c.CreateAttendee(context.Background(), newAttendee())
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, fake, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, n int) {
				if r.Method == http.MethodPost {
					writeJSON(w, http.StatusMultiStatus, []any{map[string]any{"status": 201, "data": map[string]any{"id": attendeeID}}})
					return
				}
				event(w, r, n)
			})
			now := time.Now()
			c.now = func() time.Time { return now }
			_, err := c.GetEvent(context.Background(), eventID) // caches tok-1
			require.NoError(t, err)
			// The next request's limiter wait outlasts tok-1.
			c.limiter = &clockLimiter{now: &now, advance: 2 * time.Hour, on: 1}

			require.NoError(t, call(c))

			assert.Equal(t, "Bearer tok-2", fake.auth[1], "the request carries a token taken after the wait")
		})
	}
}

// tokenAwareLimiter records, for each Wait, how many tokens Cvent had issued.
type tokenAwareLimiter struct {
	fake *fakeCvent
	mu   sync.Mutex
	seen []int32
}

func (l *tokenAwareLimiter) Wait(context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seen = append(l.seen, l.fake.tokenCalls.Load())
	return nil
}

func TestCallersQueuedOnATokenFetchArePacedAfterIt(t *testing.T) {
	c, fake, _ := newTestClient(t, event)
	fake.tokenDelay = 50 * time.Millisecond
	limiter := &tokenAwareLimiter{fake: fake}
	c.limiter = limiter

	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			_, err := c.GetEvent(context.Background(), eventID)
			assert.NoError(t, err)
		})
	}
	wg.Wait()

	assert.Equal(t, []int32{0, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1}, limiter.seen,
		"the token request is paced, then every read waits its own turn after the token arrives")
}

// expiringLimiter moves the client's clock past every token on each Wait.
type expiringLimiter struct{ now *time.Time }

func (l expiringLimiter) Wait(context.Context) error {
	*l.now = l.now.Add(2 * time.Hour)
	return nil
}

func TestTokenThatKeepsExpiringWhileWaitingIsNeverSent(t *testing.T) {
	c, fake, _ := newTestClient(t, event)
	now := time.Now()
	c.now = func() time.Time { return now }
	c.limiter = expiringLimiter{now: &now}

	_, err := c.CreateAttendee(context.Background(), newAttendee())

	assert.Equal(t, ReasonNetwork, reason(t, err))
	assert.Zero(t, fake.callCount(), "no request is sent with an expired token")
	assert.EqualValues(t, authorizeRounds, fake.tokenCalls.Load())
}

func TestSendsStayPacedAcrossADelayedTokenFetch(t *testing.T) {
	for name, call := range map[string]func(c *Client) error{
		"read": func(c *Client) error { _, err := c.GetEvent(context.Background(), eventID); return err },
		"write": func(c *Client) error {
			_, err := c.CreateAttendee(context.Background(), newAttendee())
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, fake, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, n int) {
				if r.Method == http.MethodPost {
					writeJSON(w, http.StatusMultiStatus, []any{map[string]any{"status": 201, "data": map[string]any{"id": attendeeID}}})
					return
				}
				event(w, r, n)
			})
			const interval = 50 * time.Millisecond
			c.limiter = rate.NewLimiter(rate.Every(interval), 1)
			fake.tokenDelay = 4 * interval // longer than the queue needs to drain

			var wg sync.WaitGroup
			for range 5 {
				wg.Go(func() { assert.NoError(t, call(c)) })
			}
			wg.Wait()

			fake.mu.Lock()
			defer fake.mu.Unlock()
			require.Len(t, fake.sent, 6, "one token request and five API requests")
			for i := 1; i < len(fake.sent); i++ {
				// A little slack for timer granularity; bunched sends are ~0 apart.
				assert.GreaterOrEqual(t, fake.sent[i].Sub(fake.sent[i-1]), interval*8/10,
					"request %d follows the previous one too closely", i)
			}
		})
	}
}

// invalidatingLimiter runs hook on one Wait, as another request would while
// this one queues.
type invalidatingLimiter struct {
	on    int32
	waits atomic.Int32
	hook  func()
}

func (l *invalidatingLimiter) Wait(context.Context) error {
	if l.waits.Add(1) == l.on {
		l.hook()
	}
	return nil
}

func TestTokenRejectedWhileWaitingIsNotSent(t *testing.T) {
	for name, call := range map[string]func(c *Client) error{
		"read": func(c *Client) error { _, err := c.GetEvent(context.Background(), eventID); return err },
		"write": func(c *Client) error {
			_, err := c.CreateAttendee(context.Background(), newAttendee())
			return err
		},
	} {
		for hookName, hook := range map[string]func(c *Client){
			"invalidated": func(c *Client) {
				c.invalidate(context.Background(), Token{Value: "tok-1", ExpiresAt: time.Now().Add(time.Hour)})
			},
			"replaced": func(c *Client) {
				require.NoError(t, c.tokens.Put(context.Background(), Token{Value: "tok-9", ExpiresAt: time.Now().Add(time.Hour)}))
			},
		} {
			t.Run(name+"/"+hookName, func(t *testing.T) {
				c, fake, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, n int) {
					if r.Method == http.MethodPost {
						writeJSON(w, http.StatusMultiStatus, []any{map[string]any{"status": 201, "data": map[string]any{"id": attendeeID}}})
						return
					}
					event(w, r, n)
				})
				_, err := c.GetEvent(context.Background(), eventID) // caches tok-1
				require.NoError(t, err)
				c.limiter = &invalidatingLimiter{on: 1, hook: func() { hook(c) }}

				require.NoError(t, call(c))

				require.Len(t, fake.auth, 2)
				assert.NotEqual(t, "Bearer tok-1", fake.auth[1], "the token rejected during the wait is not sent")
			})
		}
	}
}

// brokenCache holds nothing and can neither store nor drop, as a shared
// cache that is down.
type brokenCache struct{}

func (brokenCache) Get(context.Context) (Token, bool, error) { return Token{}, false, nil }
func (brokenCache) Put(context.Context, Token) error         { return errors.New("down") }
func (brokenCache) Invalidate(context.Context, string) error { return errors.New("down") }

func TestTokensStillWorkWhenTheCacheCannotStoreThem(t *testing.T) {
	c, fake, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		if r.Header.Get("Authorization") == "Bearer tok-1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		event(w, r, 0)
	})
	c.tokens = brokenCache{}

	_, err := c.GetEvent(context.Background(), eventID)

	require.NoError(t, err, "the fetched token is sent although it was never cached")
	assert.Equal(t, []string{"Bearer tok-1", "Bearer tok-2"}, fake.auth)
	assert.EqualValues(t, 2, fake.tokenCalls.Load(), "one fetch per token, not one per authorize round")
}

// stickyCache cannot drop a token.
type stickyCache struct{ MemoryTokenCache }

func (*stickyCache) Invalidate(context.Context, string) error { return errors.New("down") }

func TestRejectedTokenIsNotReusedWhenTheCacheCannotDropIt(t *testing.T) {
	c, fake, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		if r.Header.Get("Authorization") == "Bearer tok-1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		event(w, r, 0)
	})
	c.tokens = &stickyCache{}

	_, err := c.GetEvent(context.Background(), eventID)

	require.NoError(t, err)
	assert.Equal(t, []string{"Bearer tok-1", "Bearer tok-2"}, fake.auth)
}

func TestShortLivedTokenIsStillUsed(t *testing.T) {
	c, fake, _ := newTestClient(t, event)
	fake.expiresIn = 30 // shorter than the renewal buffer

	_, err := c.GetEvent(context.Background(), eventID)

	require.NoError(t, err)
	assert.EqualValues(t, 1, fake.tokenCalls.Load())
}

func TestLateRejectionOfAnOlderTokenKeepsTheNewerOneRetired(t *testing.T) {
	c, fake, _ := newTestClient(t, event)
	ctx := context.Background()
	older := Token{Value: "older", ExpiresAt: time.Now().Add(time.Hour)}
	newer := Token{Value: "newer", ExpiresAt: time.Now().Add(time.Hour)}
	require.NoError(t, c.tokens.Put(ctx, newer))
	// While this request queues with newer, newer is rejected and then a
	// delayed 401 for older arrives.
	c.limiter = &invalidatingLimiter{on: 1, hook: func() {
		c.invalidate(ctx, newer)
		c.invalidate(ctx, older)
	}}

	_, err := c.GetEvent(ctx, eventID)

	require.NoError(t, err)
	assert.Equal(t, []string{"Bearer tok-1"}, fake.auth, "neither rejected token is sent")
}

func TestEventCarriesItsTimeZoneAndFirstVenue(t *testing.T) {
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, http.StatusOK, map[string]any{"id": eventID, "title": "Test Summit",
			"start": "2027-02-02T23:00:00.000Z", "end": "2027-02-03T03:00:00.000Z", "timezone": "America/New_York",
			"venues": []any{
				map[string]any{"name": "Convention Center", "address": map[string]any{"address1": "1 Main St", "city": "Austin"}},
				map[string]any{"name": "Annex"},
			}})
	})

	e, err := c.GetEvent(context.Background(), eventID)

	require.NoError(t, err)
	assert.Equal(t, "America/New_York", e.Timezone)
	assert.Equal(t, Venue{Name: "Convention Center", City: "Austin", Address1: "1 Main St"}, e.Venue)
}

func TestAttendeeCarriesItsTicketAndRegisteredName(t *testing.T) {
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, http.StatusOK, map[string]any{"id": "a-1", "status": "Accepted", "confirmationNumber": "CONF-1",
			"event":            map[string]any{"id": eventID},
			"contact":          map[string]any{"id": contactID, "firstName": "Jane", "lastName": "Doe"},
			"admissionItem":    map[string]any{"id": itemID, "name": "General Admission"},
			"registrationType": map[string]any{"id": typeID, "name": "Attendee"}})
	})

	a, err := c.GetAttendee(context.Background(), "3e6bac56-2bd4-4fda-947e-f778f04599ca")

	require.NoError(t, err)
	assert.Equal(t, "General Admission", a.AdmissionItemName)
	assert.Equal(t, "Attendee", a.RegistrationTypeName)
	assert.Equal(t, typeID, a.RegistrationTypeID)
	assert.Equal(t, "Jane", a.FirstName)
	assert.Equal(t, "Doe", a.LastName)
}

func TestUpdateContactPatchesOnlyTheFieldsSet(t *testing.T) {
	for name, tc := range map[string]struct {
		update ContactUpdate
		want   map[string]any
	}{
		"one field": {ContactUpdate{Title: "Director"}, map[string]any{"id": contactID, "title": "Director"}},
		"names and part of the address": {
			ContactUpdate{FirstName: "Ada", LastName: "Lovelace", WorkAddress: Address{City: "London"}},
			map[string]any{"id": contactID, "firstName": "Ada", "lastName": "Lovelace",
				"workAddress": map[string]any{"city": "London"}},
		},
		"whole address clears its blank fields": {
			ContactUpdate{WorkAddress: Address{Address1: "9 New St", City: "Leeds", CountryCode: "GB"},
				ReplaceWorkAddress: true},
			map[string]any{"id": contactID, "workAddress": map[string]any{"address1": "9 New St", "address2": nil,
				"city": "Leeds", "regionCode": nil, "postalCode": nil, "countryCode": "GB"}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var got map[string]any
			c, fake, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, _ int) {
				body, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(body, &got)
				writeJSON(w, http.StatusOK, map[string]any{"id": contactID})
			})

			require.NoError(t, c.UpdateContact(context.Background(), contactID, tc.update))

			assert.Equal(t, []string{"PATCH /ea/contacts/" + contactID}, fake.calls, "one PATCH, never a PUT, which replaces the contact")
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestUpdateContactRefusesWhatCventWouldNot(t *testing.T) {
	for name, tc := range map[string]struct {
		id     string
		update ContactUpdate
	}{
		"no change":                   {contactID, ContactUpdate{}},
		"not an id":                   {"contact-1", ContactUpdate{Title: "Director"}},
		"too long":                    {contactID, ContactUpdate{FirstName: strings.Repeat("a", 31)}},
		"control character":           {contactID, ContactUpdate{WorkAddress: Address{City: "Lon\ndon"}}},
		"blank address written whole": {contactID, ContactUpdate{Title: "Director", ReplaceWorkAddress: true}},
	} {
		t.Run(name, func(t *testing.T) {
			c, fake, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeJSON(w, http.StatusOK, map[string]any{})
			})

			err := c.UpdateContact(context.Background(), tc.id, tc.update)

			assert.Equal(t, ReasonInvalidInput, reason(t, err))
			assert.Empty(t, fake.calls, "nothing is sent")
		})
	}
}

func TestUpdateContactRefusalIsReported(t *testing.T) {
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		if r.Method == http.MethodPatch {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{})
	})

	err := c.UpdateContact(context.Background(), contactID, ContactUpdate{Company: "Initech"})

	var e *Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, http.StatusUnprocessableEntity, e.Status)
}

func TestCancelAttendeeSendsTheVerifiedShape(t *testing.T) {
	var got map[string]any
	c, fake, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &got)
		writeJSON(w, http.StatusOK, map[string]any{"id": attendeeID, "status": "Cancelled"})
	})

	require.NoError(t, c.CancelAttendee(context.Background(),
		Cancellation{AttendeeID: attendeeID, EventID: eventID, ContactID: contactID, AdmissionItemID: itemID}))

	assert.Equal(t, []string{"PUT /ea/attendees/" + attendeeID}, fake.calls)
	assert.Equal(t, map[string]any{
		"event":         map[string]any{"id": eventID},
		"contact":       map[string]any{"id": contactID},
		"admissionItem": map[string]any{"id": itemID},
		"status":        "Cancelled",
	}, got)
}

func TestCancelAttendeeRefusesAnIncompleteCancellation(t *testing.T) {
	full := Cancellation{AttendeeID: attendeeID, EventID: eventID, ContactID: contactID, AdmissionItemID: itemID}
	for name, change := range map[string]func(*Cancellation){
		"attendee":       func(x *Cancellation) { x.AttendeeID = "a/../b" },
		"event":          func(x *Cancellation) { x.EventID = "" },
		"contact":        func(x *Cancellation) { x.ContactID = "" },
		"admission item": func(x *Cancellation) { x.AdmissionItemID = "" },
	} {
		t.Run(name, func(t *testing.T) {
			c, fake, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeJSON(w, http.StatusOK, map[string]any{})
			})
			x := full
			change(&x)

			err := c.CancelAttendee(context.Background(), x)

			assert.Equal(t, ReasonInvalidInput, reason(t, err))
			assert.Empty(t, fake.calls, "nothing is sent")
		})
	}
}

func TestACancelWithoutAnAnswerIsUnknown(t *testing.T) {
	c, _, _ := newTestClient(t, func(_ http.ResponseWriter, r *http.Request, _ int) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	})
	c.http.Timeout = 200 * time.Millisecond

	err := c.CancelAttendee(context.Background(),
		Cancellation{AttendeeID: attendeeID, EventID: eventID, ContactID: contactID, AdmissionItemID: itemID})

	assert.Equal(t, ReasonOutcomeUnknown, reason(t, err), "it may have been applied: read it back")
}

func TestUpdateAttendeeAnswersSendsTheVerifiedShape(t *testing.T) {
	var got map[string]any
	c, fake, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &got)
		writeJSON(w, http.StatusOK, map[string]any{"id": attendeeID})
	})
	other := "22222222-2222-2222-2222-222222222222"

	require.NoError(t, c.UpdateAttendeeAnswers(context.Background(), AnswerUpdate{
		AttendeeID: attendeeID, EventID: eventID, ContactID: contactID, AdmissionItemID: itemID, RegistrationTypeID: typeID,
		Answers: []Answer{{QuestionID: questionID, Values: []string{"Vegan"}}, {QuestionID: other}},
	}))

	assert.Equal(t, []string{"PUT /ea/attendees/" + attendeeID}, fake.calls)
	assert.Equal(t, map[string]any{
		"event":            map[string]any{"id": eventID},
		"contact":          map[string]any{"id": contactID},
		"admissionItem":    map[string]any{"id": itemID},
		"registrationType": map[string]any{"id": typeID},
		"status":           "Accepted",
		"answers": []any{
			map[string]any{"question": map[string]any{"id": questionID}, "value": []any{"Vegan"}},
			map[string]any{"question": map[string]any{"id": other}, "value": []any{}},
		},
	}, got, "no registration path, which Cvent refuses; an empty list clears an answer")
}

func TestUpdateAttendeeAnswersRefusesAnIncompleteUpdate(t *testing.T) {
	full := AnswerUpdate{AttendeeID: attendeeID, EventID: eventID, ContactID: contactID, AdmissionItemID: itemID,
		RegistrationTypeID: typeID, Answers: []Answer{{QuestionID: questionID, Values: []string{"x"}}}}
	for name, change := range map[string]func(*AnswerUpdate){
		"attendee":          func(u *AnswerUpdate) { u.AttendeeID = "a/../b" },
		"event":             func(u *AnswerUpdate) { u.EventID = "" },
		"contact":           func(u *AnswerUpdate) { u.ContactID = "" },
		"admission item":    func(u *AnswerUpdate) { u.AdmissionItemID = "" },
		"registration type": func(u *AnswerUpdate) { u.RegistrationTypeID = "" },
		"no answers":        func(u *AnswerUpdate) { u.Answers = nil },
		"question":          func(u *AnswerUpdate) { u.Answers = []Answer{{QuestionID: "q?x", Values: []string{"x"}}} },
	} {
		t.Run(name, func(t *testing.T) {
			c, fake, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeJSON(w, http.StatusOK, map[string]any{})
			})
			u := full
			change(&u)

			err := c.UpdateAttendeeAnswers(context.Background(), u)

			assert.Equal(t, ReasonInvalidInput, reason(t, err))
			assert.Empty(t, fake.calls, "nothing is sent")
		})
	}
}

func TestGetAttendeeAnswersReadsThemExpanded(t *testing.T) {
	c, fake, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		assert.Equal(t, "answers.question", r.URL.Query().Get("expand"))
		writeJSON(w, http.StatusOK, map[string]any{
			"id": attendeeID, "status": "Accepted", "event": map[string]any{"id": eventID},
			"contact": map[string]any{"id": contactID},
			"answers": []any{map[string]any{"question": map[string]any{"id": questionID, "text": "Diet"}, "value": []any{"Vegan"}}},
		})
	})

	a, answers, err := c.GetAttendeeAnswers(context.Background(), attendeeID)

	require.NoError(t, err)
	assert.Equal(t, []string{"GET /ea/attendees/" + attendeeID + "?expand=answers.question"}, fake.calls)
	assert.Equal(t, "Accepted", a.Status)
	assert.Equal(t, []Answer{{QuestionID: questionID, Values: []string{"Vegan"}}}, answers)
}

func TestGetAttendeeAnswersRefusesAnUnreadableAnswer(t *testing.T) {
	for name, body := range map[string]map[string]any{
		"another attendee":     {"id": contactID, "answers": []any{}},
		"answer without id":    {"id": attendeeID, "answers": []any{map[string]any{"value": []any{"x"}}}},
		"answers not an array": {"id": attendeeID, "answers": "x"},
	} {
		t.Run(name, func(t *testing.T) {
			c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) { writeJSON(w, http.StatusOK, body) })

			_, _, err := c.GetAttendeeAnswers(context.Background(), attendeeID)

			assert.Equal(t, ReasonBadResponse, reason(t, err))
		})
	}
}

func TestGetEventReadsTheCodeOfItsWebLinks(t *testing.T) {
	links := map[string]any{
		"invitation":   map[string]any{"href": "https://register.linuxfoundation.org/d/5czt8h/1Q"},
		"summary":      map[string]any{"href": "https://register.linuxfoundation.org/d/5czt8h"},
		"registration": map[string]any{"href": "https://register.linuxfoundation.org/d/5czt8h/4W"},
	}
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, http.StatusOK, map[string]any{"id": eventID, "title": "Test", "code": "24N4XTGWC62", "_links": links})
	})

	e, err := c.GetEvent(context.Background(), eventID)
	require.NoError(t, err)
	assert.Equal(t, "24N4XTGWC62", e.Code, "Cvent's event code")
	assert.Equal(t, "5czt8h", e.LinkCode, "the code of its web links")
}

func TestLinkCodeIsReadFromTheLinkPathOnly(t *testing.T) {
	for href, want := range map[string]string{
		"https://register.linuxfoundation.org/d/5czt8h":                     "5czt8h",
		"https://register.linuxfoundation.org/d/5czt8h/4W":                  "5czt8h",
		"https://www-eur.cvent.com/d/c5qf7z/":                               "c5qf7z",
		"https://register.linuxfoundation.org/d/5czt8h/4W/x":                "",
		"http://register.linuxfoundation.org/d/5czt8h":                      "",
		"https://register.linuxfoundation.org/e/5czt8h":                     "",
		"https://register.linuxfoundation.org/d/":                           "",
		"https://register.linuxfoundation.org/d/5c-zt8h":                    "",
		"https://register.linuxfoundation.org/d/" + strings.Repeat("a", 33): "",
		"": "",
	} {
		assert.Equal(t, want, linkCode(href), href)
	}
}

func TestListEventsReadsEveryEventOfTheAccount(t *testing.T) {
	links := func(code string) map[string]any {
		return map[string]any{
			"summary":      map[string]any{"href": "https://register.linuxfoundation.org/d/" + code},
			"registration": map[string]any{"href": "https://register.linuxfoundation.org/d/" + code + "/4W"},
		}
	}
	test := func(value any) []any {
		return []any{map[string]any{"name": "Region", "value": []any{"Yes"}},
			map[string]any{"name": "Test Event", "value": value}}
	}
	c, fake, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		if r.URL.Query().Get("token") == "" {
			writeJSON(w, http.StatusOK, map[string]any{
				"data": []any{
					map[string]any{"id": eventID, "status": "Active", "_links": links("5czt8h"), "customFields": test([]any{"No"})},
					map[string]any{"id": contactID, "status": "Pending", "_links": links("c5qf7z"), "customFields": test([]any{"Yes"})},
				},
				"paging": map[string]any{"nextToken": "page-2"},
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{
			map[string]any{"id": itemID, "status": "Active", "customFields": test(" yes ")},
			map[string]any{"status": "Active", "_links": links("nonext")},
			map[string]any{"id": "not-an-id"},
			map[string]any{"id": questionID, "_links": map[string]any{
				"registration": map[string]any{"href": "http://register.linuxfoundation.org/d/abc"}}},
		}})
	})

	events, err := c.ListEvents(context.Background())

	require.NoError(t, err)
	assert.Equal(t, []EventListing{
		{ID: eventID, Status: "Active", LinkCode: "5czt8h", RegistrationURL: "https://register.linuxfoundation.org/d/5czt8h/4W"},
		{ID: contactID, Status: "Pending", LinkCode: "c5qf7z", RegistrationURL: "https://register.linuxfoundation.org/d/c5qf7z/4W", Test: true},
		{ID: itemID, Status: "Active", Test: true},
		{ID: questionID},
	}, events, "only a Test Event of Yes marks a test; an item without an event ID is skipped; a link that is not https is none")
	assert.Equal(t, "GET /ea/events?limit=200", fake.calls[0])
}

func TestListEventsFailsWithAFailedPage(t *testing.T) {
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		if r.URL.Query().Get("token") == "" {
			writeJSON(w, http.StatusOK, map[string]any{"data": []any{map[string]any{"id": eventID}},
				"paging": map[string]any{"nextToken": "page-2"}})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{})
	})

	_, err := c.ListEvents(context.Background())

	assert.Equal(t, ReasonBadResponse, reason(t, err), "a partial list is never returned")
}

func TestListEventsFailsWithAnEventItCannotRead(t *testing.T) {
	for name, item := range map[string]map[string]any{
		"custom fields not a list": {"id": eventID, "customFields": "x"},
		"status not text":          {"id": eventID, "status": 3},
		"links not an object":      {"id": eventID, "_links": []any{"x"}},
	} {
		t.Run(name, func(t *testing.T) {
			c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeJSON(w, http.StatusOK, map[string]any{"data": []any{map[string]any{"id": contactID}, item}})
			})

			_, err := c.ListEvents(context.Background())

			assert.Equal(t, ReasonBadResponse, reason(t, err), "an event is never dropped from the list")
		})
	}
}
