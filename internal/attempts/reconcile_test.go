// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package attempts

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// creating claims an attempt and records creating_in_cvent.
func creating(t *testing.T, s *Store, key string) *Attempt {
	t.Helper()
	c := claimNew(t, s, request(key))
	_, err := s.RecordContact(context.Background(), c.Attempt.UID, c.LeaseToken, "contact-1")
	require.NoError(t, err)
	a, err := s.MarkCreating(context.Background(), c.Attempt.UID, c.LeaseToken)
	require.NoError(t, err)
	return a
}

func TestUnsettledAttemptsAreMarkedUntilSettled(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)
	other := request("key-0")
	other.EventUID = "other-event"
	started := claimNew(t, s, other)
	a := creating(t, s, "key-1")

	unsettled, err := s.Unsettled(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{a.UID}, unsettled, "a started attempt has written nothing to Cvent")

	_, err = s.MarkAwaiting(ctx, a.UID, "attendee-1")
	require.NoError(t, err)
	unsettled, err = s.Unsettled(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{a.UID}, unsettled)

	_, err = s.Confirm(ctx, a.UID, "ABC123")
	require.NoError(t, err)
	unsettled, err = s.Unsettled(ctx)
	require.NoError(t, err)
	assert.Empty(t, unsettled, "a confirmed attempt is settled")

	all, err := s.ReconcilableAttempts(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{a.UID}, all, "confirmed attempts are still compared with Cvent; started ones are not")
	assert.NotEqual(t, started.Attempt.UID, a.UID)
}

func TestReconciliationIsClaimedOncePerDuePass(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)}
	s := newStore(t, newBucket(t)(), c)
	a := creating(t, s, "key-1")
	_, err := s.MarkAwaiting(ctx, a.UID, "attendee-1")
	require.NoError(t, err)

	_, ok, err := s.ClaimReconciliation(ctx, a.UID)
	require.NoError(t, err)
	assert.False(t, ok, "the first pass waits for the read-back delay")

	c.Advance(reconcileBackoff[0])
	pass, ok, err := s.ClaimReconciliation(ctx, a.UID)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, 1, pass.Attempt.Progress.ReconcileCount)
	_, ok, err = s.ClaimReconciliation(ctx, a.UID)
	require.NoError(t, err)
	assert.False(t, ok, "another replica does not repeat a claimed pass")
	pass.End(ctx)

	c.Advance(reconcileBackoff[1] - time.Second)
	_, ok, _ = s.ClaimReconciliation(ctx, a.UID)
	assert.False(t, ok, "passes back off")
	c.Advance(time.Second)
	_, ok, _ = s.ClaimReconciliation(ctx, a.UID)
	assert.True(t, ok)

	got, err := s.MarkOutcomeUnknown(ctx, a.UID, "create_outcome_unknown")
	require.NoError(t, err)
	assert.Equal(t, 0, got.Progress.ReconcileCount, "passes count per state")
}

func TestCreatingIsReconciledOnceStale(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)}
	s := newStore(t, newBucket(t)(), c)
	a := creating(t, s, "key-1")

	c.Advance(StaleCreating - time.Second)
	_, ok, err := s.ClaimReconciliation(ctx, a.UID)
	require.NoError(t, err)
	assert.False(t, ok, "the attendee create may still be running")

	c.Advance(time.Second)
	_, ok, err = s.ClaimReconciliation(ctx, a.UID)
	require.NoError(t, err)
	assert.True(t, ok)
}

func TestConfirmedIsReconciledDaily(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)}
	s := newStore(t, newBucket(t)(), c)
	a := creating(t, s, "key-1")
	_, err := s.MarkAwaiting(ctx, a.UID, "attendee-1")
	require.NoError(t, err)
	_, err = s.Confirm(ctx, a.UID, "ABC123")
	require.NoError(t, err)

	c.Advance(ConfirmedRecheck - time.Second)
	_, ok, _ := s.ClaimReconciliation(ctx, a.UID)
	assert.False(t, ok)
	c.Advance(time.Second)
	_, ok, _ = s.ClaimReconciliation(ctx, a.UID)
	assert.True(t, ok)
	_, ok, _ = s.ClaimReconciliation(ctx, a.UID)
	assert.False(t, ok, "the next comparison is a day later")
}

func TestClaimingAMissingAttemptDropsItsMark(t *testing.T) {
	ctx := context.Background()
	kv := newBucket(t)()
	s := newStore(t, kv, nil)
	_, err := kv.Put(ctx, reconcilePrefix+"gone", []byte(recordPrefix+"x"))
	require.NoError(t, err)

	_, ok, err := s.ClaimReconciliation(ctx, "gone")
	require.NoError(t, err)
	assert.False(t, ok)
	unsettled, err := s.Unsettled(ctx)
	require.NoError(t, err)
	assert.Empty(t, unsettled)
	assert.Equal(t, uint64(0), kv.messages(t), "no marker is left behind")
}

func TestClaimingAPassRestoresALostMark(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)}
	kv := newBucket(t)()
	s := newStore(t, kv, c)
	a := creating(t, s, "key-1")
	_, err := s.MarkAwaiting(ctx, a.UID, "attendee-1")
	require.NoError(t, err)
	require.NoError(t, kv.Purge(ctx, reconcilePrefix+a.UID))

	c.Advance(reconcileBackoff[0])
	_, ok, err := s.ClaimReconciliation(ctx, a.UID)
	require.NoError(t, err)
	require.True(t, ok)

	unsettled, err := s.Unsettled(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{a.UID}, unsettled, "later passes need not wait for the daily scan")
}

func TestStaleMarkOfASettledAttemptIsRemoved(t *testing.T) {
	ctx := context.Background()
	kv := newBucket(t)()
	s := newStore(t, kv, nil)
	a := creating(t, s, "key-1")
	key, err := s.pointer(ctx, a.UID)
	require.NoError(t, err)
	_, err = s.Reject(ctx, a.UID, "cvent_rejected")
	require.NoError(t, err)
	// The removal failed when it was rejected.
	_, err = kv.Put(ctx, reconcilePrefix+a.UID, []byte(key))
	require.NoError(t, err)

	_, ok, err := s.ClaimReconciliation(ctx, a.UID)
	require.NoError(t, err)
	assert.False(t, ok)
	unsettled, err := s.Unsettled(ctx)
	require.NoError(t, err)
	assert.Empty(t, unsettled)
}

func TestEraseRemovesReconciliationMarks(t *testing.T) {
	ctx := context.Background()
	kv := newBucket(t)()
	s := newStore(t, kv, nil)
	a := creating(t, s, "key-1")
	key, err := s.pointer(ctx, a.UID)
	require.NoError(t, err)
	_, err = s.Reject(ctx, a.UID, "cvent_rejected")
	require.NoError(t, err)
	_, err = kv.Put(ctx, reconcilePrefix+a.UID, []byte(key))
	require.NoError(t, err)

	require.NoError(t, s.Erase(ctx, principal, "lfx-event"))

	unsettled, err := s.Unsettled(ctx)
	require.NoError(t, err)
	assert.Empty(t, unsettled, "no key holding the erased record's hash is left")
	assert.Equal(t, uint64(0), kv.messages(t))
}

func TestScanSkipsAnUnreadableRecord(t *testing.T) {
	ctx := context.Background()
	kv := newBucket(t)()
	s := newStore(t, kv, nil)
	a := creating(t, s, "key-1")
	_, err := kv.Put(ctx, recordPrefix+"bad", []byte("not json"))
	require.NoError(t, err)

	uids, err := s.ReconcilableAttempts(ctx)

	require.Error(t, err)
	assert.Equal(t, []string{a.UID}, uids, "one bad record does not hide the others")
}

func TestAPassKeepsTheAttemptAcrossTheStateChangesItMakes(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)}
	s := newStore(t, newBucket(t)(), c)
	a := creating(t, s, "key-1")
	_, err := s.MarkOutcomeUnknown(ctx, a.UID, "create_outcome_unknown")
	require.NoError(t, err)
	c.Advance(reconcileBackoff[0])
	pass, ok, err := s.ClaimReconciliation(ctx, a.UID)
	require.NoError(t, err)
	require.True(t, ok)

	_, err = pass.MarkAwaiting(ctx, "attendee-1")
	require.NoError(t, err)
	c.Advance(reconcileBackoff[0])
	_, ok, err = s.ClaimReconciliation(ctx, a.UID)
	require.NoError(t, err)
	assert.False(t, ok, "the state change does not release the pass in flight")

	pass.End(ctx)
	c.Advance(reconcileBackoff[0])
	_, ok, err = s.ClaimReconciliation(ctx, a.UID)
	require.NoError(t, err)
	assert.True(t, ok, "once ended, the new state's backoff applies")
}

func TestAStalePassCannotRecordAnything(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)}
	s := newStore(t, newBucket(t)(), c)
	a := creating(t, s, "key-1")
	_, err := s.MarkAwaiting(ctx, a.UID, "attendee-1")
	require.NoError(t, err)
	c.Advance(reconcileBackoff[0])
	stale, ok, err := s.ClaimReconciliation(ctx, a.UID)
	require.NoError(t, err)
	require.True(t, ok)

	// The lease expires and a newer pass escalates the attempt.
	c.Advance(PassLease)
	newer, ok, err := s.ClaimReconciliation(ctx, a.UID)
	require.NoError(t, err)
	require.True(t, ok)
	_, err = newer.MarkNeedsAttention(ctx, "balance_not_zero")
	require.NoError(t, err)

	_, err = stale.Confirm(ctx, "ABC123")
	assert.ErrorIs(t, err, ErrPassLost, "an older read cannot undo the newer decision")
	_, err = stale.RecordMiss(ctx)
	assert.ErrorIs(t, err, ErrPassLost)
	got, err := s.Get(ctx, a.UID)
	require.NoError(t, err)
	assert.Equal(t, StateFailedNeedsAttention, got.State)
}

func TestASentCancellationIsReadBackPromptlyForAWhile(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	s := newStore(t, newBucket(t)(), c)
	a := confirmed(t, s, "key-1", "lfx-event")
	claim := func() bool {
		t.Helper()
		p, ok, err := s.ClaimReconciliation(ctx, a.UID)
		require.NoError(t, err)
		if ok {
			p.End(ctx)
		}
		return ok
	}
	c.Advance(time.Hour)

	got, claimed, err := s.ClaimCancel(ctx, a.UID)

	require.NoError(t, err)
	assert.True(t, claimed)
	assert.Equal(t, c.Now(), got.Progress.CancelSentAt)
	assert.True(t, got.Progress.CancelPending(c.Now()))
	unsettled, err := s.Unsettled(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{a.UID}, unsettled, "marked for prompt reconciliation")

	c.Advance(CancelRecheck - time.Second)
	assert.False(t, claim(), "not yet")
	unsettled, _ = s.Unsettled(ctx)
	assert.Equal(t, []string{a.UID}, unsettled, "the mark is kept while it waits")
	c.Advance(time.Second)
	assert.True(t, claim(), "read back a minute after it was sent")
	c.Advance(CancelRecheck - time.Second)
	assert.False(t, claim())
	c.Advance(time.Second)
	assert.True(t, claim(), "and every minute after")

	c.Advance(CancelReadBack)
	assert.False(t, cancelPendingAt(t, s, a.UID, c.Now()))
	c.Advance(CancelRecheck)
	assert.False(t, claim(), "then daily, like any confirmed attempt")
	unsettled, _ = s.Unsettled(ctx)
	assert.Empty(t, unsettled)
}

// cancelPendingAt reports whether the attempt's cancellation is still read
// back at now.
func cancelPendingAt(t *testing.T, s *Store, uid string, now time.Time) bool {
	t.Helper()
	a, err := s.Get(context.Background(), uid)
	require.NoError(t, err)
	return a.Progress.CancelPending(now)
}

func TestACancellationIsClaimedOnlyForAConfirmedAttempt(t *testing.T) {
	s := newStore(t, newBucket(t)(), nil)
	a := awaiting(t, s, "key-1", "attendee-1")

	_, _, err := s.ClaimCancel(context.Background(), a.UID)

	require.ErrorIs(t, err, ErrInvalidTransition)
	unsettled, err := s.Unsettled(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{a.UID}, unsettled, "only its own mark")
}

func TestARecordedCancellationEndsThePromptReadBack(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	s := newStore(t, newBucket(t)(), c)
	a := confirmed(t, s, "key-1", "lfx-event")
	_, _, err := s.ClaimCancel(ctx, a.UID)
	require.NoError(t, err)
	_, err = s.MarkCancelled(ctx, a.UID)
	require.NoError(t, err)

	_, ok, err := s.ClaimReconciliation(ctx, a.UID)

	require.NoError(t, err)
	assert.False(t, ok)
	unsettled, err := s.Unsettled(ctx)
	require.NoError(t, err)
	assert.Empty(t, unsettled)
}

func TestACancellationIsClaimedOnceWhileItIsReadBack(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	s := newStore(t, newBucket(t)(), c)
	a := confirmed(t, s, "key-1", "lfx-event")
	first, claimed, err := s.ClaimCancel(ctx, a.UID)
	require.NoError(t, err)
	require.True(t, claimed)

	again, claimed, err := s.ClaimCancel(ctx, a.UID)

	require.NoError(t, err)
	assert.False(t, claimed, "never sent twice while it is read back")
	assert.Equal(t, first.Progress.CancelSentAt, again.Progress.CancelSentAt)

	c.Advance(CancelReadBack)
	_, claimed, err = s.ClaimCancel(ctx, a.UID)
	require.NoError(t, err)
	assert.True(t, claimed, "claimed again after the fast read-back: the first send did not take")
}

func TestARefusedCancellationIsNoLongerReadBack(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	s := newStore(t, newBucket(t)(), c)
	a := confirmed(t, s, "key-1", "lfx-event")
	_, _, err := s.ClaimCancel(ctx, a.UID)
	require.NoError(t, err)

	require.NoError(t, s.ReleaseCancel(ctx, a.UID))

	got, err := s.Get(ctx, a.UID)
	require.NoError(t, err)
	assert.False(t, got.Progress.CancelPending(c.Now()))
	_, claimed, err := s.ClaimCancel(ctx, a.UID)
	require.NoError(t, err)
	assert.True(t, claimed, "it may be claimed again at once")
}

// A cancellation claimed between a removal deciding that the attempt needs
// no prompt reconciliation and the removal itself keeps its mark.
func TestACancellationClaimedDuringAMarkRemovalKeepsItsMark(t *testing.T) {
	for name, remove := range map[string]func(t *testing.T, s *Store, h *eraseHooks, c *clock) *Attempt{
		"a scan of a confirmed attempt not due": func(t *testing.T, s *Store, h *eraseHooks, c *clock) *Attempt {
			a := confirmed(t, s, "key-1", "lfx-event")
			c.Advance(time.Second)
			claimCancelOnDelete(t, s, h, a.UID)
			_, ok, err := s.ClaimReconciliation(context.Background(), a.UID)
			require.NoError(t, err)
			require.False(t, ok)
			return a
		},
		"the confirmation": func(t *testing.T, s *Store, h *eraseHooks, _ *clock) *Attempt {
			a := awaiting(t, s, "key-1", "attendee-1")
			claimCancelOnDelete(t, s, h, a.UID)
			_, err := s.Confirm(context.Background(), a.UID, "ABC123")
			require.NoError(t, err)
			return a
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := &clock{now: retentionStart}
			h := &eraseHooks{bucket: newBucket(t)()}
			s := newStore(t, h, c)

			a := remove(t, s, h, c)

			require.True(t, cancelPendingAt(t, s, a.UID, c.Now()), "the cancellation was claimed")
			unsettled, err := s.Unsettled(context.Background())
			require.NoError(t, err)
			assert.Equal(t, []string{a.UID}, unsettled, "read back every minute, not only daily")
		})
	}
}

// claimCancelOnDelete claims the attempt's cancellation just before its
// reconcile mark is next deleted.
func claimCancelOnDelete(t *testing.T, s *Store, h *eraseHooks, uid string) {
	t.Helper()
	h.onDelete = func(key string) {
		if key != reconcilePrefix+uid {
			return
		}
		_, claimed, err := s.ClaimCancel(context.Background(), uid)
		require.NoError(t, err)
		require.True(t, claimed)
	}
}

func TestAnEditAndACancellationAreNeverClaimedTogether(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	s := newStore(t, newBucket(t)(), c)
	a := confirmed(t, s, "key-1", "lfx-event")

	claim, err := s.ClaimEdit(ctx, a.UID)
	require.NoError(t, err)
	require.NotEmpty(t, claim.Token)

	_, err = s.ClaimEdit(ctx, a.UID)
	require.ErrorIs(t, err, ErrEditInProgress, "one edit at a time")
	_, _, err = s.ClaimCancel(ctx, a.UID)
	require.ErrorIs(t, err, ErrEditInProgress, "no cancellation while an edit is in flight")

	require.NoError(t, s.SettleEdit(ctx, a.UID, EditClaim{Token: "another-token"}, true))
	_, _, err = s.ClaimCancel(ctx, a.UID)
	require.ErrorIs(t, err, ErrEditInProgress, "only its own claim is settled")

	require.NoError(t, s.SettleEdit(ctx, a.UID, claim, true))
	got, err := s.Get(ctx, a.UID)
	require.NoError(t, err)
	assert.Empty(t, got.Progress.EditToken)
	assert.True(t, got.Progress.EditExpires.IsZero())
	assert.True(t, got.Progress.EditUnresolvedUntil.IsZero(), "a safe edit lifts its guard")

	_, claimed, err := s.ClaimCancel(ctx, a.UID)
	require.NoError(t, err)
	require.True(t, claimed)
	_, err = s.ClaimEdit(ctx, a.UID)
	require.ErrorIs(t, err, ErrCancelSent, "no edit while a cancellation is unresolved")

	c.Advance(CancelReadBack)
	_, err = s.ClaimEdit(ctx, a.UID)
	require.ErrorIs(t, err, ErrCancelSent, "even after the fast read-back")

	require.NoError(t, s.ReleaseCancel(ctx, a.UID))
	_, err = s.ClaimEdit(ctx, a.UID)
	require.NoError(t, err, "a withdrawn cancellation does not block an edit")
}

func TestAnEditThatIsNeverSettledHoldsOffCancellationsUntilItsGuardExpires(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	s := newStore(t, newBucket(t)(), c)
	a := confirmed(t, s, "key-1", "lfx-event")
	_, err := s.ClaimEdit(ctx, a.UID)
	require.NoError(t, err)

	// The holder stops after sending, or cannot settle.
	c.Advance(EditLease)
	_, err = s.ClaimEdit(ctx, a.UID)
	require.NoError(t, err, "the claim itself expires; another edit may proceed")
	c.Advance(EditUnresolvedHold - EditLease - time.Second)
	_, _, err = s.ClaimCancel(ctx, a.UID)
	require.ErrorIs(t, err, ErrEditInProgress, "the update may still reach Cvent")

	c.Advance(EditLease + time.Second)
	_, claimed, err := s.ClaimCancel(ctx, a.UID)
	require.NoError(t, err)
	assert.True(t, claimed)
}

func TestAnUnsafeEditKeepsItsGuardAndASafeOneDoesNotLiftAnEarlierOne(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	s := newStore(t, newBucket(t)(), c)
	a := confirmed(t, s, "key-1", "lfx-event")
	first, err := s.ClaimEdit(ctx, a.UID)
	require.NoError(t, err)
	require.NoError(t, s.SettleEdit(ctx, a.UID, first, false))
	got, err := s.Get(ctx, a.UID)
	require.NoError(t, err)
	assert.Empty(t, got.Progress.EditToken, "the claim itself ends")
	guard := got.Progress.EditUnresolvedUntil
	assert.Equal(t, c.Now().Add(EditUnresolvedHold), guard)

	c.Advance(time.Minute)
	second, err := s.ClaimEdit(ctx, a.UID)
	require.NoError(t, err, "the same edit may be sent again")
	require.NoError(t, s.SettleEdit(ctx, a.UID, second, true))

	got, err = s.Get(ctx, a.UID)
	require.NoError(t, err)
	assert.Equal(t, guard, got.Progress.EditUnresolvedUntil, "the first edit may still reach Cvent")
	_, _, err = s.ClaimCancel(ctx, a.UID)
	require.ErrorIs(t, err, ErrEditInProgress)
}

func TestASafeEditDoesNotLiftTheGuardOfALaterOne(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	s := newStore(t, newBucket(t)(), c)
	a := confirmed(t, s, "key-1", "lfx-event")
	stale, err := s.ClaimEdit(ctx, a.UID)
	require.NoError(t, err)
	c.Advance(EditLease)
	current, err := s.ClaimEdit(ctx, a.UID)
	require.NoError(t, err)

	require.NoError(t, s.SettleEdit(ctx, a.UID, stale, true))

	got, err := s.Get(ctx, a.UID)
	require.NoError(t, err)
	assert.Equal(t, current.Token, got.Progress.EditToken, "the newer claim is kept")
	assert.Equal(t, c.Now().Add(EditUnresolvedHold), got.Progress.EditUnresolvedUntil, "and its guard")
}

func TestAnEditIsClaimedOnlyForAConfirmedAttempt(t *testing.T) {
	s := newStore(t, newBucket(t)(), nil)
	a := awaiting(t, s, "key-1", "attendee-1")

	_, err := s.ClaimEdit(context.Background(), a.UID)

	require.ErrorIs(t, err, ErrInvalidTransition)
}
