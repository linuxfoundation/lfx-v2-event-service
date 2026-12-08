// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package attempts

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// published claims the attempt's publication and records it done.
func published(t *testing.T, s *Store, uid string) *Publication {
	t.Helper()
	p, ok, err := s.ClaimPublication(context.Background(), uid)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, p.Done(context.Background()))
	return p
}

// claimDue claims every deletion due, as one replica's run does.
func (s *Store) claimDue(ctx context.Context) ([]string, error) {
	claimed, _, err := s.claimDueWith(ctx)
	return claimed, err
}

// claimDueWith is claimDue, which also returns each claim.
func (s *Store) claimDueWith(ctx context.Context) ([]string, map[string]uint64, error) {
	due, err := s.DueUnpublications(ctx)
	var claimed []string
	claims := map[string]uint64{}
	for _, uid := range due {
		claim, ok, claimErr := s.ClaimUnpublication(ctx, uid)
		if claimErr != nil {
			return nil, nil, claimErr
		}
		if ok {
			claimed = append(claimed, uid)
			claims[uid] = claim
		}
	}
	return claimed, claims, err
}

func (s *Store) marked(t *testing.T, prefix string) []string {
	t.Helper()
	keys, err := s.listKeys(context.Background(), prefix)
	require.NoError(t, err)
	return keys
}

func TestAConfirmationIsPublishedOnce(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	s := newStore(t, newBucket(t)(), c)
	a := awaiting(t, s, "key-1", "attendee-1")
	assert.Empty(t, s.marked(t, publishPrefix), "nothing is published before confirmation")
	_, ok, err := s.ClaimPublication(ctx, a.UID)
	require.NoError(t, err)
	assert.False(t, ok)

	a, err = s.Confirm(ctx, a.UID, "ABC123")
	require.NoError(t, err)
	assert.Equal(t, []string{a.UID}, s.marked(t, publishPrefix))
	uids, err := s.ToPublish(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{a.UID}, uids)

	c.Advance(time.Hour)
	p, ok, err := s.ClaimPublication(ctx, a.UID)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, StateConfirmed, p.Attempt.State)
	assert.Empty(t, p.Published, "never published before")
	_, _, err = s.ClaimPublication(ctx, a.UID)
	assert.ErrorIs(t, err, ErrPublishInFlight, "another replica waits")

	require.NoError(t, p.Done(ctx))
	got, err := s.Get(ctx, a.UID)
	require.NoError(t, err)
	assert.Equal(t, StateConfirmed, got.Progress.PublishedState)
	assert.Empty(t, got.Progress.PublishToken)
	assert.Equal(t, a.UpdatedAt, got.UpdatedAt, "publishing is not a change")
	assert.Empty(t, s.marked(t, publishPrefix))

	_, ok, err = s.ClaimPublication(ctx, a.UID)
	require.NoError(t, err)
	assert.False(t, ok, "already published")
	_, err = s.Confirm(ctx, a.UID, "ABC123")
	require.NoError(t, err)
	assert.Empty(t, s.marked(t, publishPrefix), "confirming again marks nothing")
}

func TestTheCancellationOfAPublishedRegistrationIsPublished(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)
	a := awaiting(t, s, "key-1", "attendee-1")
	_, err := s.Confirm(ctx, a.UID, "ABC123")
	require.NoError(t, err)
	published(t, s, a.UID)

	_, err = s.MarkCancelled(ctx, a.UID)
	require.NoError(t, err)
	assert.Equal(t, []string{a.UID}, s.marked(t, publishPrefix))
	p := published(t, s, a.UID)
	assert.Equal(t, StateCancelled, p.Attempt.State)
	assert.Equal(t, StateConfirmed, p.Published)
	assert.Empty(t, s.marked(t, publishPrefix))
}

func TestARegistrationCancelledBeforeItWasPublishedNeverIs(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)
	a := awaiting(t, s, "key-1", "attendee-1")
	cancel(t, s, a.UID)
	require.Equal(t, []string{a.UID}, s.marked(t, publishPrefix), "marked when confirmed")

	_, ok, err := s.ClaimPublication(ctx, a.UID)

	require.NoError(t, err)
	assert.False(t, ok)
	assert.Empty(t, s.marked(t, publishPrefix), "the mark is removed")
}

func TestAChangeDuringAPublicationIsPublishedNext(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)
	a := awaiting(t, s, "key-1", "attendee-1")
	_, err := s.Confirm(ctx, a.UID, "ABC123")
	require.NoError(t, err)
	p, ok, err := s.ClaimPublication(ctx, a.UID)
	require.NoError(t, err)
	require.True(t, ok)

	_, err = s.MarkCancelled(ctx, a.UID)
	require.NoError(t, err)
	require.NoError(t, p.Done(ctx))

	assert.Equal(t, []string{a.UID}, s.marked(t, publishPrefix), "the cancellation is still to publish")
	next := published(t, s, a.UID)
	assert.Equal(t, StateCancelled, next.Attempt.State)
	assert.Equal(t, StateConfirmed, next.Published)
}

func TestAMarkWrittenAfterAClaimReadItIsKept(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)
	a := awaiting(t, s, "key-1", "attendee-1")
	cancel(t, s, a.UID)
	// The claim reads the mark, then a newer one is written before it finds
	// nothing to publish.
	rev := s.markRevision(ctx, publishPrefix+a.UID)
	require.NotZero(t, rev)
	_, err := s.kv.Put(ctx, publishPrefix+a.UID, []byte("newer"))
	require.NoError(t, err)

	require.NoError(t, s.forgetRevision(ctx, publishPrefix+a.UID, rev))

	assert.Equal(t, []string{a.UID}, s.marked(t, publishPrefix))
}

func TestAnExpiredClaimIsPublishedAgain(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	s := newStore(t, newBucket(t)(), c)
	a := awaiting(t, s, "key-1", "attendee-1")
	_, err := s.Confirm(ctx, a.UID, "ABC123")
	require.NoError(t, err)

	stale, ok, err := s.ClaimPublication(ctx, a.UID)
	require.NoError(t, err)
	require.True(t, ok)
	c.Advance(PublishLease - time.Second)
	_, _, err = s.ClaimPublication(ctx, a.UID)
	require.ErrorIs(t, err, ErrPublishInFlight, "a request not applied may still be")
	assert.Equal(t, []string{a.UID}, s.marked(t, publishPrefix), "still marked")
	c.Advance(time.Second)
	fresh, ok, err := s.ClaimPublication(ctx, a.UID)
	require.NoError(t, err)
	require.True(t, ok, "the lease expired")

	assert.ErrorIs(t, stale.Done(ctx), ErrPublishInFlight, "an expired claim records nothing")
	got, err := s.Get(ctx, a.UID)
	require.NoError(t, err)
	assert.Empty(t, got.Progress.PublishedState)
	require.NoError(t, fresh.Done(ctx))
	assert.Empty(t, s.marked(t, publishPrefix))
}

func TestACancellationAfterAnUnrecordedPublicationIsPublished(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	s := newStore(t, newBucket(t)(), c)
	a := awaiting(t, s, "key-1", "attendee-1")
	_, err := s.Confirm(ctx, a.UID, "ABC123")
	require.NoError(t, err)
	// Sent, with no reply: it may have landed, wholly or in part.
	_, ok, err := s.ClaimPublication(ctx, a.UID)
	require.NoError(t, err)
	require.True(t, ok)
	c.Advance(PublishLease)

	_, err = s.MarkCancelled(ctx, a.UID)
	require.NoError(t, err)

	p := published(t, s, a.UID)
	assert.Equal(t, StateCancelled, p.Attempt.State, "what landed is corrected")
	assert.Empty(t, p.Published)
}

func TestDoneMarksAChangeWhoseMarkWasRemovedMeanwhile(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)
	a := awaiting(t, s, "key-1", "attendee-1")
	_, err := s.Confirm(ctx, a.UID, "ABC123")
	require.NoError(t, err)
	p, ok, err := s.ClaimPublication(ctx, a.UID)
	require.NoError(t, err)
	require.True(t, ok)
	_, err = s.MarkCancelled(ctx, a.UID)
	require.NoError(t, err)
	require.NoError(t, s.kv.Purge(ctx, publishPrefix+a.UID))

	require.NoError(t, p.Done(ctx))

	assert.Equal(t, []string{a.UID}, s.marked(t, publishPrefix))
	entry, err := s.kv.Get(ctx, publishPrefix+a.UID)
	require.NoError(t, err)
	assert.Contains(t, string(entry.Value()), recordPrefix, "the mark names the record")
}

func TestAMarkOfAGoneAttemptIsRemoved(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)
	_, err := s.kv.Put(ctx, publishPrefix+"gone", []byte(recordPrefix+"x"))
	require.NoError(t, err)

	_, ok, err := s.ClaimPublication(ctx, "gone")

	require.NoError(t, err)
	assert.False(t, ok)
	assert.Empty(t, s.marked(t, publishPrefix))
}

func TestALostMarkIsWrittenAgainByTheRetentionScan(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)
	a := confirmed(t, s, "key-1", "lfx-event")
	done := confirmed(t, s, "key-2", "other-event")
	kept := confirmed(t, s, "key-3", "third-event")
	published(t, s, done.UID)
	require.NoError(t, s.kv.Purge(ctx, publishPrefix+a.UID))
	rev := s.markRevision(ctx, publishPrefix+kept.UID)

	_, err := s.PurgeExpired(ctx, (&ends{open: map[string]bool{"lfx-event": true, "other-event": true,
		"third-event": true}}).read, DefaultRetention)

	require.NoError(t, err)
	assert.ElementsMatch(t, []string{a.UID, kept.UID}, s.marked(t, publishPrefix), "only the attempts left to publish")
	assert.Equal(t, rev, s.markRevision(ctx, publishPrefix+kept.UID), "a mark is not rewritten")
	key, err := s.kv.Get(ctx, publishPrefix+a.UID)
	require.NoError(t, err)
	assert.Contains(t, string(key.Value()), recordPrefix, "the mark names the record, not the person")
}

func TestAnErasedRegistrationIsDeletedOnceInFlightPublicationsEnd(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	s := newStore(t, newBucket(t)(), c)
	a := awaiting(t, s, "key-1", "attendee-1")
	_, err := s.Confirm(ctx, a.UID, "ABC123")
	require.NoError(t, err)
	// Its first publication is in flight, recorded as nothing yet.
	_, ok, err := s.ClaimPublication(ctx, a.UID)
	require.NoError(t, err)
	require.True(t, ok)
	_, err = s.MarkCancelled(ctx, a.UID)
	require.NoError(t, err)
	never := claimNew(t, s, request("key-2"))
	_, err = s.Reject(ctx, never.Attempt.UID, "rejected")
	require.NoError(t, err)

	require.NoError(t, s.Erase(ctx, principal, "lfx-event"))

	assert.Empty(t, s.marked(t, publishPrefix), "nothing of the erased record is published")
	assert.Equal(t, []string{a.UID}, s.marked(t, unpublishPrefix), "only the attempt sent is deleted")
	due, err := s.claimDue(ctx)
	require.NoError(t, err)
	assert.Empty(t, due, "a publication in flight may still land")

	c.Advance(PublishLease)
	due, err = s.claimDue(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{a.UID}, due)
	due, err = s.claimDue(ctx)
	require.NoError(t, err)
	assert.Empty(t, due, "claimed by one replica")
	c.Advance(PublishLease)
	due, claims, err := s.claimDueWith(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{a.UID}, due, "due again while not done")

	require.NoError(t, s.UnpublishDone(ctx, a.UID, claims[a.UID]))
	c.Advance(UnpublishRecheck - time.Second)
	due, err = s.claimDue(ctx)
	require.NoError(t, err)
	assert.Empty(t, due, "applied")
	c.Advance(time.Second)
	due, claims, err = s.claimDueWith(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{a.UID}, due, "sent once more, after a publication held in the indexer's queue")
	require.NoError(t, s.UnpublishDone(ctx, a.UID, claims[a.UID]))
	c.Advance(UnpublishRecheck)
	due, err = s.claimDue(ctx)
	require.NoError(t, err)
	assert.Empty(t, due)
	assert.Empty(t, s.marked(t, unpublishPrefix))
}

func TestAnUnpublishMarkIsKeptWhileItsAttemptExists(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	s := newStore(t, newBucket(t)(), c)
	a := confirmed(t, s, "key-1", "lfx-event")
	published(t, s, a.UID)
	// An erase that stopped before removing the record, whose pointer is
	// already gone.
	key := s.recordKey(principal, "lfx-event")
	require.NoError(t, s.markUnpublish(ctx, key,
		[]stored{{UID: a.UID, Progress: Progress{PublishedState: StateConfirmed, PublishSent: true}}}))
	require.NoError(t, s.forgetPointer(ctx, pointerPrefix+a.UID))
	require.Equal(t, []string{a.UID}, s.marked(t, unpublishPrefix))
	c.Advance(PublishLease)

	due, err := s.claimDue(ctx)

	require.NoError(t, err)
	assert.Empty(t, due, "not deleted while the attempt exists")
	assert.Equal(t, []string{a.UID}, s.marked(t, unpublishPrefix), "kept for when the removal completes")

	// The erase resumes, past any lease, and removes the record.
	c.Advance(PublishLease)
	require.NoError(t, s.kv.Purge(ctx, key))
	due, err = s.claimDue(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{a.UID}, due)
}

func TestAnExpiredDeletionClaimRecordsNothing(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	s := newStore(t, newBucket(t)(), c)
	a := awaiting(t, s, "key-1", "attendee-1")
	_, err := s.Confirm(ctx, a.UID, "ABC123")
	require.NoError(t, err)
	published(t, s, a.UID)
	_, err = s.MarkCancelled(ctx, a.UID)
	require.NoError(t, err)
	require.NoError(t, s.Erase(ctx, principal, "lfx-event"))
	c.Advance(PublishLease)
	_, stale, err := s.claimDueWith(ctx)
	require.NoError(t, err)
	require.Contains(t, stale, a.UID)
	// The claim expires; another replica sends the deletion and records it.
	c.Advance(PublishLease)
	other := newStore(t, s.kv, c)
	due, claims, err := other.claimDueWith(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{a.UID}, due)
	require.NoError(t, other.UnpublishDone(ctx, a.UID, claims[a.UID]))

	require.NoError(t, s.UnpublishDone(ctx, a.UID, stale[a.UID]))

	assert.Equal(t, []string{a.UID}, s.marked(t, unpublishPrefix), "the recheck is kept")
	c.Advance(UnpublishRecheck)
	due, err = s.claimDue(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{a.UID}, due, "sent once more")
}

func TestAnUnreadableUnpublishMarkIsReported(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)
	_, err := s.kv.Put(ctx, unpublishPrefix+"bad", []byte("{"))
	require.NoError(t, err)
	good, err := json.Marshal(unpublishMark{NotBefore: time.Now().Add(-time.Minute), Record: recordPrefix + "gone"})
	require.NoError(t, err)
	_, err = s.kv.Put(ctx, unpublishPrefix+"good", good)
	require.NoError(t, err)

	due, err := s.claimDue(ctx)

	require.Error(t, err)
	assert.NotContains(t, err.Error(), "{")
	assert.Equal(t, []string{"good"}, due, "the others are still deleted")
}

func TestSavingAnAttemptLeftToPublishDoesNotRewriteItsMark(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)
	a := confirmed(t, s, "key-1", "lfx-event")
	rev := s.markRevision(ctx, publishPrefix+a.UID)
	require.NotZero(t, rev)

	_, err := s.RecordReconciliation(ctx, a.UID)
	require.NoError(t, err)
	_, err = s.Confirm(ctx, a.UID, "ABC123")
	require.NoError(t, err)

	assert.Equal(t, rev, s.markRevision(ctx, publishPrefix+a.UID))
}

func TestADeletionClaimedByAnotherReplicaIsLeftToIt(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	b := newBucket(t)()
	hooks := &eraseHooks{bucket: b}
	s := newStore(t, hooks, c)
	a := awaiting(t, s, "key-1", "attendee-1")
	_, err := s.Confirm(ctx, a.UID, "ABC123")
	require.NoError(t, err)
	published(t, s, a.UID)
	_, err = s.MarkCancelled(ctx, a.UID)
	require.NoError(t, err)
	require.NoError(t, s.Erase(ctx, principal, "lfx-event"))
	c.Advance(PublishLease)
	// Another replica claims the deletion between this one's read and its
	// claim.
	other := newStore(t, b, c)
	hooks.key = unpublishPrefix + a.UID
	hooks.onUpdate = func() {
		due, err := other.claimDue(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{a.UID}, due)
	}

	due, err := s.claimDue(ctx)

	require.NoError(t, err, "losing the claim is not an error")
	assert.Empty(t, due)
	require.Nil(t, hooks.onUpdate, "the interleaving ran")
}

func TestAPublishedRegistrationDroppedFromItsRecordIsDeleted(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)
	a := awaiting(t, s, "key-0", "attendee-1")
	_, err := s.Confirm(ctx, a.UID, "ABC123")
	require.NoError(t, err)
	published(t, s, a.UID)
	_, err = s.MarkCancelled(ctx, a.UID)
	require.NoError(t, err)
	for i := range maxAttempts {
		c := claimNew(t, s, request("key-"+string(rune('A'+i))))
		_, err := s.Reject(ctx, c.Attempt.UID, "form_changed")
		require.NoError(t, err)
	}

	_, err = s.Get(ctx, a.UID)
	require.ErrorIs(t, err, ErrNotFound, "dropped as the oldest released attempt")
	assert.Equal(t, []string{a.UID}, s.marked(t, unpublishPrefix), "only the attempt sent")
}
