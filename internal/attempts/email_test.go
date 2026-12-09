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

// emailStore returns a store that marks confirmation emails.
func emailStore(t *testing.T, c *clock) *Store {
	t.Helper()
	s := newStore(t, newBucket(t)(), c)
	WithConfirmationEmails()(s)
	return s
}

func claimEmail(t *testing.T, s *Store, uid string) *EmailClaim {
	t.Helper()
	c, ok, err := s.ClaimEmail(context.Background(), uid)
	require.NoError(t, err)
	require.True(t, ok)
	return c
}

func TestAConfirmationOwesOneEmail(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	s := emailStore(t, c)
	a := awaiting(t, s, "key-1", "attendee-1")
	assert.Empty(t, s.marked(t, emailPrefix), "nothing is owed before confirmation")

	c.Advance(time.Minute)
	a, err := s.Confirm(ctx, a.UID, "ABC123")
	require.NoError(t, err)
	assert.Equal(t, c.Now(), a.Progress.EmailDueSince)
	uids, err := s.ToEmail(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{a.UID}, uids)

	claim := claimEmail(t, s, a.UID)
	assert.False(t, claim.Unsure, "nothing was sent before")
	assert.Equal(t, 1, claim.Attempt.Progress.EmailTries)
	assert.Equal(t, "ABC123", claim.Attempt.ConfirmationNumber)
	_, ok, err := s.ClaimEmail(ctx, a.UID)
	require.NoError(t, err)
	assert.False(t, ok, "one claim at a time")
	assert.Equal(t, []string{a.UID}, s.marked(t, emailPrefix), "a held email keeps its mark")

	require.NoError(t, claim.Finish(ctx, EmailSent))

	assert.Empty(t, s.marked(t, emailPrefix))
	_, ok, err = s.ClaimEmail(ctx, a.UID)
	require.NoError(t, err)
	assert.False(t, ok, "a finished email is never sent again")
	got, err := s.Get(ctx, a.UID)
	require.NoError(t, err)
	assert.Equal(t, EmailSent, got.Progress.EmailResult)
	assert.Empty(t, got.Progress.EmailToken)
	assert.True(t, got.Progress.EmailExpires.IsZero())
	assert.Equal(t, a.UpdatedAt, got.UpdatedAt, "email bookkeeping does not reschedule reconciliation")

	_, err = s.Confirm(ctx, a.UID, "ABC123")
	require.NoError(t, err)
	assert.Empty(t, s.marked(t, emailPrefix), "a repeated confirmation owes no second email")
}

func TestNoEmailIsMarkedWhileEmailsAreOff(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)

	a := confirmed(t, s, "key-1", "lfx-event")
	_, err := s.PurgeExpired(ctx, (&ends{open: map[string]bool{"lfx-event": true}}).read, DefaultRetention)

	require.NoError(t, err)
	assert.Empty(t, s.marked(t, emailPrefix))
	assert.True(t, a.Progress.EmailDueSince.IsZero(), "a registration confirmed while emails are off owes none")

	WithConfirmationEmails()(s)
	_, err = s.PurgeExpired(ctx, (&ends{open: map[string]bool{"lfx-event": true}}).read, DefaultRetention)
	require.NoError(t, err)
	assert.Empty(t, s.marked(t, emailPrefix), "turning emails on does not email it")
}

func TestARegistrationMadeInCventOwesNoEmail(t *testing.T) {
	ctx := context.Background()
	s := emailStore(t, nil)

	a, _, err := s.recordExternal(ctx, external("A1B2C3D4-0000-4000-8000-000000000009"))
	require.NoError(t, err)
	_, err = s.PurgeExpired(ctx, (&ends{open: map[string]bool{"lfx-event": true}}).read, DefaultRetention)

	require.NoError(t, err)
	assert.True(t, a.Progress.EmailDueSince.IsZero())
	assert.Empty(t, s.marked(t, emailPrefix))
}

func TestARetriedEmailWaitsAndIsKnownNotSent(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	s := emailStore(t, c)
	a := confirmed(t, s, "key-1", "lfx-event")

	claim := claimEmail(t, s, a.UID)
	require.NoError(t, claim.Retry(ctx, c.Now().Add(time.Minute)))

	_, ok, err := s.ClaimEmail(ctx, a.UID)
	require.NoError(t, err)
	assert.False(t, ok, "not before its retry")
	assert.Equal(t, []string{a.UID}, s.marked(t, emailPrefix))

	c.Advance(time.Minute)
	claim = claimEmail(t, s, a.UID)
	assert.False(t, claim.Unsure, "a retried email was known not sent")
	assert.Equal(t, 2, claim.Attempt.Progress.EmailTries)
}

func TestAnExpiredEmailClaimIsTakenAgainAndUnsure(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	s := emailStore(t, c)
	a := confirmed(t, s, "key-1", "lfx-event")
	first := claimEmail(t, s, a.UID)

	c.Advance(EmailLease - time.Second)
	_, ok, err := s.ClaimEmail(ctx, a.UID)
	require.NoError(t, err)
	assert.False(t, ok, "held for its whole lease")

	c.Advance(time.Second)
	second := claimEmail(t, s, a.UID)
	assert.True(t, second.Unsure, "the first send may have gone")

	require.ErrorIs(t, first.Finish(ctx, EmailSent), ErrEmailClaimLost)
	require.ErrorIs(t, first.Retry(ctx, c.Now()), ErrEmailClaimLost)
	assert.Equal(t, []string{a.UID}, s.marked(t, emailPrefix), "a lost claim removes no mark")
	require.NoError(t, second.Finish(ctx, EmailSent))
	assert.Empty(t, s.marked(t, emailPrefix))
}

func TestARegistrationCancelledBeforeItsEmailIsNotEmailed(t *testing.T) {
	ctx := context.Background()
	s := emailStore(t, nil)
	a := confirmed(t, s, "key-1", "lfx-event")
	_, err := s.MarkCancelled(ctx, a.UID)
	require.NoError(t, err)

	_, ok, err := s.ClaimEmail(ctx, a.UID)

	require.NoError(t, err)
	assert.False(t, ok)
	assert.Empty(t, s.marked(t, emailPrefix))
}

func TestAnEmailMarkOfAGoneAttemptIsRemoved(t *testing.T) {
	ctx := context.Background()
	s := emailStore(t, nil)
	_, err := s.kv.Put(ctx, emailPrefix+"gone", []byte(recordPrefix+"x"))
	require.NoError(t, err)

	_, ok, err := s.ClaimEmail(ctx, "gone")

	require.NoError(t, err)
	assert.False(t, ok)
	assert.Empty(t, s.marked(t, emailPrefix))
}

func TestALostEmailMarkIsWrittenAgainByTheRetentionScan(t *testing.T) {
	ctx := context.Background()
	s := emailStore(t, nil)
	a := confirmed(t, s, "key-1", "lfx-event")
	done := confirmed(t, s, "key-2", "other-event")
	require.NoError(t, claimEmail(t, s, done.UID).Finish(ctx, EmailSent))
	require.NoError(t, s.kv.Purge(ctx, emailPrefix+a.UID))
	kept := confirmed(t, s, "key-3", "third-event")
	rev := s.markRevision(ctx, emailPrefix+kept.UID)

	_, err := s.PurgeExpired(ctx, (&ends{open: map[string]bool{"lfx-event": true, "other-event": true,
		"third-event": true}}).read, DefaultRetention)

	require.NoError(t, err, "a mark already there is no error")
	assert.ElementsMatch(t, []string{a.UID, kept.UID}, s.marked(t, emailPrefix), "only the emails still owed")
	assert.Equal(t, rev, s.markRevision(ctx, emailPrefix+kept.UID), "a mark is not rewritten")
	key, err := s.kv.Get(ctx, emailPrefix+a.UID)
	require.NoError(t, err)
	assert.Contains(t, string(key.Value()), recordPrefix, "the mark names the record, not the person")
}

func TestSavingAnAttemptWhoseEmailIsOwedDoesNotRewriteItsMark(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	s := emailStore(t, c)
	a := confirmed(t, s, "key-1", "lfx-event")
	rev := s.markRevision(ctx, emailPrefix+a.UID)

	_, err := s.RecordReconciliation(ctx, a.UID)
	require.NoError(t, err)
	claim := claimEmail(t, s, a.UID)
	require.NoError(t, claim.Retry(ctx, c.Now()))

	assert.Equal(t, rev, s.markRevision(ctx, emailPrefix+a.UID))
}

func TestAnErasedRegistrationLeavesNoEmailMarkWhileEmailsAreOff(t *testing.T) {
	ctx := context.Background()
	s := emailStore(t, nil)
	a := confirmed(t, s, "key-1", "lfx-event")
	// Cancelled before its email was claimed: the mark stays until a claim
	// or the erasure removes it.
	_, err := s.MarkCancelled(ctx, a.UID)
	require.NoError(t, err)
	require.Len(t, s.marked(t, emailPrefix), 1)
	s.emails = false

	require.NoError(t, s.Erase(ctx, principal, "lfx-event"))

	assert.Empty(t, s.marked(t, emailPrefix))
}

func TestAPurgedRegistrationLeavesNoEmailMarkWhileEmailsAreOff(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	s := emailStore(t, c)
	confirmed(t, s, "key-1", "lfx-event")
	require.Len(t, s.marked(t, emailPrefix), 1)
	s.emails = false

	n, err := s.PurgeExpired(ctx, (&ends{at: map[string]time.Time{"lfx-event": retentionStart.Add(-100 * day)}}).read,
		DefaultRetention)

	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Empty(t, s.marked(t, emailPrefix))
}
