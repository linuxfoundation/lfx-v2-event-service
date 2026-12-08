// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package webhook

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

const token = "0123456789abcdef0123456789abcdef-token"

type fakeQueue struct {
	items  []Item
	fail   bool
	ctxErr error
}

func (q *fakeQueue) PublishAll(ctx context.Context, items []Item) error {
	q.ctxErr = ctx.Err()
	if q.fail {
		return errors.New("nats: timeout")
	}
	q.items = append(q.items, items...)
	return nil
}

type harness struct {
	r      *Receiver
	queue  *fakeQueue
	reader *sdkmetric.ManualReader
	logs   *bytes.Buffer
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	reader := sdkmetric.NewManualReader()
	q := &fakeQueue{}
	r := NewReceiver(token, q, WithMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))),
		WithClock(func() time.Time { return now }))
	return &harness{r: r, queue: q, reader: reader, logs: &logs}
}

// counted returns MetricMessages by outcome, message type and reason.
func (h *harness) counted(t *testing.T) map[[3]string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, h.reader.Collect(context.Background(), &rm))
	out := map[[3]string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != MetricMessages {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				get := func(k string) string { v, _ := dp.Attributes.Value(attribute.Key(k)); return v.AsString() }
				out[[3]string{get("outcome"), get("message_type"), get("reason")}] = dp.Value
			}
		}
	}
	return out
}

func (h *harness) assertNoPersonalData(t *testing.T) {
	t.Helper()
	for _, v := range append(personalValues, token) {
		assert.NotContains(t, strings.ToLower(h.logs.String()), strings.ToLower(v), "logs name no person or token")
	}
}

func TestOnlyTheConfiguredTokenIsAuthorized(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	assert.True(t, h.r.Authorized(ctx, token))
	for _, header := range []string{"", "Bearer " + token, token + " ", token[:len(token)-1], strings.ToUpper(token)} {
		assert.False(t, h.r.Authorized(ctx, header), "%q", header)
	}
	assert.Equal(t, map[[3]string]int64{{outcomeUnauthorized, "other", ""}: 5}, h.counted(t))
	assert.Contains(t, h.logs.String(), "level=DEBUG")
	assert.NotContains(t, h.logs.String(), "level=WARN", "a public route's probes cannot flood the logs")
	h.assertNoPersonalData(t)
}

func TestARegistrationMessageIsHandedOffBeforeItIsAcknowledged(t *testing.T) {
	h := newHarness(t)

	err := h.r.Receive(context.Background(), "", strings.NewReader(registrationBody("InviteeOrGuestAccepted",
		entryJSON(inviteeA, eventStub), entryJSON(inviteeB, eventStub))))

	require.NoError(t, err)
	require.Len(t, h.queue.items, 2)
	assert.Equal(t, strings.ToLower(inviteeA), h.queue.items[0].AttendeeID)
	assert.Equal(t, strings.ToLower(inviteeB), h.queue.items[1].AttendeeID)
	assert.Equal(t, map[[3]string]int64{{outcomeHandedOff, "InviteeOrGuestAccepted", ""}: 1}, h.counted(t))
	assert.Contains(t, h.logs.String(), "cvent webhook handed off")
	h.assertNoPersonalData(t)
}

func TestAHandOffIsNotCutShortWhenCventStopsWaiting(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	require.NoError(t, h.r.Receive(ctx, "", strings.NewReader(registrationBody("InviteeOrGuestAccepted"))))
	assert.NoError(t, h.queue.ctxErr, "queueing does not inherit the request's cancellation")
	assert.Len(t, h.queue.items, 1)
}

func TestAFailedHandOffIsAnAlertedError(t *testing.T) {
	h := newHarness(t)
	h.queue.fail = true

	err := h.r.Receive(context.Background(), "", strings.NewReader(registrationBody("InviteeOrGuestCancelled",
		entryJSON(inviteeA, eventStub), entryJSON(inviteeB, eventStub))))

	require.ErrorIs(t, err, ErrQueueUnavailable)
	assert.Equal(t, map[[3]string]int64{{outcomeFailed, "InviteeOrGuestCancelled", "queue_unavailable"}: 1}, h.counted(t))
	assert.Contains(t, h.logs.String(), "level=ERROR")
	assert.Contains(t, h.logs.String(), `msg="cvent webhook not handed off"`)
	assert.Contains(t, h.logs.String(), "entries=2")
	assert.Contains(t, h.logs.String(), "message_id="+strings.ToLower(messageStub))
	h.assertNoPersonalData(t)
}

func TestARefusedMessageIsAnAlertedError(t *testing.T) {
	for name, tc := range map[string]struct {
		body   string
		err    error
		key    [3]string
		logged string
	}{
		"missing identifier": {registrationBody("InviteeOrGuestModified", entryJSON("", eventStub)),
			ErrMissingIdentifier, [3]string{outcomeRejected, "InviteeOrGuestModified", "missing_identifier"},
			"message_type=InviteeOrGuestModified"},
		"malformed": {`{"eventType":`, ErrMalformed, [3]string{outcomeRejected, "other", "malformed"}, "reason=malformed"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			err := h.r.Receive(context.Background(), "", strings.NewReader(tc.body))
			require.ErrorIs(t, err, tc.err)
			assert.Empty(t, h.queue.items, "nothing is handed off")
			assert.Equal(t, map[[3]string]int64{tc.key: 1}, h.counted(t))
			assert.Contains(t, h.logs.String(), "level=ERROR")
			assert.Contains(t, h.logs.String(), tc.logged)
			h.assertNoPersonalData(t)
		})
	}
}

func TestAnotherMessageIsAcknowledgedWithoutHandOff(t *testing.T) {
	h := newHarness(t)

	err := h.r.Receive(context.Background(), "", strings.NewReader(`{"eventType":"EventModified","messageStub":"`+
		messageStub+`","message":[{"eventStub":"`+eventStub+`","eventTitle":"Jane's party"}]}`))

	require.NoError(t, err)
	assert.Empty(t, h.queue.items)
	assert.Equal(t, map[[3]string]int64{{outcomeIgnored, "other", ""}: 1}, h.counted(t))
	assert.Contains(t, h.logs.String(), "message_type=EventModified")
	assert.NotContains(t, h.logs.String(), "Jane")
}

func TestAnUnreadableDeliveryIsLoggedWithItsPathIdentifiers(t *testing.T) {
	h := newHarness(t)

	err := h.r.Receive(context.Background(), "InviteeOrGuestAccepted/"+messageStub,
		strings.NewReader(registrationBody("InviteeOrGuestAccepted")+"{}"))

	require.ErrorIs(t, err, ErrMalformed)
	assert.Contains(t, h.logs.String(), "message_type=InviteeOrGuestAccepted")
	assert.Contains(t, h.logs.String(), "message_id="+strings.ToLower(messageStub),
		"the failed delivery can be found in Cvent's reports and sent again")
	assert.Equal(t, map[[3]string]int64{{outcomeRejected, "InviteeOrGuestAccepted", "malformed"}: 1}, h.counted(t))
}

func TestOnlyValidPathIdentifiersAreLogged(t *testing.T) {
	for _, route := range []string{"", "Invitee.Accepted/jdoe@example.com", "InviteeOrGuestAccepted",
		"a/b/c", "Invitee Accepted/" + nilID} {
		h := newHarness(t)
		require.ErrorIs(t, h.r.Receive(context.Background(), route, strings.NewReader(`{`)), ErrMalformed)
		assert.NotContains(t, h.logs.String(), "jdoe", "%q", route)
		assert.NotContains(t, h.logs.String(), "Invitee.Accepted", "%q", route)
		assert.NotContains(t, h.logs.String(), nilID, "%q", route)
		assert.NotContains(t, h.logs.String(), "message_type=", "nothing from an invalid path: %q", route)
	}
	h := newHarness(t)
	require.ErrorIs(t, h.r.Receive(context.Background(), "/Invitee.Accepted/"+messageStub+"/", strings.NewReader(`{`)), ErrMalformed)
	assert.Contains(t, h.logs.String(), "message_id="+strings.ToLower(messageStub), "a valid ID is kept beside an invalid type")
	assert.Contains(t, h.logs.String(), "message_type=\"\"", "the invalid type is not")
}
