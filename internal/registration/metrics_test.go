// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

// collected is what a test reader saw: counter sums and histogram counts, by
// metric and attribute set.
func collected(t *testing.T, reader *sdkmetric.ManualReader) map[string]map[attribute.Distinct]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	out := map[string]map[attribute.Distinct]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			out[m.Name] = map[attribute.Distinct]int64{}
			switch data := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, dp := range data.DataPoints {
					out[m.Name][dp.Attributes.Equivalent()] = dp.Value
				}
			case metricdata.Histogram[int64]:
				for _, dp := range data.DataPoints {
					out[m.Name][dp.Attributes.Equivalent()] = int64(dp.Count)
				}
			}
		}
	}
	return out
}

func attrs(kv ...attribute.KeyValue) attribute.Distinct {
	s := attribute.NewSet(kv...)
	return s.Equivalent()
}

func TestSubmissionsAreMeasured(t *testing.T) {
	h := newHarness(t)
	reader := sdkmetric.NewManualReader()
	WithMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))(h.r)

	h.register(t, "key-1")
	h.register(t, "key-1") // a replay is answered from the store

	got := collected(t, reader)
	assert.Equal(t, map[attribute.Distinct]int64{
		attrs(attribute.String("state", string(attempts.StateAwaitingConfirmation)), attribute.String("error_code", "")): 1,
	}, got[MetricAttempts], "only the new submission, by state and safe code")
	assert.Equal(t, map[attribute.Distinct]int64{
		attrs(attribute.String("operation", opSubmission)): 1,
	}, got[MetricCventCalls], "one calls-per-submission point; a replay calls nothing")
}

func TestNeedsAttentionIsCountedForAlerting(t *testing.T) {
	h := newHarness(t)
	reader := sdkmetric.NewManualReader()
	WithMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))(h.r)
	h.writer.contacts = []cvent.Contact{
		{ID: contactID, Email: email, SourceID: lfid, Named: true},
		{ID: otherID, Email: email, SourceID: lfid, Named: true},
	}

	h.register(t, "key-1")

	assert.Equal(t, map[attribute.Distinct]int64{
		attrs(attribute.String("error_code", CodeContactAmbiguous)): 1,
	}, collected(t, reader)[MetricNeedsAttention])
}

func TestReconciliationOutcomesAreMeasured(t *testing.T) {
	for name, tc := range map[string]struct {
		orders []cvent.Order
		state  attempts.State
		code   string
	}{
		"confirmed":          {state: attempts.StateConfirmed},
		"charged, escalated": {orders: []cvent.Order{{ID: "o", AmountDue: 25}}, state: attempts.StateFailedNeedsAttention, code: CodeBalanceNotZero},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.register(t, "key-1")
			reader := sdkmetric.NewManualReader()
			WithMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))(h.r)
			h.inCvent(nil)
			if tc.orders != nil {
				h.writer.orders[attendee] = tc.orders
			}

			h.pass(t)

			got := collected(t, reader)
			assert.Equal(t, map[attribute.Distinct]int64{
				attrs(attribute.String("state", string(tc.state)), attribute.String("error_code", tc.code)): 1,
			}, got[MetricAttempts])
			assert.Equal(t, map[attribute.Distinct]int64{
				attrs(attribute.String("operation", opReconcilePass)): 1,
			}, got[MetricCventCalls], "only the pass that ran")
			if tc.code != "" {
				assert.Equal(t, map[attribute.Distinct]int64{
					attrs(attribute.String("error_code", tc.code)): 1,
				}, got[MetricNeedsAttention])
			}
		})
	}
}

func TestFormOpensAreMeasured(t *testing.T) {
	tickets := newTickets(t, true, newFormFake())
	reader := sdkmetric.NewManualReader()
	tickets.metrics = newMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))

	_, err := tickets.Form(context.Background(), eventUID)

	require.NoError(t, err)
	assert.Equal(t, map[attribute.Distinct]int64{
		attrs(attribute.String("operation", opFormOpen)): 1,
	}, collected(t, reader)[MetricCventCalls])
}

func TestContactCreateEscalationIsCountedOnce(t *testing.T) {
	h := newHarness(t)
	h.writer.createContactErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	require.Equal(t, CodeContactOutcomeUnknown, h.register(t, "key-1").ErrorCode)
	reader := sdkmetric.NewManualReader()
	checker := NewRegistrar(nil, h.writer, dueStore{Store: h.store, principal: lfid},
		WithMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))))

	for range attempts.ContactAbsentLookups + 2 {
		h.advance(attempts.ContactLookupSpacing)
		require.NoError(t, checker.CheckContactCreates(context.Background()))
	}

	got := collected(t, reader)
	assert.Equal(t, map[attribute.Distinct]int64{
		attrs(attribute.String("error_code", CodeContactOutcomeUnknown)): 1,
	}, got[MetricNeedsAttention], "the operator is asked once")
	assert.Equal(t, map[attribute.Distinct]int64{
		attrs(attribute.String("operation", opContactCheck)): int64(attempts.ContactAbsentLookups + 2),
	}, got[MetricCventCalls])
}

func TestLooksThatMakeNoPassAreNotMeasured(t *testing.T) {
	h := newHarness(t)
	h.register(t, "key-1")
	reader := sdkmetric.NewManualReader()
	WithMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))(h.r)

	h.pass(t)
	require.NoError(t, h.r.ReconcileUnsettled(context.Background())) // backing off: no pass

	assert.Equal(t, map[attribute.Distinct]int64{
		attrs(attribute.String("operation", opReconcilePass)): 1,
	}, collected(t, reader)[MetricCventCalls])
}

// failingEscalation cannot record an escalation, as a store outage would.
type failingEscalation struct{ *attempts.Store }

func (failingEscalation) MarkNeedsAttention(context.Context, string, string) (*attempts.Attempt, error) {
	return nil, errors.New("store down")
}

func TestUnrecordedEscalationIsNotCounted(t *testing.T) {
	h := newHarness(t)
	reader := sdkmetric.NewManualReader()
	WithMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))(h.r)
	h.r.store = failingEscalation{h.store}
	h.writer.contacts = []cvent.Contact{
		{ID: contactID, Email: email, SourceID: lfid, Named: true},
		{ID: otherID, Email: email, SourceID: lfid, Named: true},
	}

	_, err := h.r.Register(context.Background(), who, h.request("key-1"))

	require.Error(t, err)
	assert.Empty(t, collected(t, reader)[MetricNeedsAttention], "nothing was escalated, so no alert")
}

func TestEscalationThatCouldNotBeSavedIsCountedOnRetry(t *testing.T) {
	// setup is a contact create of unknown outcome and a checker; interfere
	// makes the lock record change under its holder during the next check,
	// so nothing that check records is saved.
	setup := func(t *testing.T) (check func(), interfere func(), escalations func() int64) {
		h := newHarness(t)
		h.writer.createContactErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
		require.Equal(t, CodeContactOutcomeUnknown, h.register(t, "key-1").ErrorCode)
		reader := sdkmetric.NewManualReader()
		checker := NewRegistrar(nil, h.writer, dueStore{Store: h.store, principal: lfid},
			WithMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))))
		once := false
		h.writer.onSourceIDList = func() {
			if !once {
				return
			}
			once = false
			keys, err := h.kv.ListKeys(context.Background())
			require.NoError(t, err)
			for key := range keys.Keys() {
				if strings.HasPrefix(key, "contact-locks.") {
					entry, err := h.kv.Get(context.Background(), key)
					require.NoError(t, err)
					_, err = h.kv.Put(context.Background(), key, entry.Value())
					require.NoError(t, err)
				}
			}
		}
		check = func() {
			h.advance(attempts.ContactLookupSpacing)
			require.NoError(t, checker.CheckContactCreates(context.Background()))
		}
		escalations = func() int64 {
			return collected(t, reader)[MetricNeedsAttention][attrs(attribute.String("error_code", CodeContactOutcomeUnknown))]
		}
		return check, func() { once = true }, escalations
	}

	// Find the check that escalates.
	check, _, escalations := setup(t)
	due := 0
	for escalations() == 0 {
		require.Less(t, due, 10)
		check()
		due++
	}

	check, interfere, escalations := setup(t)
	for range due - 1 {
		check()
	}
	interfere()
	check()
	assert.Zero(t, escalations(), "an escalation that was not saved is not counted")
	check()
	check()
	assert.EqualValues(t, 1, escalations(), "a later check asks once")
}

func TestEachNewSubmissionLogsItsCventCalls(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	h := newHarness(t)

	a := h.register(t, "key-1")
	h.register(t, "key-1") // a replay makes no Cvent call and logs nothing

	var lines []map[string]any
	for _, raw := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var line map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &line))
		if line["msg"] == "registration submission finished" {
			lines = append(lines, line)
		}
	}
	require.Len(t, lines, 1, "one line per new submission")
	assert.Equal(t, a.UID, lines[0]["registration_uid"])
	assert.Equal(t, string(attempts.StateAwaitingConfirmation), lines[0]["state"])
	assert.Contains(t, lines[0], "cvent_calls")
	assert.NotContains(t, logs.String(), email)
}

// failingContactRecord is the real store, except that recording the contact
// fails, after the contact lookup has already spent Cvent calls.
type failingContactRecord struct{ Attempts }

func (failingContactRecord) RecordContact(context.Context, string, string, string) (*attempts.Attempt, error) {
	return nil, errors.New("store down")
}

func TestSubmissionLoggedWhenTheStoreFailsAfterItsClaim(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	h := newHarness(t)
	h.r.store = failingContactRecord{h.store}

	a, err := h.r.Register(context.Background(), who, h.request("key-1"))

	require.Error(t, err)
	require.Nil(t, a)
	var found map[string]any
	for _, raw := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var line map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &line))
		if line["msg"] == "registration submission finished" {
			found = line
		}
	}
	require.NotNil(t, found, "a claimed submission is logged even when its state was not recorded")
	assert.Equal(t, "unrecorded", found["state"])
	assert.NotEmpty(t, found["registration_uid"])
	assert.Contains(t, found, "cvent_calls")
}

// realLookupWriter is the fake writer, except that each contact lookup also
// sends one request through the real Cvent client with the caller's context,
// so the client's own counting is what the submission measures.
type realLookupWriter struct {
	*fakeWriter
	client *cvent.Client
}

func (w realLookupWriter) ListContactsByEmailOrSourceID(ctx context.Context, e, sourceID string) ([]cvent.Contact, error) {
	if _, err := w.client.ListContactsByEmailOrSourceID(ctx, e, sourceID); err != nil {
		return nil, err
	}
	return w.fakeWriter.ListContactsByEmailOrSourceID(ctx, e, sourceID)
}

func TestLoggedCventCallsMatchTheRequestsSent(t *testing.T) {
	var apiRequests atomic.Int64
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/ea/oauth2/token" {
			_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":3600}`))
			return
		}
		apiRequests.Add(1)
		_, _ = w.Write([]byte(`{"data":[],"paging":{}}`))
	}))
	t.Cleanup(srv.Close)
	client, err := cvent.New(cvent.Config{ClientID: "id", ClientSecret: "secret", BaseURL: srv.URL + "/ea/",
		Timeout: time.Second, RequestsPerSecond: 1000, HTTPClient: srv.Client()})
	require.NoError(t, err)

	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	h := newHarness(t)
	reader := sdkmetric.NewManualReader()
	WithMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))(h.r)
	h.r.cvent = realLookupWriter{fakeWriter: h.writer, client: client}

	h.register(t, "key-1")

	sent := apiRequests.Load()
	require.Positive(t, sent, "the submission reached the real client")
	var logged float64 = -1
	for _, raw := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var line map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &line))
		if line["msg"] == "registration submission finished" {
			logged = line["cvent_calls"].(float64)
		}
	}
	assert.Equal(t, float64(sent), logged, "the log counts every request sent, token requests excluded")

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	var recorded int64 = -1
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if h, ok := m.Data.(metricdata.Histogram[int64]); ok && m.Name == MetricCventCalls {
				recorded = h.DataPoints[0].Sum
			}
		}
	}
	assert.Equal(t, sent, recorded, "the log and the metric agree")
}

func TestARegistrationConfirmedWithinItsRequestIsCountedOncePerState(t *testing.T) {
	h := newHarness(t)
	reader := sdkmetric.NewManualReader()
	WithMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))(h.r)
	h.r.confirmDelays = []time.Duration{time.Millisecond}
	h.writer.onCreateAttendee = func() { h.inCvent(nil) }

	require.Equal(t, attempts.StateConfirmed, h.register(t, "key-1").State)

	got := collected(t, reader)
	assert.Equal(t, map[attribute.Distinct]int64{
		attrs(attribute.String("state", string(attempts.StateAwaitingConfirmation)), attribute.String("error_code", "")): 1,
		attrs(attribute.String("state", string(attempts.StateConfirmed)), attribute.String("error_code", "")):            1,
	}, got[MetricAttempts], "the submission as it returned from Cvent, then its confirmation")
	assert.Equal(t, map[attribute.Distinct]int64{
		attrs(attribute.String("operation", opSubmission)): 1,
		attrs(attribute.String("operation", opConfirm)):    1,
	}, got[MetricCventCalls])
}
