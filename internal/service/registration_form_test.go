// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"bytes"
	"context"
	"encoding/gob"
	"encoding/json"
	"encoding/xml"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	goahttp "goa.design/goa/v3/http"

	svcsvr "github.com/linuxfoundation/lfx-v2-event-service/gen/http/lfx_v2_event_service/server"
	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/auth"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
)

type fakeAuth struct{}

func (fakeAuth) ParsePrincipal(_ context.Context, token string) (auth.Principal, error) {
	switch token {
	case "good":
		return auth.Principal{Principal: "jdoe"}, nil
	case "other":
		return auth.Principal{Principal: "asmith"}, nil
	case "verified":
		return auth.Principal{Principal: "jdoe", Email: "jdoe@example.com", EmailVerified: true}, nil
	case "impersonated":
		return auth.Principal{Principal: "jdoe", Email: "jdoe@example.com", EmailVerified: true, Impersonated: true}, nil
	}
	return auth.Principal{}, auth.ErrUnauthenticated
}

type fakeForms struct {
	form     *registration.Form
	err      error
	fallback string
	calls    int
}

func (f *fakeForms) Form(context.Context, string) (*registration.Form, error) {
	f.calls++
	return f.form, f.err
}

func (f *fakeForms) FallbackURL(string) (string, bool) { return f.fallback, f.fallback != "" }

// handler serves the service through the generated HTTP server.
func handler(forms Forms) http.Handler {
	mux := goahttp.NewMuxer()
	server := svcsvr.New(svc.NewEndpoints(NewService(fakeAuth{}, forms, nil)), mux,
		goahttp.RequestDecoder, ResponseEncoder, nil, ErrorFormatter)
	svcsvr.Mount(mux, server)
	return mux
}

// get sends a form request.
func get(t *testing.T, h http.Handler, token string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/events/lfx-event/registration-form", nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), rec.Body.String())
	return rec, body
}

// serve sends one form request to a new service.
func serve(t *testing.T, forms Forms, token string) (int, map[string]any) {
	t.Helper()
	rec, body := get(t, handler(forms), token)
	return rec.Code, body
}

func TestRegistrationFormIsReturned(t *testing.T) {
	forms := &fakeForms{form: &registration.Form{
		Revision: "rev-1",
		Tickets: []registration.Ticket{{
			RegistrationTypeID: "type-1", RegistrationPathID: "path-1", AdmissionItemID: "item-1",
			Name: "Attendee", Fee: registration.Fee{AmountMinor: 0, Currency: "USD"},
		}, {
			RegistrationTypeID: "type-2", RegistrationPathID: "path-1", AdmissionItemID: "item-1",
			Name: "Sponsor", Fee: registration.Fee{AmountMinor: 1000, Currency: "USD"},
			RegistrationURL: "https://cvent.example.com/sponsor",
		}},
		Questions: []cvent.Question{
			{ID: "q-1", Text: "Company", Type: "OpenEndedTextOneLine", ChoicesNotFound: true},
			{ID: "q-2", Text: "Diet", Type: "SingleChoice", Tag: "required", Code: "DIET",
				Choices: []cvent.Choice{{ID: "c-1", Text: "Vegan"}, {Text: "Other"}}},
			{ID: "q-3", Text: "I agree to the code of conduct", Type: "MultiChoice",
				Choices: []cvent.Choice{{ID: "c-2", Text: "I agree"}}},
		},
		Required: []string{"q-1", "q-3"},
		Links:    map[string]string{"q-3": "https://events.example.org/coc"},
	}}

	status, body := serve(t, forms, "good")

	require.Equal(t, http.StatusOK, status)
	assert.JSONEq(t, `{
		"event_uid": "lfx-event",
		"form_revision": "rev-1",
		"tickets": [{"registration_type_id": "type-1", "admission_item_id": "item-1", "name": "Attendee",
			"fee": {"amount_minor": 0, "currency": "USD"}, "registration": "native"},
			{"registration_type_id": "type-2", "admission_item_id": "item-1", "name": "Sponsor",
			"fee": {"amount_minor": 1000, "currency": "USD"}, "registration": "cvent",
			"registration_url": "https://cvent.example.com/sponsor"}],
		"questions": [
			{"id": "q-1", "text": "Company", "type": "OpenEndedTextOneLine", "choices": [], "required": true},
			{"id": "q-2", "text": "Diet", "type": "SingleChoice", "tag": "required", "code": "DIET",
				"choices": [{"id": "c-1", "text": "Vegan"}, {"text": "Other"}], "required": false},
			{"id": "q-3", "text": "I agree to the code of conduct", "type": "MultiChoice",
				"choices": [{"id": "c-2", "text": "I agree"}], "required": true,
				"link": "https://events.example.org/coc"}
		]
	}`, mustJSON(t, body), "absent tag, code and choice IDs are omitted, not invented; the path ID stays internal; "+
		"required and link come from the configuration, never from Cvent's tag")
}

func TestRegistrationFormErrors(t *testing.T) {
	tests := []struct {
		name     string
		forms    Forms
		token    string
		status   int
		body     string
		readsAny bool
	}{
		{
			name:   "missing token",
			forms:  &fakeForms{},
			status: http.StatusUnauthorized,
			body:   `{"code": "unauthorized", "message": "Authentication is required."}`,
		},
		{
			name:   "invalid token",
			forms:  &fakeForms{},
			token:  "bad",
			status: http.StatusUnauthorized,
			body:   `{"code": "unauthorized", "message": "Authentication is required."}`,
		},
		{
			name:   "native registration off",
			forms:  nil,
			token:  "good",
			status: http.StatusNotFound,
			body:   `{"code": "not_found", "message": "The event does not offer native registration."}`,
		},
		{
			name:     "event not configured",
			forms:    &fakeForms{err: config.ErrEventNotConfigured},
			token:    "good",
			status:   http.StatusNotFound,
			body:     `{"code": "not_found", "message": "The event does not offer native registration."}`,
			readsAny: true,
		},
		{
			name:     "event not enabled looks the same",
			forms:    &fakeForms{err: config.ErrEventNotEnabled},
			token:    "good",
			status:   http.StatusNotFound,
			body:     `{"code": "not_found", "message": "The event does not offer native registration."}`,
			readsAny: true,
		},
		{
			name: "unavailable with fallback",
			forms: &fakeForms{err: &registration.UnavailableError{Reason: registration.ReasonNoEligibleTicket},
				fallback: "https://cvent.me/example"},
			token:  "good",
			status: http.StatusConflict,
			body: `{"code": "registration_unavailable", "message": "Native registration is not available for this event.",
				"reason": "no_eligible_ticket", "fallback_url": "https://cvent.me/example"}`,
			readsAny: true,
		},
		{
			name:   "unavailable without fallback",
			forms:  &fakeForms{err: &registration.UnavailableError{Reason: registration.ReasonUnsupportedQuestion}},
			token:  "good",
			status: http.StatusConflict,
			body: `{"code": "registration_unavailable", "message": "Native registration is not available for this event.",
				"reason": "unsupported_question"}`,
			readsAny: true,
		},
		{
			name:     "cvent unavailable",
			forms:    &fakeForms{err: &registration.UpstreamError{Err: &cvent.Error{Reason: cvent.ReasonRateLimited, Status: 429}}},
			token:    "good",
			status:   http.StatusServiceUnavailable,
			body:     `{"code": "upstream_unavailable", "message": "Registration data is temporarily unavailable. Try again."}`,
			readsAny: true,
		},
		{
			name:     "unexpected error",
			forms:    &fakeForms{err: errors.New("boom with details")},
			token:    "good",
			status:   http.StatusInternalServerError,
			body:     `{"code": "internal_error", "message": "An unexpected error occurred."}`,
			readsAny: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, body := serve(t, tt.forms, tt.token)

			assert.Equal(t, tt.status, status)
			assert.JSONEq(t, tt.body, mustJSON(t, body))
			if f, ok := tt.forms.(*fakeForms); ok && !tt.readsAny {
				assert.Zero(t, f.calls, "an unauthenticated caller triggers no Cvent read")
			}
		})
	}
}

func TestErrorsKeepTheirBodyInEveryContentType(t *testing.T) {
	tests := []struct {
		name   string
		forms  Forms
		token  string
		status int
		code   string
	}{
		{name: "designed error", forms: &fakeForms{}, status: http.StatusUnauthorized, code: "unauthorized"},
		{name: "unexpected error", forms: &fakeForms{err: errors.New("boom")}, token: "good",
			status: http.StatusInternalServerError, code: "internal_error"},
	}
	decoders := map[string]func([]byte, any) error{
		"application/xml": xml.Unmarshal,
		"application/gob": func(b []byte, v any) error { return gob.NewDecoder(bytes.NewReader(b)).Decode(v) },
	}
	for _, tt := range tests {
		for accept, decode := range decoders {
			t.Run(tt.name+" as "+accept, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/events/lfx-event/registration-form", nil)
				req.Header.Set("Accept", accept)
				if tt.token != "" {
					req.Header.Set("Authorization", "Bearer "+tt.token)
				}
				rec := httptest.NewRecorder()
				handler(tt.forms).ServeHTTP(rec, req)

				require.Equal(t, tt.status, rec.Code)
				var body svcsvr.GetRegistrationFormUnauthorizedResponseBody
				require.NoError(t, decode(rec.Body.Bytes(), &body), rec.Body.String())
				assert.Equal(t, tt.code, body.Code)
				assert.NotEmpty(t, body.Message)
			})
		}
	}
}

func TestRegistrationFormReadsAreRateLimitedPerPrincipal(t *testing.T) {
	forms := &fakeForms{form: &registration.Form{Revision: "rev-1"}}
	h := handler(forms)

	for range formReadBurst {
		rec, _ := get(t, h, "good")
		require.Equal(t, http.StatusOK, rec.Code)
	}
	rec, body := get(t, h, "good")

	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Equal(t, "6", rec.Header().Get("Retry-After"))
	assert.Equal(t, "rate_limited", body["code"])
	assert.Equal(t, formReadBurst, forms.calls, "the limited request does not read Cvent")

	rec, _ = get(t, h, "other")
	assert.Equal(t, http.StatusOK, rec.Code, "other principals keep their own budget")
}

func TestPrincipalLimiterRefillsAndForgetsIdlePrincipals(t *testing.T) {
	now := time.Unix(0, 0)
	l := newPrincipalLimiter(6*time.Second, 2)
	l.now = func() time.Time { return now }

	for range 2 {
		ok, _ := l.allow("jdoe")
		require.True(t, ok)
	}
	ok, retryAfter := l.allow("jdoe")
	assert.False(t, ok)
	assert.Equal(t, 6, retryAfter)

	now = now.Add(4 * time.Second)
	ok, retryAfter = l.allow("jdoe")
	assert.False(t, ok)
	assert.Equal(t, 2, retryAfter, "the wait shrinks as the bucket refills")

	now = now.Add(2 * time.Second)
	ok, _ = l.allow("jdoe")
	assert.True(t, ok, "one token refilled")

	now = now.Add(time.Minute)
	l.allow("asmith")
	assert.NotContains(t, l.buckets, "jdoe", "a full bucket is dropped")
	assert.Len(t, l.buckets, 1)
}

func TestRegistrationFormNeedsAPrincipal(t *testing.T) {
	forms := &fakeForms{}

	_, err := NewService(fakeAuth{}, forms, nil).GetRegistrationForm(context.Background(), &svc.GetRegistrationFormPayload{EventUID: "lfx-event"})

	var unauthorized *svc.UnauthorizedError
	assert.ErrorAs(t, err, &unauthorized)
	assert.Zero(t, forms.calls)
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}
