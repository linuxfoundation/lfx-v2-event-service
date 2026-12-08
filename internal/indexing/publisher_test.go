// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package indexing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/constants"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/types"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
)

const (
	lfid         = "jdoe"
	eventUID     = "lfx-event"
	attendeeID   = "a1b2c3d4-0000-4000-8000-000000000001"
	contactID    = "c1c2c3c4-0000-4000-8000-000000000001"
	confirmation = "CONF-98765"
)

// sender records requests and answers them with scripted outcomes, then
// Success.
type sender struct {
	mu       sync.Mutex
	requests []types.IndexRequest
	outcomes []types.Outcome
	errs     []error
	during   func()
}

func (s *sender) send(_ context.Context, objectType string, req types.IndexRequest) (types.Outcome, error) {
	if objectType != ObjectType {
		return types.Drop, errors.New("wrong object type")
	}
	s.mu.Lock()
	s.requests = append(s.requests, req)
	outcome, err := types.Success, error(nil)
	if len(s.outcomes) > 0 {
		outcome, s.outcomes = s.outcomes[0], s.outcomes[1:]
	}
	if len(s.errs) > 0 {
		err, s.errs = s.errs[0], s.errs[1:]
	}
	during := s.during
	s.mu.Unlock()
	if during != nil {
		during()
	}
	return outcome, err
}

func (s *sender) sent() []types.IndexRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]types.IndexRequest(nil), s.requests...)
}

type harness struct {
	store  *attempts.Store
	kv     jetstream.KeyValue
	sender *sender
	p      *Publisher
	reader *sdkmetric.ManualReader
	// skew moves the store's clock ahead of the real time.
	skew atomic.Int64
	keys int
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	srv, err := server.NewServer(&server.Options{
		Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true,
		JetStream: true, StoreDir: t.TempDir(),
	})
	require.NoError(t, err)
	go srv.Start()
	require.True(t, srv.ReadyForConnections(5*time.Second))
	t.Cleanup(srv.Shutdown)
	nc, err := nats.Connect(srv.ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	require.NoError(t, err)
	ctx := context.Background()
	kv, err := js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: "registrations"})
	require.NoError(t, err)

	h := &harness{kv: kv, sender: &sender{}, reader: sdkmetric.NewManualReader()}
	h.store, err = attempts.Open(ctx, js, "registrations", []byte("0123456789abcdef0123456789abcdef"),
		attempts.WithClock(func() time.Time { return time.Now().Add(time.Duration(h.skew.Load())) }))
	require.NoError(t, err)
	h.p = New(h.store, h.sender.send, WithMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(h.reader))))
	return h
}

// registrant is the principal of the n-th attempt: lfid, then others.
func registrant(n int) string {
	if n == 1 {
		return lfid
	}
	return fmt.Sprintf("%s-%d", lfid, n)
}

// confirmed records an attempt confirmed in Cvent, each of another
// registrant.
func (h *harness) confirmed(t *testing.T) *attempts.Attempt {
	t.Helper()
	ctx := context.Background()
	h.keys++
	c, err := h.store.Claim(ctx, attempts.Request{Principal: registrant(h.keys), EventUID: eventUID,
		IdempotencyKey: "key-1", RegistrationTypeID: "type-1",
		AdmissionItemID: "item-1", FormRevision: "rev-1"})
	require.NoError(t, err)
	_, err = h.store.RecordContact(ctx, c.Attempt.UID, c.LeaseToken, contactID)
	require.NoError(t, err)
	_, err = h.store.MarkCreating(ctx, c.Attempt.UID, c.LeaseToken)
	require.NoError(t, err)
	_, err = h.store.MarkAwaiting(ctx, c.Attempt.UID, attendeeID)
	require.NoError(t, err)
	a, err := h.store.Confirm(ctx, c.Attempt.UID, confirmation)
	require.NoError(t, err)
	return a
}

func (h *harness) cancelled(t *testing.T, uid string) {
	t.Helper()
	_, err := h.store.MarkCancelled(context.Background(), uid)
	require.NoError(t, err)
}

// recorded returns the state recorded as published for the attempt.
func (h *harness) recorded(t *testing.T, uid string) attempts.State {
	t.Helper()
	a, err := h.store.Get(context.Background(), uid)
	require.NoError(t, err)
	return a.Progress.PublishedState
}

func (h *harness) run(t *testing.T) {
	t.Helper()
	require.NoError(t, h.p.PublishPending(context.Background()))
}

// counts returns MetricPublications by operation and outcome.
func (h *harness) counts(t *testing.T) map[[2]string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, h.reader.Collect(context.Background(), &rm))
	out := map[[2]string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != MetricPublications {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				get := func(k string) string { v, _ := dp.Attributes.Value(attribute.Key(k)); return v.AsString() }
				out[[2]string{get("operation"), get("outcome")}] = dp.Value
			}
		}
	}
	return out
}

func fgaOf(t *testing.T, req types.IndexRequest) map[string]any {
	t.Helper()
	var op map[string]any
	require.NoError(t, json.Unmarshal(req.FGA, &op))
	return op
}

func TestAConfirmedRegistrationIsPublishedForItsRegistrantOnly(t *testing.T) {
	h := newHarness(t)
	a := h.confirmed(t)

	h.run(t)

	sent := h.sender.sent()
	require.Len(t, sent, 1)
	req := sent[0]
	assert.Equal(t, constants.ActionCreated, req.Action)
	assert.Equal(t, map[string]string{"authorization": "Bearer lfx-v2-event-service"}, req.Headers)
	assert.Equal(t, map[string]any{
		"uid":                  a.UID,
		"event_uid":            eventUID,
		"state":                "confirmed",
		"registration_type_id": "type-1",
		"admission_item_id":    "item-1",
		"created_at":           a.CreatedAt.UTC().Format(time.RFC3339),
		"updated_at":           a.UpdatedAt.UTC().Format(time.RFC3339),
	}, req.Data)
	cfg := req.IndexingConfig
	require.NotNil(t, cfg)
	require.NotNil(t, cfg.Public)
	assert.False(t, *cfg.Public)
	assert.Equal(t, a.UID, cfg.ObjectID)
	assert.Equal(t, "event_registration:"+a.UID, cfg.AccessCheckObject)
	assert.Equal(t, "viewer", cfg.AccessCheckRelation)
	assert.Equal(t, "event_registration:"+a.UID, cfg.HistoryCheckObject)
	assert.Equal(t, "viewer", cfg.HistoryCheckRelation)
	assert.Equal(t, []string{"event:" + eventUID}, cfg.ParentRefs)
	assert.Equal(t, []string{"event_uid:" + eventUID}, cfg.Tags)
	assert.Equal(t, map[string]any{
		"object_type": "event_registration",
		"operation":   "update_access",
		"data": map[string]any{
			"uid":               a.UID,
			"public":            false,
			"relations":         map[string]any{"owner": []any{lfid}},
			"references":        map[string]any{"event": []any{eventUID}},
			"exclude_relations": nil,
		},
	}, fgaOf(t, req))

	raw, err := json.Marshal(req)
	require.NoError(t, err)
	for _, secret := range []string{confirmation, attendeeID, contactID, "rev-1"} {
		assert.NotContains(t, string(raw), secret, "the index holds no Cvent identity or answers")
	}
	assert.Equal(t, map[[2]string]int64{{"update", "published"}: 1}, h.counts(t))

	h.run(t)
	assert.Len(t, h.sender.sent(), 1, "published once")
}

func TestACancellationIsPublishedAsAnUpdate(t *testing.T) {
	h := newHarness(t)
	a := h.confirmed(t)
	h.run(t)

	h.cancelled(t, a.UID)
	h.run(t)

	sent := h.sender.sent()
	require.Len(t, sent, 2)
	assert.Equal(t, constants.ActionUpdated, sent[1].Action)
	assert.Equal(t, "cancelled", sent[1].Data.(map[string]any)["state"])
	assert.Equal(t, "update_access", fgaOf(t, sent[1])["operation"], "the registrant still reads it")
}

func TestARegistrationCancelledBeforeItWasPublishedIsNeverSent(t *testing.T) {
	h := newHarness(t)
	a := h.confirmed(t)
	h.cancelled(t, a.UID)

	h.run(t)

	assert.Empty(t, h.sender.sent())
}

func TestAPublicationTheIndexerDidNotApplyIsSentAgain(t *testing.T) {
	h := newHarness(t)
	h.confirmed(t)
	h.sender.outcomes = []types.Outcome{types.Retry}

	h.run(t)
	h.run(t)
	require.Len(t, h.sender.sent(), 1, "not resent while it may still be applied")
	h.skew.Store(int64(attempts.PublishLease))
	h.run(t)

	sent := h.sender.sent()
	require.Len(t, sent, 2)
	assert.Equal(t, constants.ActionCreated, sent[1].Action, "still its first publication")
	assert.Equal(t, map[[2]string]int64{{"update", "retried"}: 1, {"update", "published"}: 1}, h.counts(t))
}

func TestSuccessWithAnErrorIsNotTrusted(t *testing.T) {
	h := newHarness(t)
	h.confirmed(t)
	h.sender.errs = []error{errors.New("reply lost")}

	h.run(t)
	h.skew.Store(int64(attempts.PublishLease))
	h.run(t)

	assert.Len(t, h.sender.sent(), 2)
}

func TestAPublicationTheIndexerRejectedIsNotResent(t *testing.T) {
	h := newHarness(t)
	a := h.confirmed(t)
	h.sender.outcomes = []types.Outcome{types.Drop}
	h.sender.errs = []error{errors.New("ERROR: rejected: invalid")}

	h.run(t)
	assert.Equal(t, attempts.StateConfirmed, h.recorded(t, a.UID), "recorded, so not resent")
	h.run(t)

	assert.Len(t, h.sender.sent(), 1, "it would be rejected again")
	assert.Equal(t, map[[2]string]int64{{"update", "dropped"}: 1}, h.counts(t))
}

func TestARunPausesWhileTheIndexerIsUnavailable(t *testing.T) {
	for name, tc := range map[string]struct {
		outcomes []types.Outcome
		sent     int
		paused   bool
	}{
		"in a row":   {[]types.Outcome{types.Retry, types.Retry, types.Retry}, maxRetries, true},
		"one landed": {[]types.Outcome{types.Retry, types.Success, types.Retry, types.Retry}, 4, false},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			for range 4 {
				h.confirmed(t)
			}
			h.sender.outcomes = tc.outcomes

			err := h.p.PublishPending(context.Background())

			assert.Equal(t, tc.paused, err != nil, "%v", err)
			assert.Len(t, h.sender.sent(), tc.sent)
		})
	}
}

func TestAPublicationAnotherReplicaHoldsIsLeftToIt(t *testing.T) {
	h := newHarness(t)
	a := h.confirmed(t)
	pub, ok, err := h.store.ClaimPublication(context.Background(), a.UID)
	require.NoError(t, err)
	require.True(t, ok)

	h.run(t)

	assert.Empty(t, h.sender.sent())
	require.NoError(t, pub.Done(context.Background()))
	h.run(t)
	assert.Empty(t, h.sender.sent(), "the other replica published it")
}

func TestAPublicationCutShortByShutdownIsNotResentWhileItMayLand(t *testing.T) {
	h := newHarness(t)
	h.confirmed(t)
	ctx, cancel := context.WithCancel(context.Background())
	h.sender.during = cancel
	// As types.SendIndexRequest answers a cancelled request.
	h.sender.outcomes = []types.Outcome{types.Retry}
	h.sender.errs = []error{context.Canceled}

	_ = h.p.PublishPending(ctx)
	h.sender.during = nil
	h.run(t)

	assert.Len(t, h.sender.sent(), 1)
	h.skew.Store(int64(attempts.PublishLease))
	h.run(t)
	assert.Len(t, h.sender.sent(), 2)
}

func TestAPublicationIsRecordedThroughShutdown(t *testing.T) {
	h := newHarness(t)
	a := h.confirmed(t)
	ctx, cancel := context.WithCancel(context.Background())
	h.sender.during = cancel

	_ = h.p.PublishPending(ctx)

	assert.Equal(t, attempts.StateConfirmed, h.recorded(t, a.UID))

	h.sender.during = nil
	h.run(t)
	assert.Len(t, h.sender.sent(), 1, "landed and recorded")
}

func TestOneReplicasPublicationCannotLandAfterAnothers(t *testing.T) {
	require.Less(t, RequestTimeout, attempts.PublishLease, "a claim outlasts its request")
	h := newHarness(t)
	a := h.confirmed(t)
	other := New(h.store, h.sender.send)
	// Replica A's confirmation gets no reply; it may still be applied.
	h.sender.outcomes = []types.Outcome{types.Retry}
	h.run(t)
	h.cancelled(t, a.UID)

	require.NoError(t, other.PublishPending(context.Background()))
	require.Len(t, h.sender.sent(), 1, "B does not send the cancellation while A's request may land")

	h.skew.Store(int64(attempts.PublishLease))
	require.NoError(t, other.PublishPending(context.Background()))
	sent := h.sender.sent()
	require.Len(t, sent, 2)
	assert.Equal(t, "cancelled", sent[1].Data.(map[string]any)["state"])
}

func TestARegistrationErasedWhileItsFirstPublicationWasInFlightIsDeleted(t *testing.T) {
	h := newHarness(t)
	a := h.confirmed(t)
	h.sender.outcomes = []types.Outcome{types.Retry}
	h.run(t)
	h.cancelled(t, a.UID)
	require.NoError(t, h.store.Erase(context.Background(), lfid, eventUID))

	h.skew.Store(int64(attempts.PublishLease))
	h.run(t)

	sent := h.sender.sent()
	require.Len(t, sent, 2)
	assert.Equal(t, constants.ActionDeleted, sent[1].Action, "whatever of it landed is deleted")
}

func TestAnUnreadableRecordDoesNotHoldUpTheOthers(t *testing.T) {
	h := erasedFour(t)
	ctx := context.Background()
	// Marks are listed in order: this one comes first.
	for k, v := range map[string]string{
		"publish.00000000-0000-4000-8000-000000000000":       "reservations.unreadable",
		"registrations.00000000-0000-4000-8000-000000000000": "reservations.unreadable",
		"reservations.unreadable":                            "{",
	} {
		_, err := h.kv.Put(ctx, k, []byte(v))
		require.NoError(t, err)
	}
	a := h.confirmed(t)

	err := h.p.PublishPending(ctx)

	require.Error(t, err)
	sent := h.sender.sent()[8:]
	require.Len(t, sent, 5, "the others are published, and the deletions sent")
	assert.Equal(t, a.UID, sent[0].Data.(map[string]any)["uid"])
	for _, req := range sent[1:] {
		assert.Equal(t, constants.ActionDeleted, req.Action)
	}
}

func TestAnErasedRegistrationIsDeletedFromTheIndexAndFGA(t *testing.T) {
	h := newHarness(t)
	a := h.confirmed(t)
	h.run(t)
	h.cancelled(t, a.UID)
	require.NoError(t, h.store.Erase(context.Background(), lfid, eventUID))

	h.run(t)
	require.Len(t, h.sender.sent(), 1, "not before a publication in flight has ended")

	h.skew.Store(int64(attempts.PublishLease))
	h.sender.outcomes = []types.Outcome{types.Retry}
	h.run(t)
	require.NoError(t, New(h.store, h.sender.send).PublishPending(context.Background()))
	require.Len(t, h.sender.sent(), 2, "another replica waits for the deletion sent")
	h.skew.Store(int64(2 * attempts.PublishLease))
	h.run(t)
	h.skew.Store(int64(3 * attempts.PublishLease))
	h.run(t)

	sent := h.sender.sent()
	require.Len(t, sent, 3, "retried, then deleted once")
	req := sent[2]
	assert.Equal(t, constants.ActionDeleted, req.Action)
	assert.Equal(t, a.UID, req.Data)
	assert.Nil(t, req.IndexingConfig)
	assert.Equal(t, map[string]any{"object_type": "event_registration", "operation": "delete_access",
		"data": map[string]any{"uid": a.UID}}, fgaOf(t, req))
	assert.Equal(t, int64(1), h.counts(t)[[2]string{"delete", "published"}])
	assert.Equal(t, int64(1), h.counts(t)[[2]string{"delete", "retried"}])
}

func TestARejectedDeletionIsSentAgainUntilApplied(t *testing.T) {
	h := newHarness(t)
	a := h.confirmed(t)
	h.run(t)
	h.cancelled(t, a.UID)
	h.run(t)
	require.NoError(t, h.store.Erase(context.Background(), lfid, eventUID))
	h.skew.Store(int64(attempts.PublishLease))
	h.sender.outcomes = []types.Outcome{types.Drop}

	h.run(t)
	h.run(t)
	require.Len(t, h.sender.sent(), 3, "not while its claim holds")
	h.skew.Store(int64(2 * attempts.PublishLease))
	h.run(t)

	assert.Len(t, h.sender.sent(), 4, "the registration cannot change, so the deletion is kept")
	assert.Equal(t, int64(1), h.counts(t)[[2]string{"delete", "dropped"}])
	assert.Equal(t, int64(1), h.counts(t)[[2]string{"delete", "published"}])
}

func TestADeletionIsSentOnceMoreAnHourLater(t *testing.T) {
	h := newHarness(t)
	a := h.confirmed(t)
	h.run(t)
	h.cancelled(t, a.UID)
	h.run(t)
	require.NoError(t, h.store.Erase(context.Background(), lfid, eventUID))
	h.skew.Store(int64(attempts.PublishLease))
	h.run(t)
	require.Len(t, h.sender.sent(), 3)

	h.skew.Store(int64(attempts.PublishLease + attempts.UnpublishRecheck))
	h.run(t)
	h.skew.Store(int64(attempts.PublishLease + 3*attempts.UnpublishRecheck))
	h.run(t)

	sent := h.sender.sent()
	require.Len(t, sent, 4, "twice in all")
	assert.Equal(t, constants.ActionDeleted, sent[3].Action)
	assert.Equal(t, a.UID, sent[3].Data)
}

func TestDeletionsPauseWhileTheIndexerIsUnavailable(t *testing.T) {
	for name, tc := range map[string]struct {
		outcomes []types.Outcome
		sent     int
		paused   bool
	}{
		"in a row":   {[]types.Outcome{types.Retry, types.Retry, types.Retry}, maxRetries, true},
		"one landed": {[]types.Outcome{types.Retry, types.Success, types.Retry, types.Retry}, 4, false},
	} {
		t.Run(name, func(t *testing.T) {
			h := erasedFour(t)
			h.sender.outcomes = tc.outcomes

			err := h.p.PublishPending(context.Background())

			assert.Equal(t, tc.paused, err != nil, "%v", err)
			assert.Len(t, h.sender.sent(), 8+tc.sent)
		})
	}
}

// erasedFour publishes, cancels and erases four registrations, whose
// deletions are then due.
func erasedFour(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t)
	var uids []string
	for range 4 {
		uids = append(uids, h.confirmed(t).UID)
	}
	h.run(t)
	for n, uid := range uids {
		h.cancelled(t, uid)
		h.run(t)
		require.NoError(t, h.store.Erase(context.Background(), registrant(n+1), eventUID))
	}
	require.Len(t, h.sender.sent(), 8)
	h.skew.Store(int64(attempts.PublishLease))
	return h
}

func TestAnUnreadableDeletionMarkIsReportedAndTheOthersAreDeleted(t *testing.T) {
	h := erasedFour(t)
	_, err := h.kv.Put(context.Background(), "unpublish.unreadable", []byte("{"))
	require.NoError(t, err)

	err = h.p.PublishPending(context.Background())

	require.Error(t, err)
	assert.Len(t, h.sender.sent(), 12)
}

func TestRunPublishesUntilStopped(t *testing.T) {
	h := newHarness(t)
	h.confirmed(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); h.p.Run(ctx) }()

	require.Eventually(t, func() bool { return len(h.sender.sent()) == 1 }, 5*time.Second, 10*time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}

func TestEachDeletionOfASlowBatchIsSentOnce(t *testing.T) {
	h := erasedFour(t)
	other := New(h.store, h.sender.send)
	sends := 0
	// Each deletion takes as long as a request may: by the fourth, more
	// than a lease has passed since the batch began, and another replica
	// runs. Sends run on this goroutine, so sends needs no lock.
	h.sender.during = func() {
		sends++
		h.skew.Add(int64(RequestTimeout))
		if sends == 4 {
			require.NoError(t, other.PublishPending(context.Background()))
		}
	}

	h.run(t)

	deleted := map[string]int{}
	for _, req := range h.sender.sent()[8:] {
		deleted[req.Data.(string)]++
	}
	assert.Len(t, deleted, 4)
	for uid, n := range deleted {
		assert.Equal(t, 1, n, uid)
	}
}

// failingClaims fails the deletion claims of one registration.
type failingClaims struct {
	*attempts.Store
	uid string
}

func (f failingClaims) ClaimUnpublication(ctx context.Context, uid string) (uint64, bool, error) {
	if uid == f.uid {
		return 0, false, errors.New("nats unavailable")
	}
	return f.Store.ClaimUnpublication(ctx, uid)
}

func TestADeletionThatCannotBeClaimedIsReportedAndTheOthersAreSent(t *testing.T) {
	h := erasedFour(t)
	due, err := h.store.DueUnpublications(context.Background())
	require.NoError(t, err)
	require.Len(t, due, 4)
	p := New(failingClaims{Store: h.store, uid: due[0]}, h.sender.send)

	err = p.PublishPending(context.Background())

	require.Error(t, err)
	assert.Len(t, h.sender.sent(), 8+3)
}
