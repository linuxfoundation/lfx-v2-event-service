// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package attempts

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const cventAttendee = "8F4C1E7A-2B3D-4E5F-8A9B-0C1D2E3F4A5B"

// awaiting claims an attempt and records its attendee.
func awaiting(t *testing.T, s *Store, key, attendeeID string) *Attempt {
	t.Helper()
	a := creating(t, s, key)
	a, err := s.MarkAwaiting(context.Background(), a.UID, attendeeID)
	require.NoError(t, err)
	return a
}

// cancel confirms the attempt, then records it cancelled in Cvent.
func cancel(t *testing.T, s *Store, uid string) {
	t.Helper()
	_, err := s.Confirm(context.Background(), uid, "ABC123")
	require.NoError(t, err)
	_, err = s.MarkCancelled(context.Background(), uid)
	require.NoError(t, err)
}

func (s *Store) indexed(t *testing.T) []string {
	t.Helper()
	keys, err := s.listKeys(context.Background(), attendeePrefix)
	require.NoError(t, err)
	return keys
}

func TestAnAttemptIsFoundByItsAttendeeInEitherCase(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)
	a := awaiting(t, s, "key-1", cventAttendee)

	for _, id := range []string{cventAttendee, strings.ToLower(cventAttendee)} {
		got, err := s.ByAttendee(ctx, id)
		require.NoError(t, err, id)
		assert.Equal(t, a.UID, got.UID)
		assert.Equal(t, principal, got.Principal)
	}
	for _, id := range []string{"", "1A2B3C4D-5E6F-4A8B-9C0D-1E2F3A4B5C6D"} {
		_, err := s.ByAttendee(ctx, id)
		assert.ErrorIs(t, err, ErrNotFound, "%q", id)
	}
	for _, key := range s.indexed(t) {
		assert.NotContains(t, strings.ToLower(key), strings.ToLower(cventAttendee), "the bucket lists no attendee ID")
	}
}

func TestTheNewestAttemptOfAnAttendeeIsFound(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)
	first := awaiting(t, s, "key-1", cventAttendee)
	cancel(t, s, first.UID)
	// Cvent reused the attendee when the person registered again.
	second := awaiting(t, s, "key-2", strings.ToLower(cventAttendee))

	got, err := s.ByAttendee(ctx, cventAttendee)
	require.NoError(t, err)
	assert.Equal(t, second.UID, got.UID)
	assert.Len(t, s.indexed(t), 1)
}

func TestAStaleIndexEntryFindsNothing(t *testing.T) {
	ctx := context.Background()
	kv := newBucket(t)()
	s := newStore(t, kv, nil)
	a := awaiting(t, s, "key-1", cventAttendee)
	keys, err := s.listKeys(ctx, recordPrefix)
	require.NoError(t, err)
	other := "1A2B3C4D-5E6F-4A8B-9C0D-1E2F3A4B5C6D"
	_, err = kv.Put(ctx, s.attendeeKey(other), []byte(recordPrefix+keys[0]))
	require.NoError(t, err)
	_, err = kv.Put(ctx, s.attendeeKey("2A2B3C4D-5E6F-4A8B-9C0D-1E2F3A4B5C6D"), []byte(recordPrefix+"gone"))
	require.NoError(t, err)

	_, err = s.ByAttendee(ctx, other)
	assert.ErrorIs(t, err, ErrNotFound, "the record does not hold the attendee")
	_, err = s.ByAttendee(ctx, "2A2B3C4D-5E6F-4A8B-9C0D-1E2F3A4B5C6D")
	assert.ErrorIs(t, err, ErrNotFound, "the record is gone")
	got, err := s.ByAttendee(ctx, cventAttendee)
	require.NoError(t, err)
	assert.Equal(t, a.UID, got.UID)
}

func TestAnIndexEntryWrittenAfterAnErasureIsRemovedAgain(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)
	a := awaiting(t, s, "key-1", cventAttendee)
	key, err := s.pointer(ctx, a.UID)
	require.NoError(t, err)
	cancel(t, s, a.UID)
	require.NoError(t, s.Erase(ctx, principal, "lfx-event"))

	// An update saved before the erasure indexes its attendee after it.
	s.indexAttendee(ctx, key, cventAttendee)

	assert.Empty(t, s.indexed(t))
}

func TestErasureRemovesTheAttendeeIndex(t *testing.T) {
	ctx := context.Background()
	kv := newBucket(t)()
	s := newStore(t, kv, nil)
	a := awaiting(t, s, "key-1", cventAttendee)
	other := request("key-9")
	other.Principal = "someone-else"
	oc := claimNew(t, s, other)
	_, err := s.RecordContact(ctx, oc.Attempt.UID, oc.LeaseToken, "contact-2")
	require.NoError(t, err)
	_, err = s.MarkCreating(ctx, oc.Attempt.UID, oc.LeaseToken)
	require.NoError(t, err)
	_, err = s.MarkAwaiting(ctx, oc.Attempt.UID, "1A2B3C4D-5E6F-4A8B-9C0D-1E2F3A4B5C6D")
	require.NoError(t, err)
	cancel(t, s, a.UID)
	// An erasure that stopped after removing the record, before the index.
	keys, err := s.listKeys(ctx, recordPrefix)
	require.NoError(t, err)
	require.Len(t, keys, 2)

	// A stale entry of another record, which only the orphan sweep removes.
	otherKey, err := s.pointer(ctx, oc.Attempt.UID)
	require.NoError(t, err)
	_, err = kv.Put(ctx, s.attendeeKey("stale"), []byte(otherKey))
	require.NoError(t, err)

	require.NoError(t, s.Erase(ctx, principal, "lfx-event"))

	_, err = s.ByAttendee(ctx, cventAttendee)
	assert.ErrorIs(t, err, ErrNotFound)
	assert.Len(t, s.indexed(t), 2, "an erasure touches only the person's entries")
	got, err := s.ByAttendee(ctx, "1A2B3C4D-5E6F-4A8B-9C0D-1E2F3A4B5C6D")
	require.NoError(t, err)
	assert.Equal(t, oc.Attempt.UID, got.UID)
}

func TestARetriedErasureRemovesTheAttendeeIndexLeftBehind(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)
	a := awaiting(t, s, "key-1", cventAttendee)
	key, err := s.pointer(ctx, a.UID)
	require.NoError(t, err)
	cancel(t, s, a.UID)
	require.NoError(t, s.Erase(ctx, principal, "lfx-event"))
	// The first erasure stopped before the index; its record is gone.
	_, err = s.kv.Put(ctx, s.attendeeKey(cventAttendee), []byte(key))
	require.NoError(t, err)

	require.NoError(t, s.Erase(ctx, principal, "lfx-event"))

	assert.Empty(t, s.indexed(t))
}

func TestThePurgeRemovesTheIndexAndWritesMissingEntries(t *testing.T) {
	ctx := context.Background()
	kv := newBucket(t)()
	c := &clock{now: retentionStart}
	s := newStore(t, kv, c)
	old := confirmed(t, s, "key-1", "ended-event")
	kept := confirmed(t, s, "key-2", "lfx-event")
	// Recorded before the index existed.
	require.NoError(t, s.forgetPointer(ctx, s.attendeeKey("attendee-1")))
	require.Empty(t, s.indexed(t))
	e := &ends{at: map[string]time.Time{"ended-event": retentionStart, "lfx-event": retentionStart.Add(365 * day)}}

	c.Advance(100 * day)
	// A kept record without an attendee.
	unrecorded := request("key-3")
	unrecorded.Principal = "someone-else"
	claimNew(t, s, unrecorded)
	assert.Equal(t, 1, purge(t, s, e))

	_, err := s.Get(ctx, old.UID)
	require.ErrorIs(t, err, ErrNotFound)
	got, err := s.ByAttendee(ctx, "attendee-1")
	require.NoError(t, err, "the kept record's attendee is indexed")
	assert.Equal(t, kept.UID, got.UID)
	assert.Len(t, s.indexed(t), 1)
}

func TestThePurgeKeepsAnIndexEntryOfAnotherRecord(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	s := newStore(t, newBucket(t)(), c)
	confirmed(t, s, "key-1", "ended-event")
	// The attendee moved to a newer record, which the entry points at.
	kept := confirmed(t, s, "key-2", "lfx-event")
	e := &ends{at: map[string]time.Time{"ended-event": retentionStart, "lfx-event": retentionStart.Add(365 * day)}}

	c.Advance(100 * day)
	assert.Equal(t, 1, purge(t, s, e))

	got, err := s.ByAttendee(ctx, "attendee-1")
	require.NoError(t, err)
	assert.Equal(t, kept.UID, got.UID)
}

func TestThePurgeDoesNotRepointAnEntry(t *testing.T) {
	ctx := context.Background()
	kv := newBucket(t)()
	c := &clock{now: retentionStart}
	s := newStore(t, kv, c)
	for _, event := range []string{"event-a", "event-b"} {
		confirmed(t, s, "key-"+event, event)
	}
	keys, err := s.listKeys(ctx, recordPrefix)
	require.NoError(t, err)
	// Point the entry at the record the purge reads first, so writing every
	// record's entry would leave it at the other.
	_, err = kv.Put(ctx, s.attendeeKey("attendee-1"), []byte(recordPrefix+keys[0]))
	require.NoError(t, err)
	e := &ends{at: map[string]time.Time{"event-a": retentionStart.Add(365 * day), "event-b": retentionStart.Add(365 * day)}}

	assert.Zero(t, purge(t, s, e))

	entry, err := kv.Get(ctx, s.attendeeKey("attendee-1"))
	require.NoError(t, err)
	assert.Equal(t, recordPrefix+keys[0], string(entry.Value()), "an existing entry is left as it is")
}

func TestAPurgedRecordLeavesAnEntryPointingElsewhere(t *testing.T) {
	ctx := context.Background()
	kv := newBucket(t)()
	s := newStore(t, kv, nil)
	a := confirmed(t, s, "key-1", "lfx-event")
	key, err := s.pointer(ctx, a.UID)
	require.NoError(t, err)
	rec, _, err := s.load(ctx, key)
	require.NoError(t, err)
	_, err = kv.Put(ctx, s.attendeeKey("attendee-1"), []byte(recordPrefix+"newer"))
	require.NoError(t, err)

	require.NoError(t, s.forgetAttendees(ctx, key, rec))

	entry, err := kv.Get(ctx, s.attendeeKey("attendee-1"))
	require.NoError(t, err)
	assert.Equal(t, recordPrefix+"newer", string(entry.Value()))
	require.NoError(t, s.forgetAttendees(ctx, recordPrefix+"newer", rec))
	assert.Empty(t, s.indexed(t))
}

func TestOrphanIndexEntriesAreRemovedAfterTheirGrace(t *testing.T) {
	ctx := context.Background()
	kv := newBucket(t)()
	c := &clock{now: time.Now()}
	s := newStore(t, kv, c)
	a := confirmed(t, s, "key-1", "lfx-event")
	keys, err := s.listKeys(ctx, recordPrefix)
	require.NoError(t, err)
	unrecorded := request("key-3")
	unrecorded.Principal = "someone-else"
	claimNew(t, s, unrecorded)
	_, err = kv.Create(ctx, s.attendeeKey("unheld"), []byte(recordPrefix+keys[0]))
	require.NoError(t, err)
	_, err = kv.Create(ctx, s.attendeeKey("purged"), []byte(recordPrefix+"gone"))
	require.NoError(t, err)
	e := &ends{at: map[string]time.Time{"lfx-event": c.Now().Add(day)}}

	c.Advance(time.Minute)
	assert.Zero(t, purge(t, s, e))
	assert.Len(t, s.indexed(t), 3, "an update may still be indexing its attendee; an attempt without one has none")

	c.Advance(pointerGrace + time.Minute)
	assert.Zero(t, purge(t, s, e))

	assert.Equal(t, []string{strings.TrimPrefix(s.attendeeKey("attendee-1"), attendeePrefix)}, s.indexed(t))
	got, err := s.ByAttendee(ctx, "attendee-1")
	require.NoError(t, err)
	assert.Equal(t, a.UID, got.UID)
}

func TestAPromptedPassIgnoresTheBackoff(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)}
	s := newStore(t, newBucket(t)(), c)
	a := awaiting(t, s, "key-1", cventAttendee)

	_, ok, err := s.ClaimReconciliation(ctx, a.UID)
	require.NoError(t, err)
	require.False(t, ok, "no scheduled pass is due")

	pass, ok, err := s.ClaimReconciliationNow(ctx, a.UID)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Zero(t, pass.Attempt.Progress.ReconcileCount, "it does not count towards the backoff")

	_, _, err = s.ClaimReconciliationNow(ctx, a.UID)
	require.ErrorIs(t, err, ErrPassInFlight, "one pass at a time")
	c.Advance(reconcileBackoff[0])
	_, ok, err = s.ClaimReconciliation(ctx, a.UID)
	require.NoError(t, err)
	assert.False(t, ok, "nor does a scheduled one start while it runs")

	pass.End(ctx)
	_, ok, err = s.ClaimReconciliationNow(ctx, a.UID)
	require.NoError(t, err)
	assert.True(t, ok)
}

func TestAPromptedPassDoesNotPostponeTheSchedule(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)}
	s := newStore(t, newBucket(t)(), c)
	a := awaiting(t, s, "key-1", cventAttendee)

	c.Advance(reconcileBackoff[0] - time.Second)
	pass, ok, err := s.ClaimReconciliationNow(ctx, a.UID)
	require.NoError(t, err)
	require.True(t, ok)
	pass.End(ctx)
	c.Advance(time.Second)

	_, ok, err = s.ClaimReconciliation(ctx, a.UID)
	require.NoError(t, err)
	assert.True(t, ok, "the scheduled pass is due when it was")
}

func TestAPromptedPassWaitsForAWriterThatMayStillRun(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)}
	s := newStore(t, newBucket(t)(), c)
	a := creating(t, s, "key-1")

	_, ok, err := s.ClaimReconciliationNow(ctx, a.UID)
	require.NoError(t, err)
	assert.False(t, ok, "the attendee create may still be running")

	c.Advance(StaleCreating)
	_, ok, err = s.ClaimReconciliationNow(ctx, a.UID)
	require.NoError(t, err)
	assert.True(t, ok)
}

func TestAPromptedPassSkipsWhatReconciliationDoesNotLookAt(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)
	a := awaiting(t, s, "key-1", cventAttendee)
	cancel(t, s, a.UID)
	started := claimNew(t, s, request("key-2"))

	for _, uid := range []string{a.UID, started.Attempt.UID, "61b429dc-5a38-4837-b165-f804fa53feb5"} {
		_, ok, err := s.ClaimReconciliationNow(ctx, uid)
		require.NoError(t, err)
		assert.False(t, ok, uid)
	}
}

func TestABackfillFromAStaleReadDoesNotUndoAnErasure(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)
	a := awaiting(t, s, "key-1", cventAttendee)
	key, err := s.pointer(ctx, a.UID)
	require.NoError(t, err)
	cancel(t, s, a.UID)
	// The retention run read the record, then paused while it was erased.
	stale, _, err := s.load(ctx, key)
	require.NoError(t, err)
	require.NoError(t, s.Erase(ctx, principal, "lfx-event"))

	require.NoError(t, s.ensureAttendees(ctx, key, stale))

	assert.Empty(t, s.indexed(t))
}

// rewriteAfterGet points an index entry at another record right after it is
// read, as a new registration recording the same attendee would.
type rewriteAfterGet struct {
	*bucket
	key   string
	value []byte
	done  bool
}

func (r *rewriteAfterGet) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	entry, err := r.bucket.Get(ctx, key)
	if key == r.key && !r.done {
		r.done = true
		if _, perr := r.Put(ctx, key, r.value); perr != nil {
			return nil, perr
		}
	}
	return entry, err
}

func TestCleanupKeepsALinkWrittenAfterItsCheck(t *testing.T) {
	ctx := context.Background()
	b := newBucket(t)()
	s := newStore(t, b, nil)
	a := confirmed(t, s, "key-1", "lfx-event")
	key, err := s.pointer(ctx, a.UID)
	require.NoError(t, err)
	rec, _, err := s.load(ctx, key)
	require.NoError(t, err)
	// The record is purged.
	require.NoError(t, s.forgetPointer(ctx, key))
	hooked := &rewriteAfterGet{bucket: b, key: s.attendeeKey("attendee-1"), value: []byte(recordPrefix + "newer")}
	hs, err := New(hooked, b.stream, testKey)
	require.NoError(t, err)

	require.NoError(t, hs.forgetAttendees(ctx, key, rec))

	entry, err := b.Get(ctx, s.attendeeKey("attendee-1"))
	require.NoError(t, err, "the newer link is kept")
	assert.Equal(t, recordPrefix+"newer", string(entry.Value()))
}

func TestTheOrphanSweepKeepsALinkWrittenAfterItsCheck(t *testing.T) {
	ctx := context.Background()
	b := newBucket(t)()
	c := &clock{now: time.Now()}
	s := newStore(t, b, c)
	a := confirmed(t, s, "key-1", "lfx-event")
	key, err := s.pointer(ctx, a.UID)
	require.NoError(t, err)
	_, err = b.Put(ctx, s.attendeeKey("moved"), []byte(recordPrefix+"gone"))
	require.NoError(t, err)
	c.Advance(pointerGrace + time.Minute)
	// A registration records the attendee again, in the live record's place.
	hooked := &rewriteAfterGet{bucket: b, key: s.attendeeKey("moved"), value: []byte(key)}
	hs, err := New(hooked, b.stream, testKey)
	require.NoError(t, err)
	hs.now = c.Now

	require.NoError(t, hs.purgeOrphanAttendees(ctx))

	entry, err := b.Get(ctx, s.attendeeKey("moved"))
	require.NoError(t, err, "the newer link is kept")
	assert.Equal(t, key, string(entry.Value()))
}

func TestCleanupKeepsAnEntryARecreatedRecordHolds(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)
	a := confirmed(t, s, "key-1", "lfx-event")
	key, err := s.pointer(ctx, a.UID)
	require.NoError(t, err)
	// The purged copy; a new claim at the same key recorded the attendee.
	purged, _, err := s.load(ctx, key)
	require.NoError(t, err)

	require.NoError(t, s.forgetAttendees(ctx, key, purged))

	got, err := s.ByAttendee(ctx, "attendee-1")
	require.NoError(t, err)
	assert.Equal(t, a.UID, got.UID)
}

// onGet runs fn once, right after key is read.
type onGet struct {
	*bucket
	key string
	fn  func()
}

func (o *onGet) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	entry, err := o.bucket.Get(ctx, key)
	if key == o.key && o.fn != nil {
		fn := o.fn
		o.fn = nil
		fn()
	}
	return entry, err
}

func TestTheSweepRereadsARecordBeforeRemovingAnEntry(t *testing.T) {
	ctx := context.Background()
	b := newBucket(t)()
	c := &clock{now: time.Now()}
	s := newStore(t, b, c)
	a := creating(t, s, "key-1")
	key, err := s.pointer(ctx, a.UID)
	require.NoError(t, err)
	// Two old entries at the record, neither held when the sweep starts.
	first, second := "orphan", "recorded"
	if s.attendeeKey(first) > s.attendeeKey(second) {
		first, second = second, first
	}
	for _, id := range []string{first, second} {
		_, err = b.Put(ctx, s.attendeeKey(id), []byte(key))
		require.NoError(t, err)
	}
	c.Advance(pointerGrace + time.Minute)
	// The record comes to hold the second attendee after the sweep cached
	// the record without it, and without writing its entry again.
	hooked := &onGet{bucket: b, key: s.attendeeKey(second), fn: func() {
		rec, rev, err := s.load(ctx, key)
		require.NoError(t, err)
		rec.Attempts[0].AttendeeID = second
		require.NoError(t, s.save(ctx, key, rec, rev))
	}}
	hs, err := New(hooked, b.stream, testKey)
	require.NoError(t, err)
	hs.now = c.Now

	require.NoError(t, hs.purgeOrphanAttendees(ctx))

	got, err := s.ByAttendee(ctx, second)
	require.NoError(t, err, "the entry the record now holds is kept")
	assert.Equal(t, a.UID, got.UID)
	_, err = s.ByAttendee(ctx, first)
	assert.ErrorIs(t, err, ErrNotFound)
}
