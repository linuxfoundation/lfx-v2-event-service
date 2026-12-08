// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package attempts

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var retentionStart = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

const day = 24 * time.Hour

// ends answers event ends from a map and counts its reads per event. An event
// in at has closed; one in open is open; any other is unknown; one in failing
// cannot be read.
type ends struct {
	at      map[string]time.Time
	open    map[string]bool
	failing map[string]error
	reads   map[string]int
	during  func()
}

func (e *ends) read(_ context.Context, eventUID string) (time.Time, EventPhase, error) {
	if e.reads == nil {
		e.reads = map[string]int{}
	}
	e.reads[eventUID]++
	if e.during != nil {
		e.during()
	}
	if err := e.failing[eventUID]; err != nil {
		return time.Time{}, EventUnknown, err
	}
	if e.open[eventUID] {
		return time.Time{}, EventOpen, nil
	}
	if at, ok := e.at[eventUID]; ok {
		return at, EventClosed, nil
	}
	return time.Time{}, EventUnknown, nil
}

// confirmed claims an attempt for the event and confirms it.
func confirmed(t *testing.T, s *Store, key, eventUID string) *Attempt {
	t.Helper()
	req := request(key)
	req.EventUID = eventUID
	c := claimNew(t, s, req)
	ctx := context.Background()
	_, err := s.RecordContact(ctx, c.Attempt.UID, c.LeaseToken, "contact-1")
	require.NoError(t, err)
	_, err = s.MarkCreating(ctx, c.Attempt.UID, c.LeaseToken)
	require.NoError(t, err)
	_, err = s.MarkAwaiting(ctx, c.Attempt.UID, "attendee-1")
	require.NoError(t, err)
	a, err := s.Confirm(ctx, c.Attempt.UID, "ABC123")
	require.NoError(t, err)
	return a
}

func purge(t *testing.T, s *Store, e *ends) int {
	t.Helper()
	n, err := s.PurgeExpired(context.Background(), e.read, DefaultRetention)
	require.NoError(t, err)
	return n
}

func TestRecordIsPurgedOnlyOnceRetentionAfterItsEventEnds(t *testing.T) {
	ctx := context.Background()
	kv := newBucket(t)()
	c := &clock{now: retentionStart}
	s := newStore(t, kv, c)
	a := confirmed(t, s, "key-1", "lfx-event")
	_, err := kv.Put(ctx, reconcilePrefix+a.UID, []byte("mark"))
	require.NoError(t, err)
	e := &ends{at: map[string]time.Time{"lfx-event": retentionStart.Add(10 * day)}}

	c.Advance(100 * day)
	assert.Zero(t, purge(t, s, e), "a confirmed registration is kept until 90 days after its event")
	_, err = s.Get(ctx, a.UID)
	require.NoError(t, err)

	c.Advance(time.Minute)
	assert.Equal(t, 1, purge(t, s, e))

	_, err = s.Get(ctx, a.UID)
	assert.ErrorIs(t, err, ErrNotFound)
	unsettled, err := s.Unsettled(ctx)
	require.NoError(t, err)
	assert.Empty(t, unsettled)
	assert.Equal(t, uint64(0), kv.messages(t), "record, history, pointer and mark are all gone")

	claimNew(t, s, request("key-1"))
}

func TestUnreservedRecordIsPurgedAMonthAfterItsLastChange(t *testing.T) {
	ctx := context.Background()
	kv := newBucket(t)()
	c := &clock{now: retentionStart}
	s := newStore(t, kv, c)
	first := claimNew(t, s, request("key-1"))
	c.Advance(5 * day)
	_, err := s.Reject(ctx, first.Attempt.UID, "form_changed")
	require.NoError(t, err)
	// The event ends far in the future; a refused attempt holds nothing.
	e := &ends{at: map[string]time.Time{"lfx-event": retentionStart.Add(1000 * day)}}

	c.Advance(30 * day)
	assert.Zero(t, purge(t, s, e), "counted from the last change, not the claim")

	c.Advance(time.Minute)
	assert.Equal(t, 1, purge(t, s, e))
	assert.Equal(t, uint64(0), kv.messages(t))
}

func TestReservedRecordOfAnUnknownEventIsKeptLongest(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	s := newStore(t, newBucket(t)(), c)
	a := confirmed(t, s, "key-1", "gone-event")
	e := &ends{}

	c.Advance(400 * day)
	assert.Zero(t, purge(t, s, e), "a held reservation is not released after 30 days")
	_, err := s.Get(ctx, a.UID)
	require.NoError(t, err)

	c.Advance(time.Minute)
	assert.Equal(t, 1, purge(t, s, e))
}

func TestRetentionAfterTheEventEndDoesNotWaitOnALease(t *testing.T) {
	c := &clock{now: retentionStart}
	s := newStore(t, newBucket(t)(), c)
	claimNew(t, s, request("key-1"))
	e := &ends{at: map[string]time.Time{"lfx-event": retentionStart.Add(-1000 * day)}}

	// The event ended long ago, so the record is past retention whatever it
	// holds: retention after the event end does not wait on a lease.
	assert.Equal(t, 1, purge(t, s, e))

	e = &ends{at: map[string]time.Time{"lfx-event": retentionStart.Add(day)}}
	claimNew(t, s, request("key-2"))
	c.Advance(31 * day)
	assert.Equal(t, 1, purge(t, s, e), "an expired lease holds nothing")
}

func TestUnreadableEventEndKeepsOnlyItsRecords(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	s := newStore(t, newBucket(t)(), c)
	kept := confirmed(t, s, "key-1", "busy-event")
	other := request("key-2")
	other.Principal = "asmith"
	other.EventUID = "busy-event"
	claimNew(t, s, other)
	confirmed(t, s, "key-3", "old-event")
	quota := errors.New("quota exhausted")
	e := &ends{
		at:      map[string]time.Time{"old-event": retentionStart.Add(-100 * day)},
		failing: map[string]error{"busy-event": quota},
	}

	n, err := s.PurgeExpired(ctx, e.read, DefaultRetention)

	assert.ErrorIs(t, err, quota)
	assert.Equal(t, 1, n, "the other event's record is still purged")
	_, err = s.Get(ctx, kept.UID)
	require.NoError(t, err)
	assert.Equal(t, map[string]int{"busy-event": 1, "old-event": 1}, e.reads, "each event's end is read once")
}

func TestRecordChangedDuringThePurgeIsKept(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	s := newStore(t, newBucket(t)(), c)
	a := confirmed(t, s, "key-1", "lfx-event")
	c.Advance(200 * day)
	e := &ends{at: map[string]time.Time{"lfx-event": retentionStart}}
	e.during = func() {
		e.during = nil
		_, err := s.MarkCancelled(ctx, a.UID)
		require.NoError(t, err)
	}

	n, err := s.PurgeExpired(ctx, e.read, DefaultRetention)

	require.NoError(t, err, "a lost race, as with another replica's purge, is not a failure")
	assert.Zero(t, n)
	got, err := s.Get(ctx, a.UID)
	require.NoError(t, err)
	assert.Equal(t, StateCancelled, got.State, "the newer record is kept for a later pass")

	assert.Equal(t, 1, purge(t, s, e))
}

func TestUnreadableRecordDoesNotStopThePurge(t *testing.T) {
	ctx := context.Background()
	kv := newBucket(t)()
	c := &clock{now: retentionStart}
	s := newStore(t, kv, c)
	confirmed(t, s, "key-1", "lfx-event")
	_, err := kv.Put(ctx, recordPrefix+"bad", []byte("not json"))
	require.NoError(t, err)

	n, err := s.PurgeExpired(ctx, (&ends{at: map[string]time.Time{"lfx-event": retentionStart.Add(-100 * day)}}).read,
		DefaultRetention)

	require.Error(t, err)
	assert.Equal(t, 1, n)
}

func TestUnreservedRetentionCountsFromTheRecordsLatestAttempt(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	s := newStore(t, newBucket(t)(), c)
	first := claimNew(t, s, request("key-1"))
	_, err := s.Reject(ctx, first.Attempt.UID, "form_changed")
	require.NoError(t, err)
	c.Advance(20 * day)
	second := claimNew(t, s, request("key-2"))
	_, err = s.Reject(ctx, second.Attempt.UID, "form_changed")
	require.NoError(t, err)
	e := &ends{}

	c.Advance(25 * day)
	assert.Zero(t, purge(t, s, e), "the newer attempt changed 25 days ago")

	c.Advance(6 * day)
	assert.Equal(t, 1, purge(t, s, e))
}

// failingPurge fails purges of record keys, as an outage or a shutdown would.
type failingPurge struct{ *bucket }

func (f failingPurge) Purge(ctx context.Context, key string, opts ...jetstream.KVDeleteOpt) error {
	if len(key) > len(recordPrefix) && key[:len(recordPrefix)] == recordPrefix {
		return errors.New("nats unavailable")
	}
	return f.bucket.Purge(ctx, key, opts...)
}

func TestFailedPurgeKeepsTheRecordReachable(t *testing.T) {
	ctx := context.Background()
	b := newBucket(t)()
	s, err := New(failingPurge{b}, b.stream, testKey)
	require.NoError(t, err)
	c := &clock{now: retentionStart}
	s.now = c.Now
	a := confirmed(t, s, "key-1", "lfx-event")
	e := &ends{at: map[string]time.Time{"lfx-event": retentionStart.Add(-100 * day)}}

	n, err := s.PurgeExpired(ctx, e.read, DefaultRetention)

	require.Error(t, err)
	assert.Zero(t, n)
	got, err := s.Get(ctx, a.UID)
	require.NoError(t, err, "the pointer removed before the purge is written back")
	assert.Equal(t, StateConfirmed, got.State)
}

func TestReconciliationAndPublishingDoNotPostponeRetention(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	s := newStore(t, newBucket(t)(), c)
	a := confirmed(t, s, "key-1", "gone-event")
	e := &ends{}

	// A confirmed attempt is checked daily, and each check is saved.
	for range 400 {
		c.Advance(day)
		p, ok, err := s.ClaimReconciliation(ctx, a.UID)
		require.NoError(t, err)
		require.True(t, ok)
		_, err = p.RecordMiss(ctx)
		require.NoError(t, err)
		p.End(ctx)
		_, err = s.RecordPublished(ctx, a.UID, StateConfirmed)
		require.NoError(t, err)
	}
	got, err := s.Get(ctx, a.UID)
	require.NoError(t, err)
	require.Equal(t, c.Now(), got.UpdatedAt, "the checks were saved")
	assert.Zero(t, purge(t, s, e))

	c.Advance(time.Minute)
	assert.Equal(t, 1, purge(t, s, e), "400 days after the last change, however often it was checked")
}

func TestRecordSavedBeforeChangedAtIsStillPurged(t *testing.T) {
	ctx := context.Background()
	kv := newBucket(t)()
	c := &clock{now: retentionStart}
	s := newStore(t, kv, c)
	a := confirmed(t, s, "key-1", "gone-event")
	keys, err := s.listKeys(ctx, recordPrefix)
	require.NoError(t, err)
	key := recordPrefix + keys[0]
	rec, rev, err := s.load(ctx, key)
	require.NoError(t, err)
	rec.Attempts[0].ChangedAt = time.Time{}
	require.NoError(t, s.save(ctx, key, rec, rev))

	for range 400 {
		c.Advance(day)
		p, ok, err := s.ClaimReconciliation(ctx, a.UID)
		require.NoError(t, err)
		require.True(t, ok)
		p.End(ctx)
	}
	c.Advance(time.Minute)

	assert.Equal(t, 1, purge(t, s, &ends{}), "checks do not postpone an older record either")
}

func TestChangedCountsFromUpdatedAtInOlderRecords(t *testing.T) {
	updated := retentionStart.Add(day)
	assert.Equal(t, updated, (&stored{UpdatedAt: updated}).changed())
	assert.Equal(t, retentionStart, (&stored{UpdatedAt: updated, ChangedAt: retentionStart}).changed())
}

// hookedPurge runs before, once, ahead of the first purge of a record key.
type hookedPurge struct {
	*bucket
	before func()
}

func (h *hookedPurge) Purge(ctx context.Context, key string, opts ...jetstream.KVDeleteOpt) error {
	if f := h.before; f != nil && strings.HasPrefix(key, recordPrefix) {
		h.before = nil
		f()
	}
	return h.bucket.Purge(ctx, key, opts...)
}

func TestConcurrentPurgesLeaveNoPointers(t *testing.T) {
	ctx := context.Background()
	b := newBucket(t)()
	// The real clock: pointers written back during the purge are within
	// their grace, so the purge itself must remove them.
	a := newStore(t, b, nil)
	hook := &hookedPurge{bucket: b}
	other, err := New(hook, b.stream, testKey)
	require.NoError(t, err)
	confirmed(t, a, "key-1", "lfx-event")
	e := &ends{at: map[string]time.Time{"lfx-event": time.Now().Add(-200 * day)}}

	keys, err := a.listKeys(ctx, recordPrefix)
	require.NoError(t, err)
	require.Len(t, keys, 1)
	key := recordPrefix + keys[0]
	stale, staleRev, err := a.load(ctx, key)
	require.NoError(t, err)
	// Reconciliation saves the record after replica A read it.
	_, err = a.RecordPublished(ctx, stale.Attempts[0].UID, StateConfirmed)
	require.NoError(t, err)
	// Replica B removes the pointers; before it purges the record, A's purge
	// of the older revision fails and writes them back.
	hook.before = func() {
		err := a.purgeRecord(ctx, key, staleRev, stale)
		require.True(t, conflict(err), "A lost the race: %v", err)
		_, err = a.Get(ctx, stale.Attempts[0].UID)
		require.NoError(t, err, "A wrote the pointer back")
	}

	n, err := other.PurgeExpired(ctx, e.read, DefaultRetention)

	require.NoError(t, err)
	assert.Equal(t, 1, n)
	require.Nil(t, hook.before, "the interleaving ran")
	assert.Equal(t, uint64(0), b.messages(t), "no pointer is left behind")
}

// conflictingPurge loses every record purge to a newer revision, and then
// cannot write pointers back.
type conflictingPurge struct {
	*bucket
	lost *bool
}

var errRestore = errors.New("nats unavailable")

func (f conflictingPurge) Purge(ctx context.Context, key string, opts ...jetstream.KVDeleteOpt) error {
	if strings.HasPrefix(key, recordPrefix) {
		*f.lost = true
		return jetstream.ErrKeyRevisionMismatch
	}
	return f.bucket.Purge(ctx, key, opts...)
}

func (f conflictingPurge) Create(ctx context.Context, key string, value []byte, opts ...jetstream.KVCreateOpt) (uint64, error) {
	if *f.lost && strings.HasPrefix(key, pointerPrefix) {
		return 0, errRestore
	}
	return f.bucket.Create(ctx, key, value, opts...)
}

func TestLostPurgeWhosePointersCannotBeRestoredIsReported(t *testing.T) {
	ctx := context.Background()
	b := newBucket(t)()
	c := &clock{now: retentionStart}
	confirmed(t, newStore(t, b, c), "key-1", "lfx-event")
	s, err := New(conflictingPurge{bucket: b, lost: new(bool)}, b.stream, testKey)
	require.NoError(t, err)
	s.now = c.Now
	e := &ends{at: map[string]time.Time{"lfx-event": retentionStart.Add(-100 * day)}}

	n, err := s.PurgeExpired(ctx, e.read, DefaultRetention)

	assert.ErrorIs(t, err, errRestore, "a record left without pointers is not a race to skip")
	assert.False(t, conflict(err))
	assert.Zero(t, n)
}

func TestRetentionCountsFromCreationAndFromClosingAnExpiredClaim(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	s := newStore(t, newBucket(t)(), c)
	e := &ends{}

	// Created, then only published: counted from creation.
	created := claimNew(t, s, request("key-1"))
	c.Advance(20 * day)
	_, err := s.RecordPublished(ctx, created.Attempt.UID, StateStarted)
	require.NoError(t, err)
	c.Advance(10*day + time.Minute)
	assert.Equal(t, 1, purge(t, s, e), "publishing is not a change")

	// Expired, then closed by a replay: counted from the close.
	claimNew(t, s, request("key-2"))
	c.Advance(10 * day)
	replay, err := s.Claim(ctx, request("key-2"))
	require.NoError(t, err)
	require.Equal(t, StateRejected, replay.Attempt.State)
	c.Advance(21 * day)
	assert.Zero(t, purge(t, s, e), "closed 21 days ago")
	c.Advance(9*day + time.Minute)
	assert.Equal(t, 1, purge(t, s, e))
}

func TestPointersLostToAnInterruptedPurgeAreWrittenBack(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	s := newStore(t, newBucket(t)(), c)
	a := confirmed(t, s, "key-1", "lfx-event")
	// A purge removed the pointer and stopped; the record no longer expires.
	require.NoError(t, s.forgetPointer(ctx, pointerPrefix+a.UID))
	e := &ends{at: map[string]time.Time{"lfx-event": retentionStart.Add(day)}}

	assert.Zero(t, purge(t, s, e))

	got, err := s.Get(ctx, a.UID)
	require.NoError(t, err, "the attempt is reachable again")
	assert.Equal(t, StateConfirmed, got.State)
}

func TestOrphanPointersAreRemovedAfterTheirGrace(t *testing.T) {
	ctx := context.Background()
	kv := newBucket(t)()
	c := &clock{now: time.Now()}
	s := newStore(t, kv, c)
	a := confirmed(t, s, "key-1", "lfx-event")
	keys, err := s.listKeys(ctx, recordPrefix)
	require.NoError(t, err)
	// Left by a claim that stopped before saving its attempt, and by a purge
	// that stopped after removing its record.
	unsaved, purged := uuid.NewString(), uuid.NewString()
	_, err = kv.Create(ctx, pointerPrefix+unsaved, []byte(recordPrefix+keys[0]))
	require.NoError(t, err)
	_, err = kv.Create(ctx, pointerPrefix+purged, []byte(recordPrefix+"gone"))
	require.NoError(t, err)
	e := &ends{at: map[string]time.Time{"lfx-event": c.Now().Add(day)}}

	assert.Zero(t, purge(t, s, e))
	pointers, err := s.listKeys(ctx, pointerPrefix)
	require.NoError(t, err)
	assert.Len(t, pointers, 3, "a claim may still be saving its attempt")

	c.Advance(pointerGrace + time.Minute)
	assert.Zero(t, purge(t, s, e))

	pointers, err = s.listKeys(ctx, pointerPrefix)
	require.NoError(t, err)
	assert.Equal(t, []string{a.UID}, pointers, "only the live attempt's pointer is left")
	_, err = s.Get(ctx, a.UID)
	require.NoError(t, err)
}

func TestReservationIsNeverReleasedWhileItsEventIsOpen(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	s := newStore(t, newBucket(t)(), c)
	a := confirmed(t, s, "key-1", "lfx-event")
	refused := request("key-2")
	refused.Principal = "asmith"
	r := claimNew(t, s, refused)
	_, err := s.Reject(ctx, r.Attempt.UID, "form_changed")
	require.NoError(t, err)
	e := &ends{open: map[string]bool{"lfx-event": true}}

	c.Advance(10 * 400 * day)
	assert.Equal(t, 1, purge(t, s, e), "a record holding no reservation is still purged")

	got, err := s.Get(ctx, a.UID)
	require.NoError(t, err, "the reservation is kept while the event takes registrations")
	assert.Equal(t, StateConfirmed, got.State)

	e = &ends{at: map[string]time.Time{"lfx-event": c.Now().Add(-91 * day)}}
	assert.Equal(t, 1, purge(t, s, e), "once the event closes, 90 days after its end")
}
