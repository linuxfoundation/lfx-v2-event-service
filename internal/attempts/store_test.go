// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package attempts

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var testKey = []byte("0123456789abcdef0123456789abcdef")

const principal = "jdoe"

// bucket is a KV bucket with its stream.
type bucket struct {
	jetstream.KeyValue
	stream jetstream.Stream
	js     jetstream.JetStream
}

// messages counts the messages kept in the bucket, markers included.
func (b *bucket) messages(t *testing.T) uint64 {
	t.Helper()
	info, err := b.stream.Info(context.Background())
	require.NoError(t, err)
	return info.State.Msgs
}

// newBucket starts a JetStream server and returns a function connecting a new
// client, as another replica would, to one KV bucket on it.
func newBucket(t *testing.T) func() *bucket {
	t.Helper()
	srv, err := server.NewServer(&server.Options{
		Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true,
		JetStream: true, StoreDir: t.TempDir(),
	})
	require.NoError(t, err)
	go srv.Start()
	require.True(t, srv.ReadyForConnections(5*time.Second))
	t.Cleanup(srv.Shutdown)

	connect := func() *bucket {
		nc, err := nats.Connect(srv.ClientURL())
		require.NoError(t, err)
		t.Cleanup(nc.Close)
		js, err := jetstream.New(nc)
		require.NoError(t, err)
		kv, err := js.CreateOrUpdateKeyValue(context.Background(), jetstream.KeyValueConfig{Bucket: "registrations"})
		require.NoError(t, err)
		stream, err := js.Stream(context.Background(), "KV_registrations")
		require.NoError(t, err)
		return &bucket{KeyValue: kv, stream: stream, js: js}
	}
	return connect
}

// clock is a settable time source.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newStore(t *testing.T, kv jetstream.KeyValue, c *clock) *Store {
	t.Helper()
	var stream jetstream.Stream
	switch b := kv.(type) {
	case *bucket:
		stream = b.stream
	case *racingReplicated:
		stream = b.KeyValue.(*bucket).stream
	case *eraseHooks:
		stream = b.stream
	}
	s, err := New(kv, stream, testKey)
	require.NoError(t, err)
	if c != nil {
		s.now = c.Now
	}
	return s
}

func request(key string) Request {
	return Request{
		Principal:          principal,
		EventUID:           "lfx-event",
		IdempotencyKey:     key,
		RegistrationTypeID: "50221cf5-5496-4c34-9ec0-3b52b1bf1204",
		AdmissionItemID:    "b293b391-7fa0-46b9-bd66-01d3e0b2814d",
		FormRevision:       "rev-1",
		ReferenceID:        "utm_source=lfx",
	}
}

func claimNew(t *testing.T, s *Store, req Request) *Claim {
	t.Helper()
	c, err := s.Claim(context.Background(), req)
	require.NoError(t, err)
	require.True(t, c.New)
	return c
}

func TestClaimThenReplayReturnsTheSameAttempt(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)

	_, err := s.Lookup(ctx, request("key-1"))
	require.ErrorIs(t, err, ErrNotFound)

	first := claimNew(t, s, request("key-1"))
	assert.Equal(t, StateStarted, first.Attempt.State)
	assert.Equal(t, principal, first.Attempt.Principal)
	assert.NotEmpty(t, first.LeaseToken)

	// The response was lost after the create began; the client retries.
	_, err = s.MarkCreating(ctx, first.Attempt.UID, first.LeaseToken)
	require.NoError(t, err)
	_, err = s.MarkOutcomeUnknown(ctx, first.Attempt.UID, "create_timeout")
	require.NoError(t, err)

	replay, err := s.Claim(ctx, request("key-1"))
	require.NoError(t, err)
	assert.False(t, replay.New, "a replay never starts another create")
	assert.Empty(t, replay.LeaseToken)
	assert.Equal(t, first.Attempt.UID, replay.Attempt.UID)
	assert.Equal(t, StateOutcomeUnknown, replay.Attempt.State)

	looked, err := s.Lookup(ctx, request("key-1"))
	require.NoError(t, err)
	assert.Equal(t, first.Attempt.UID, looked.UID, "recovered from KV alone, without Cvent or the form")
}

func TestReusedKeyWithDifferentDetectableFieldsConflicts(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)
	claimNew(t, s, request("key-1"))

	for name, change := range map[string]func(*Request){
		"ticket":    func(r *Request) { r.RegistrationTypeID = "7d3c9a51-0000-4000-8000-000000000001" },
		"item":      func(r *Request) { r.AdmissionItemID = "7d3c9a51-0000-4000-8000-000000000002" },
		"revision":  func(r *Request) { r.FormRevision = "rev-2" },
		"reference": func(r *Request) { r.ReferenceID = "utm_source=email" },
	} {
		t.Run(name, func(t *testing.T) {
			req := request("key-1")
			change(&req)

			_, err := s.Lookup(ctx, req)
			assert.ErrorIs(t, err, ErrIdempotencyConflict)
			_, err = s.Claim(ctx, req)
			assert.ErrorIs(t, err, ErrIdempotencyConflict)
		})
	}

	req := request("key-1")
	req.RegistrationTypeID = strings.ToUpper(req.RegistrationTypeID)
	_, err := s.Lookup(ctx, req)
	assert.NoError(t, err, "Cvent IDs compare case-insensitively")
}

func TestKeysAreScopedToPrincipalAndEvent(t *testing.T) {
	s := newStore(t, newBucket(t)(), nil)
	first := claimNew(t, s, request("key-1"))

	other := request("key-1")
	other.Principal = "asmith"
	second := claimNew(t, s, other)

	otherEvent := request("key-1")
	otherEvent.EventUID = "another-event"
	third := claimNew(t, s, otherEvent)

	assert.NotEqual(t, first.Attempt.UID, second.Attempt.UID)
	assert.NotEqual(t, first.Attempt.UID, third.Attempt.UID)
}

func TestConcurrentReplicasCannotClaimTwice(t *testing.T) {
	connect := newBucket(t)
	kv := connect()
	replicas := []*Store{newStore(t, kv, nil), newStore(t, connect(), nil), newStore(t, connect(), nil)}

	for name, keyFor := range map[string]func(i int) string{
		"different keys": func(i int) string { return "key-" + string(rune('a'+i)) },
		"same key":       func(int) string { return "same-key" },
	} {
		t.Run(name, func(t *testing.T) {
			const requests = 12
			event := "event-" + strings.ReplaceAll(name, " ", "-")
			claims := make([]*Claim, requests)
			errs := make([]error, requests)
			var wg sync.WaitGroup
			for i := range requests {
				wg.Go(func() {
					req := request(keyFor(i))
					req.EventUID = event
					claims[i], errs[i] = replicas[i%len(replicas)].Claim(context.Background(), req)
				})
			}
			wg.Wait()

			var winner string
			for i := range requests {
				if errs[i] == nil && claims[i].New {
					require.Empty(t, winner, "only one attempt may claim the reservation")
					winner = claims[i].Attempt.UID
				}
			}
			require.NotEmpty(t, winner)
			for i := range requests {
				var busy *BusyError
				switch {
				case errors.As(errs[i], &busy):
					assert.Equal(t, winner, busy.Attempt.UID)
				case errs[i] == nil:
					assert.Equal(t, winner, claims[i].Attempt.UID, "a same-key replay gets the winner")
				default:
					t.Errorf("unexpected error: %v", errs[i])
				}
			}

			// Losing claims removed their pointers: only the winner's is left.
			recordKey := replicas[0].recordKey(principal, event)
			keys, err := kv.Keys(context.Background())
			require.NoError(t, err)
			pointers := 0
			for _, key := range keys {
				if strings.HasPrefix(key, pointerPrefix) {
					entry, err := kv.Get(context.Background(), key)
					require.NoError(t, err)
					if string(entry.Value()) == recordKey {
						pointers++
						assert.Equal(t, pointerPrefix+winner, key)
					}
				}
			}
			assert.Equal(t, 1, pointers)
		})
	}
}

func TestReservationIsReleasedOnlyByRejectionOrCancellation(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)

	first := claimNew(t, s, request("key-1"))
	_, err := s.Reject(ctx, first.Attempt.UID, "form_changed")
	require.NoError(t, err)

	second := claimNew(t, s, request("key-2"))
	_, err = s.MarkCreating(ctx, second.Attempt.UID, second.LeaseToken)
	require.NoError(t, err)
	_, err = s.MarkAwaiting(ctx, second.Attempt.UID, "attendee-1")
	require.NoError(t, err)
	confirmed, err := s.Confirm(ctx, second.Attempt.UID, "ABC123")
	require.NoError(t, err)
	assert.Equal(t, "ABC123", confirmed.ConfirmationNumber)

	var busy *BusyError
	_, err = s.Claim(ctx, request("key-3"))
	require.ErrorAs(t, err, &busy, "a confirmed registration blocks another")
	assert.Equal(t, StateConfirmed, busy.Attempt.State)

	_, err = s.MarkCancelled(ctx, second.Attempt.UID)
	require.NoError(t, err)
	claimNew(t, s, request("key-3"))
}

func TestExpiredLeaseBeforeCreateIsSuperseded(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)}
	s := newStore(t, newBucket(t)(), c)
	first := claimNew(t, s, request("key-1"))

	_, err := s.Claim(ctx, request("key-2"))
	var busy *BusyError
	require.ErrorAs(t, err, &busy, "a live lease holds the reservation")

	c.Advance(DefaultLease) // the first request's process died before any write
	second := claimNew(t, s, request("key-2"))

	old, err := s.Get(ctx, first.Attempt.UID)
	require.NoError(t, err)
	assert.Equal(t, StateRejected, old.State)
	assert.Equal(t, ErrorAbandonedBeforeCreate, old.ErrorCode)

	_, err = s.MarkCreating(ctx, first.Attempt.UID, first.LeaseToken)
	assert.ErrorIs(t, err, ErrLeaseLost, "the superseded request cannot start its write")
	_, err = s.RecordContact(ctx, first.Attempt.UID, first.LeaseToken, "contact-1")
	assert.ErrorIs(t, err, ErrLeaseLost)
	_, err = s.MarkCreating(ctx, second.Attempt.UID, first.LeaseToken)
	assert.ErrorIs(t, err, ErrLeaseLost, "another attempt's token does not work")
}

func TestReplayOfAnAbandonedAttemptReportsItClosed(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)}
	kv := newBucket(t)()
	s := newStore(t, kv, c)
	first := claimNew(t, s, request("key-1"))

	c.Advance(DefaultLease) // the request died before creating_in_cvent

	looked, err := s.Lookup(ctx, request("key-1"))
	require.NoError(t, err)
	assert.Equal(t, StateRejected, looked.State, "reads never show a started attempt that will not move")
	assert.Equal(t, ErrorAbandonedBeforeCreate, looked.ErrorCode)
	got, err := s.Get(ctx, first.Attempt.UID)
	require.NoError(t, err)
	assert.Equal(t, StateRejected, got.State)

	replay, err := s.Claim(ctx, request("key-1"))
	require.NoError(t, err)
	assert.False(t, replay.New)
	assert.Equal(t, StateRejected, replay.Attempt.State)

	rec, _, err := s.load(ctx, s.recordKey(principal, "lfx-event"))
	require.NoError(t, err)
	assert.Equal(t, StateRejected, rec.Attempts[0].State, "the replay closed it in KV")
	_, err = s.MarkCreating(ctx, first.Attempt.UID, first.LeaseToken)
	assert.ErrorIs(t, err, ErrLeaseLost)

	claimNew(t, s, request("key-2"))
}

func TestExpiredLeaseAloneDoesNotAuthorizeTheWrite(t *testing.T) {
	c := &clock{now: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)}
	s := newStore(t, newBucket(t)(), c)
	first := claimNew(t, s, request("key-1"))

	c.Advance(DefaultLease)

	_, err := s.MarkCreating(context.Background(), first.Attempt.UID, first.LeaseToken)
	assert.ErrorIs(t, err, ErrLeaseLost)
}

func TestLeaseExpiryNeverReleasesAnUncertainCreate(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)}
	s := newStore(t, newBucket(t)(), c)
	first := claimNew(t, s, request("key-1"))
	_, err := s.MarkCreating(ctx, first.Attempt.UID, first.LeaseToken)
	require.NoError(t, err)

	for _, mark := range []func() error{
		func() error { return nil }, // the process died after recording creating_in_cvent
		func() error { _, err := s.MarkOutcomeUnknown(ctx, first.Attempt.UID, "create_timeout"); return err },
		func() error { _, err := s.MarkNeedsAttention(ctx, first.Attempt.UID, "ambiguous_attendee"); return err },
	} {
		require.NoError(t, mark())
		c.Advance(24 * time.Hour)

		_, err := s.Claim(ctx, request("key-2"))
		var busy *BusyError
		require.ErrorAs(t, err, &busy)
		assert.Equal(t, first.Attempt.UID, busy.Attempt.UID)
	}
}

func TestPartialClaimIsInvisible(t *testing.T) {
	ctx := context.Background()
	kv := newBucket(t)()
	s := newStore(t, kv, nil)
	// The process died after writing the pointer, before the record claim.
	orphan := uuid.NewString()
	_, err := kv.Create(ctx, pointerPrefix+orphan, []byte(s.recordKey(principal, "lfx-event")))
	require.NoError(t, err)

	_, err = s.Get(ctx, orphan)
	assert.ErrorIs(t, err, ErrNotFound)
	_, err = s.MarkCreating(ctx, orphan, "token")
	assert.ErrorIs(t, err, ErrNotFound)

	claim := claimNew(t, s, request("key-1"))
	_, err = s.Get(ctx, orphan)
	assert.ErrorIs(t, err, ErrNotFound, "the orphan stays unknown once the record exists")
	got, err := s.Get(ctx, claim.Attempt.UID)
	require.NoError(t, err)
	assert.Equal(t, StateStarted, got.State)
}

func TestIdentityAndConfirmationNumberAreProtected(t *testing.T) {
	ctx := context.Background()
	kv := newBucket(t)()
	s := newStore(t, kv, nil)
	claim := claimNew(t, s, request("key-1"))
	_, err := s.MarkCreating(ctx, claim.Attempt.UID, claim.LeaseToken)
	require.NoError(t, err)
	_, err = s.MarkAwaiting(ctx, claim.Attempt.UID, "attendee-1")
	require.NoError(t, err)
	_, err = s.Confirm(ctx, claim.Attempt.UID, "CONF-98765")
	require.NoError(t, err)

	keys, err := kv.Keys(ctx)
	require.NoError(t, err)
	for _, key := range keys {
		assert.NotContains(t, key, principal)
		assert.NotContains(t, key, "key-1", "idempotency keys are hashed")
		entry, err := kv.Get(ctx, key)
		require.NoError(t, err)
		assert.NotContains(t, string(entry.Value()), principal)
		assert.NotContains(t, string(entry.Value()), "CONF-98765")
		assert.NotContains(t, string(entry.Value()), "utm_source", "the reference is only fingerprinted")
	}

	other, err := New(kv, kv.stream, []byte("another-key-another-key-another!"))
	require.NoError(t, err)
	_, err = other.Get(ctx, claim.Attempt.UID)
	assert.Error(t, err, "another key cannot read the identity")
}

func TestTransitionsAreChecked(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)
	claim := claimNew(t, s, request("key-1"))
	uid := claim.Attempt.UID

	_, err := s.MarkAwaiting(ctx, uid, "attendee-1")
	assert.ErrorIs(t, err, ErrInvalidTransition, "no attendee before the create began")
	_, err = s.Reject(ctx, uid, "Cvent said: invalid answer 'Vegan'")
	assert.ErrorIs(t, err, ErrInvalidRequest, "error codes cannot carry text")

	_, err = s.MarkCreating(ctx, uid, claim.LeaseToken)
	require.NoError(t, err)
	_, err = s.Confirm(ctx, uid, "ABC123")
	assert.ErrorIs(t, err, ErrInvalidTransition, "no confirmation without an attendee read-back")
	_, err = s.MarkAwaiting(ctx, uid, "attendee-1")
	require.NoError(t, err)
	_, err = s.MarkAwaiting(ctx, uid, "attendee-1")
	assert.NoError(t, err, "repeating a transition is harmless")
	_, err = s.MarkAwaiting(ctx, uid, "attendee-2")
	assert.ErrorIs(t, err, ErrInvalidTransition, "a recorded attendee is never replaced")
	_, err = s.Reject(ctx, uid, "rejected")
	assert.ErrorIs(t, err, ErrInvalidTransition, "an attendee that exists cannot be rejected")
	for _, mark := range []func() error{
		func() error { _, err := s.MarkOutcomeUnknown(ctx, uid, "read_back_failed"); return err },
		func() error { _, err := s.MarkNeedsAttention(ctx, uid, "read_back_failed"); return err },
	} {
		require.NoError(t, mark())
		_, err = s.Reject(ctx, uid, "rejected")
		assert.ErrorIs(t, err, ErrInvalidTransition, "a recorded attendee is never released by rejection")
	}
	_, err = s.Claim(ctx, request("key-2"))
	var busy *BusyError
	assert.ErrorAs(t, err, &busy, "the reservation is still held")

	a, err := s.RecordReconciliation(ctx, uid)
	require.NoError(t, err)
	assert.Equal(t, 1, a.Progress.ReconcileCount)
}

func TestRecordsStayBounded(t *testing.T) {
	ctx := context.Background()
	kv := newBucket(t)()
	s := newStore(t, kv, nil)
	var uids []string
	for i := range maxAttempts + 5 {
		claim := claimNew(t, s, request("key-"+string(rune('A'+i))))
		uids = append(uids, claim.Attempt.UID)
		_, err := s.Reject(ctx, claim.Attempt.UID, "form_changed")
		require.NoError(t, err)
	}

	rec, _, err := s.load(ctx, s.recordKey(principal, "lfx-event"))
	require.NoError(t, err)
	assert.LessOrEqual(t, len(rec.Attempts), maxAttempts)
	_, err = s.Get(ctx, uids[0])
	assert.ErrorIs(t, err, ErrNotFound, "the oldest released attempt was dropped")
	_, err = kv.Get(ctx, pointerPrefix+uids[0])
	assert.ErrorIs(t, err, jetstream.ErrKeyNotFound, "with its pointer")
	_, err = s.Get(ctx, uids[len(uids)-1])
	assert.NoError(t, err)
}

func TestInvalidRequestsAreRefused(t *testing.T) {
	s := newStore(t, newBucket(t)(), nil)
	for name, change := range map[string]func(*Request){
		"no principal":        func(r *Request) { r.Principal = "" },
		"no event":            func(r *Request) { r.EventUID = " " },
		"no key":              func(r *Request) { r.IdempotencyKey = "" },
		"key with spaces":     func(r *Request) { r.IdempotencyKey = "a b" },
		"key too long":        func(r *Request) { r.IdempotencyKey = strings.Repeat("k", maxIdempotencyKeyLength+1) },
		"no ticket":           func(r *Request) { r.AdmissionItemID = "" },
		"no form revision":    func(r *Request) { r.FormRevision = "" },
		"control char in key": func(r *Request) { r.IdempotencyKey = "a\x00" },
	} {
		t.Run(name, func(t *testing.T) {
			req := request("key-1")
			change(&req)
			_, err := s.Claim(context.Background(), req)
			assert.ErrorIs(t, err, ErrInvalidRequest)
		})
	}
}

func TestExportAndErase(t *testing.T) {
	ctx := context.Background()
	kv := newBucket(t)()
	s := newStore(t, kv, nil)

	none, err := s.Export(ctx, principal, "lfx-event")
	require.NoError(t, err)
	assert.Empty(t, none)
	require.NoError(t, s.Erase(ctx, principal, "lfx-event"), "erasing nothing succeeds")

	other := request("key-other")
	other.EventUID = "other-event"
	kept := claimNew(t, s, other)

	first := claimNew(t, s, request("key-1"))
	_, err = s.MarkCreating(ctx, first.Attempt.UID, first.LeaseToken)
	require.NoError(t, err)
	_, err = s.MarkAwaiting(ctx, first.Attempt.UID, "attendee-1")
	require.NoError(t, err)
	_, err = s.Confirm(ctx, first.Attempt.UID, "ABC123")
	require.NoError(t, err)

	var busy *BusyError
	require.ErrorAs(t, s.Erase(ctx, principal, "lfx-event"), &busy, "a held reservation is not released by erasure")
	assert.Equal(t, first.Attempt.UID, busy.Attempt.UID)

	_, err = s.MarkCancelled(ctx, first.Attempt.UID)
	require.NoError(t, err)
	second := claimNew(t, s, request("key-2"))
	_, err = s.Reject(ctx, second.Attempt.UID, "form_changed")
	require.NoError(t, err)
	// A pointer left by an interrupted claim.
	orphan := uuid.NewString()
	_, err = kv.Create(ctx, pointerPrefix+orphan, []byte(s.recordKey(principal, "lfx-event")))
	require.NoError(t, err)

	exported, err := s.Export(ctx, principal, "lfx-event")
	require.NoError(t, err)
	require.Len(t, exported, 2)
	assert.Equal(t, principal, exported[0].Principal)
	assert.Empty(t, exported[0].ConfirmationNumber, "a cancelled registration's confirmation number is forgotten")
	assert.Equal(t, StateRejected, exported[1].State)

	require.NoError(t, s.Erase(ctx, principal, "lfx-event"))
	assert.Equal(t, uint64(2), kv.messages(t), "only the other event's record and pointer are left, no markers")

	for _, uid := range []string{first.Attempt.UID, second.Attempt.UID, orphan} {
		_, err := kv.Get(ctx, pointerPrefix+uid)
		assert.ErrorIs(t, err, jetstream.ErrKeyNotFound, "pointer %s is purged", uid)
	}
	_, err = kv.Get(ctx, s.recordKey(principal, "lfx-event"))
	assert.ErrorIs(t, err, jetstream.ErrKeyNotFound)
	exported, err = s.Export(ctx, principal, "lfx-event")
	require.NoError(t, err)
	assert.Empty(t, exported)

	got, err := s.Get(ctx, kept.Attempt.UID)
	require.NoError(t, err, "other events are untouched")
	assert.Equal(t, "other-event", got.EventUID)

	replay := claimNew(t, s, request("key-1"))
	assert.NotEqual(t, first.Attempt.UID, replay.Attempt.UID, "erased idempotency keys are forgotten")
}

// racingReplicated makes the next Update or Purge lose its compare-and-set to
// a concurrent write, and reports the conflict the way a replicated (R>1)
// bucket does: as ErrKeyRevisionMismatch, which does not match ErrKeyExists.
type racingReplicated struct {
	jetstream.KeyValue
	races int
}

func (r *racingReplicated) race(ctx context.Context, key string) {
	if r.races == 0 {
		return
	}
	r.races--
	entry, err := r.Get(ctx, key)
	if err == nil {
		_, _ = r.KeyValue.Update(ctx, key, entry.Value(), entry.Revision())
	}
}

func asReplicated(err error) error {
	if errors.Is(err, jetstream.ErrKeyExists) {
		return fmt.Errorf("wrong last sequence: %w", jetstream.ErrKeyRevisionMismatch)
	}
	return err
}

func (r *racingReplicated) Update(ctx context.Context, key string, value []byte, rev uint64) (uint64, error) {
	r.race(ctx, key)
	n, err := r.KeyValue.Update(ctx, key, value, rev)
	return n, asReplicated(err)
}

func (r *racingReplicated) Purge(ctx context.Context, key string, opts ...jetstream.KVDeleteOpt) error {
	r.race(ctx, key)
	return asReplicated(r.KeyValue.Purge(ctx, key, opts...))
}

func TestReplicatedConflictsAreRetried(t *testing.T) {
	ctx := context.Background()
	kv := &racingReplicated{KeyValue: newBucket(t)()}
	s := newStore(t, kv, nil)

	first := claimNew(t, s, request("key-1"))
	kv.races = 1
	_, err := s.Reject(ctx, first.Attempt.UID, "form_changed")
	require.NoError(t, err, "a state change is retried")

	kv.races = 1
	second, err := s.Claim(ctx, request("key-2"))
	require.NoError(t, err, "a claim is retried")
	require.True(t, second.New)
	_, err = s.Reject(ctx, second.Attempt.UID, "form_changed")
	require.NoError(t, err)

	kv.races = 1
	require.NoError(t, s.Erase(ctx, principal, "lfx-event"), "an erase is retried")
	exported, err := s.Export(ctx, principal, "lfx-event")
	require.NoError(t, err)
	assert.Empty(t, exported)
}

func TestChurnLeavesNoMarkers(t *testing.T) {
	ctx := context.Background()
	kv := newBucket(t)()
	s := newStore(t, kv, nil)

	for i := range maxAttempts + 10 {
		c := claimNew(t, s, request(fmt.Sprintf("key-%d", i)))
		var busy *BusyError
		_, err := s.Claim(ctx, request(fmt.Sprintf("busy-%d", i)))
		require.ErrorAs(t, err, &busy)
		_, err = s.Reject(ctx, c.Attempt.UID, "form_changed")
		require.NoError(t, err)
	}
	// The record and the pointers of the attempts it still holds; pruned
	// attempts and busy claims leave nothing behind.
	assert.Equal(t, uint64(1+maxAttempts), kv.messages(t))
}

// eraseHooks runs hooks inside an erase: onScan when it starts scanning for
// pointers, onGet after the given read of the record key returns. A hook runs
// once; an onScan or onGet error fails that call.
type eraseHooks struct {
	*bucket
	onScan func() error
	key    string
	reads  int
	onGet  func() error
	// onUpdate runs before the next update of the record key.
	onUpdate func()
	// onDelete runs once, before the next delete of a key.
	onDelete func(key string)
}

func (h *eraseHooks) Delete(ctx context.Context, key string, opts ...jetstream.KVDeleteOpt) error {
	if hook := h.onDelete; hook != nil {
		h.onDelete = nil
		hook(key)
	}
	return h.bucket.Delete(ctx, key, opts...)
}

func (h *eraseHooks) Update(ctx context.Context, key string, value []byte, rev uint64) (uint64, error) {
	if hook := h.onUpdate; hook != nil && key == h.key {
		h.onUpdate = nil
		hook()
	}
	return h.bucket.Update(ctx, key, value, rev)
}

func (h *eraseHooks) ListKeysFiltered(ctx context.Context, filters ...string) (jetstream.KeyLister, error) {
	if hook := h.onScan; hook != nil {
		h.onScan = nil
		if err := hook(); err != nil {
			return nil, err
		}
	}
	return h.bucket.ListKeysFiltered(ctx, filters...)
}

func (h *eraseHooks) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	entry, err := h.bucket.Get(ctx, key)
	if key == h.key && h.onGet != nil {
		if h.reads--; h.reads == 0 {
			hook := h.onGet
			h.onGet = nil
			if hookErr := hook(); hookErr != nil {
				return nil, hookErr
			}
		}
	}
	return entry, err
}

func rejectedAttempt(t *testing.T, s *Store, key string) *Claim {
	t.Helper()
	c := claimNew(t, s, request(key))
	_, err := s.Reject(context.Background(), c.Attempt.UID, "form_changed")
	require.NoError(t, err)
	return c
}

func TestClaimDuringEraseKeepsItsPointer(t *testing.T) {
	ctx := context.Background()

	check := func(t *testing.T, b *bucket, s *Store, old, fresh *Claim) {
		t.Helper()
		_, err := s.Get(ctx, old.Attempt.UID)
		assert.ErrorIs(t, err, ErrNotFound)
		require.NotNil(t, fresh)
		assert.NotEqual(t, old.Attempt.UID, fresh.Attempt.UID, "the erased idempotency key is forgotten")
		_, err = s.MarkCreating(ctx, fresh.Attempt.UID, fresh.LeaseToken)
		require.NoError(t, err, "the new attempt can still record its progress")
		assert.Equal(t, uint64(3), b.messages(t), "the new record, its pointer and its reconciliation mark")
	}

	t.Run("saved before the scan", func(t *testing.T) {
		b := newBucket(t)()
		kv := &eraseHooks{bucket: b}
		s := newStore(t, kv, nil)
		old := rejectedAttempt(t, s, "key-1")

		var fresh *Claim
		kv.onScan = func() error { fresh = claimNew(t, newStore(t, b, nil), request("key-1")); return nil }
		require.NoError(t, s.Erase(ctx, principal, "lfx-event"))
		check(t, b, s, old, fresh)
	})

	// The claim writes its pointer before the scan and saves just after the
	// erase read which attempts are live: the erase removes the pointer as an
	// orphan, then writes it back.
	t.Run("saved after the live check", func(t *testing.T) {
		b := newBucket(t)()
		eraser := &eraseHooks{bucket: b}
		s := newStore(t, eraser, nil)
		eraser.key = s.recordKey(principal, "lfx-event")
		old := rejectedAttempt(t, s, "key-1")

		claimer := &eraseHooks{bucket: b, key: eraser.key}
		paused, resume := make(chan struct{}), make(chan struct{})
		claimer.onUpdate = func() { close(paused); <-resume }
		var fresh *Claim
		var claimErr error
		done := make(chan struct{})
		go func() {
			defer close(done)
			fresh, claimErr = newStore(t, claimer, nil).Claim(ctx, request("key-2"))
		}()
		<-paused
		eraser.onScan = func() error {
			eraser.reads, eraser.onGet = 1, func() error { close(resume); <-done; return nil }
			return nil
		}
		require.NoError(t, s.Erase(ctx, principal, "lfx-event"))
		require.NoError(t, claimErr)
		check(t, b, s, old, fresh)
	})
}

func TestConcurrentEraseIsNotUndone(t *testing.T) {
	ctx := context.Background()
	b := newBucket(t)()
	kv := &eraseHooks{bucket: b}
	s := newStore(t, kv, nil)
	other := newStore(t, b, nil)
	kv.key = s.recordKey(principal, "lfx-event")
	rejectedAttempt(t, s, "key-1")

	// A claim lands during the first erase. After that erase reads it as
	// live, the claim is rejected and a second erase removes everything,
	// before the first writes the claim's pointer back.
	kv.onScan = func() error {
		fresh := claimNew(t, other, request("key-2"))
		kv.reads, kv.onGet = 2, func() error {
			_, err := other.Reject(ctx, fresh.Attempt.UID, "form_changed")
			require.NoError(t, err)
			require.NoError(t, other.Erase(ctx, principal, "lfx-event"))
			return nil
		}
		return nil
	}
	require.NoError(t, s.Erase(ctx, principal, "lfx-event"))
	assert.Equal(t, uint64(0), b.messages(t), "no erased pointer is written back")
}

func TestClaimRestoresAPointerRemovedBeforeItsSave(t *testing.T) {
	ctx := context.Background()
	b := newBucket(t)()
	kv := &eraseHooks{bucket: b}
	s := newStore(t, kv, nil)
	kv.key = s.recordKey(principal, "lfx-event")
	rejectedAttempt(t, s, "key-1")

	// An erase that read no live attempt removes the new pointer as an
	// orphan before the claim's save.
	kv.onUpdate = func() {
		keys, err := b.ListKeysFiltered(ctx, pointerPrefix+">")
		require.NoError(t, err)
		for k := range keys.Keys() {
			require.NoError(t, s.forgetPointer(ctx, k))
		}
	}
	c := claimNew(t, s, request("key-2"))
	_, err := s.Get(ctx, c.Attempt.UID)
	require.NoError(t, err)
}

func TestInterruptedEraseIsCompleted(t *testing.T) {
	ctx := context.Background()

	t.Run("by a later erase after a new claim", func(t *testing.T) {
		b := newBucket(t)()
		kv := &eraseHooks{bucket: b}
		s := newStore(t, kv, nil)
		rejectedAttempt(t, s, "key-1")

		crash := errors.New("crash")
		kv.onScan = func() error { return crash }
		require.ErrorIs(t, s.Erase(ctx, principal, "lfx-event"), crash)

		rejectedAttempt(t, s, "key-2")
		require.NoError(t, s.Erase(ctx, principal, "lfx-event"))
		assert.Equal(t, uint64(0), b.messages(t), "the first erase's pointer is gone too")
	})

	t.Run("by a retry after the record purge", func(t *testing.T) {
		kv := newBucket(t)()
		s := newStore(t, kv, nil)
		// A claim died before saving, and an erase died after purging the
		// record: an orphan pointer and a purge marker are left.
		_, err := kv.Create(ctx, pointerPrefix+uuid.NewString(), []byte(s.recordKey(principal, "lfx-event")))
		require.NoError(t, err)
		rejectedAttempt(t, s, "key-1")
		require.NoError(t, kv.Purge(ctx, s.recordKey(principal, "lfx-event")))

		require.NoError(t, s.Erase(ctx, principal, "lfx-event"))
		assert.Equal(t, uint64(0), kv.messages(t))
	})

	// A claim saves after the erase read which attempts are live and starts
	// its create; the erase removes its pointer as an orphan and dies before
	// writing it back. The retry is refused, but restores the pointer.
	t.Run("by a retry after a concurrent claim lost its pointer", func(t *testing.T) {
		b := newBucket(t)()
		eraser := &eraseHooks{bucket: b}
		s := newStore(t, eraser, nil)
		eraser.key = s.recordKey(principal, "lfx-event")
		rejectedAttempt(t, s, "key-1")

		claimer := &eraseHooks{bucket: b, key: eraser.key}
		other := newStore(t, claimer, nil)
		paused, resume := make(chan struct{}), make(chan struct{})
		claimer.onUpdate = func() { close(paused); <-resume }
		var fresh *Claim
		var claimErr error
		done := make(chan struct{})
		go func() {
			defer close(done)
			fresh, claimErr = other.Claim(ctx, request("key-2"))
		}()
		<-paused
		crash := errors.New("crash")
		eraser.onScan = func() error {
			eraser.reads, eraser.onGet = 1, func() error {
				close(resume)
				<-done
				require.NoError(t, claimErr)
				_, err := other.MarkCreating(ctx, fresh.Attempt.UID, fresh.LeaseToken)
				require.NoError(t, err)
				eraser.reads, eraser.onGet = 1, func() error { return crash }
				return nil
			}
			return nil
		}
		require.ErrorIs(t, s.Erase(ctx, principal, "lfx-event"), crash)
		_, err := s.Get(ctx, fresh.Attempt.UID)
		require.ErrorIs(t, err, ErrNotFound, "the interrupted erase removed the pointer")

		var busy *BusyError
		require.ErrorAs(t, s.Erase(ctx, principal, "lfx-event"), &busy)
		_, err = s.MarkAwaiting(ctx, fresh.Attempt.UID, "attendee-1")
		require.NoError(t, err, "the held attempt can record its outcome again")
	})
}

func TestBucketWithTTLIsRefused(t *testing.T) {
	ctx := context.Background()
	js := newBucket(t)().js
	_, err := js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: "expiring", TTL: time.Hour})
	require.NoError(t, err)

	_, err = Open(ctx, js, "expiring", testKey)
	assert.ErrorContains(t, err, "TTL")
	_, err = Open(ctx, js, "registrations", testKey)
	assert.NoError(t, err)
}

func TestOpeningAMissingBucketSaysSo(t *testing.T) {
	b := newBucket(t)()

	_, err := Open(context.Background(), b.js, "missing", make([]byte, 32))

	assert.ErrorIs(t, err, jetstream.ErrBucketNotFound, "callers tell a missing bucket from a passing failure")
}

func TestMarkReaccepting(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)
	claim := claimNew(t, s, request("key-1"))
	uid := claim.Attempt.UID

	_, err := s.MarkReaccepting(ctx, uid, claim.LeaseToken, "")
	assert.ErrorIs(t, err, ErrInvalidRequest)
	_, err = s.MarkReaccepting(ctx, uid, "another-lease", "attendee-1")
	assert.ErrorIs(t, err, ErrLeaseLost)

	a, err := s.MarkReaccepting(ctx, uid, claim.LeaseToken, "attendee-1")
	require.NoError(t, err)
	assert.Equal(t, StateCreatingInCvent, a.State)
	assert.Equal(t, "attendee-1", a.ReacceptAttendeeID)
	assert.Empty(t, a.AttendeeID, "not the attempt's attendee until the write is known")
	got, err := s.Get(ctx, uid)
	require.NoError(t, err)
	assert.Equal(t, "attendee-1", got.ReacceptAttendeeID, "it is stored")

	rejected, err := s.Reject(ctx, uid, "cvent_rejected")
	require.NoError(t, err, "a refused write can still be rejected")
	assert.Equal(t, StateRejected, rejected.State)
}

func TestAReacceptedAttendeeIsFoundFromItsNewAttempt(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)
	first := claimNew(t, s, request("key-1"))
	_, err := s.MarkCreating(ctx, first.Attempt.UID, first.LeaseToken)
	require.NoError(t, err)
	_, err = s.MarkAwaiting(ctx, first.Attempt.UID, "attendee-1")
	require.NoError(t, err)
	_, err = s.Confirm(ctx, first.Attempt.UID, "CONF-1")
	require.NoError(t, err)
	_, err = s.MarkCancelled(ctx, first.Attempt.UID)
	require.NoError(t, err)

	second := claimNew(t, s, request("key-2"))
	_, err = s.MarkReaccepting(ctx, second.Attempt.UID, second.LeaseToken, "attendee-1")
	require.NoError(t, err)
	_, err = s.MarkAwaiting(ctx, second.Attempt.UID, "attendee-1")
	require.NoError(t, err)

	got, err := s.ByAttendee(ctx, "attendee-1")
	require.NoError(t, err)
	assert.Equal(t, second.Attempt.UID, got.UID, "the attendee index points at the newest attempt")
}
