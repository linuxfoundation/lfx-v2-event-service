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

func TestContactLockMakesOthersWait(t *testing.T) {
	ctx := context.Background()
	connect := newBucket(t)
	s, other := newStore(t, connect(), nil), newStore(t, connect(), nil)

	lock, err := s.LockContact(ctx, principal)
	require.NoError(t, err)
	acquired := make(chan *ContactLock)
	go func() {
		r, err := other.LockContact(ctx, principal)
		assert.NoError(t, err)
		acquired <- r
	}()
	select {
	case <-acquired:
		t.Fatal("a held lock was taken")
	case <-time.After(3 * contactLockPoll):
	}

	lock.Release(ctx)
	(<-acquired).Release(ctx)

	_, err = s.LockContact(ctx, "someone-else")
	assert.NoError(t, err, "another person's lock is independent")
}

func TestExpiredContactLockIsTakenOver(t *testing.T) {
	ctx := context.Background()
	kv := newBucket(t)()
	c := &clock{now: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)}
	s := newStore(t, kv, c)

	stale, err := s.LockContact(ctx, principal)
	require.NoError(t, err)
	c.Advance(ContactLockTTL + time.Second)
	lock, err := s.LockContact(ctx, principal)
	require.NoError(t, err, "a holder that died does not block forever")

	_, err = stale.MarkCreating(ctx)
	assert.ErrorIs(t, err, ErrLockLost, "a holder whose lock was taken over must not create the contact")
	stale.Release(ctx)
	waitCtx, cancel := context.WithTimeout(ctx, 2*contactLockPoll)
	defer cancel()
	_, err = s.LockContact(waitCtx, principal)
	assert.ErrorIs(t, err, context.DeadlineExceeded, "the stale holder's release keeps the new lock")

	lock.Release(ctx)
	assert.Equal(t, uint64(0), kv.messages(t), "a released lock leaves no marker")
}

func TestContactLockMarkedCreatingIsExtended(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)}
	s := newStore(t, newBucket(t)(), c)
	lock, err := s.LockContact(ctx, principal)
	require.NoError(t, err)

	c.Advance(ContactLockTTL - time.Second)
	expires, err := lock.MarkCreating(ctx)
	require.NoError(t, err)
	assert.Equal(t, c.Now().Add(ContactLockTTL), expires)
	c.Advance(2 * time.Second)

	waitCtx, cancel := context.WithTimeout(ctx, 2*contactLockPoll)
	defer cancel()
	_, err = s.LockContact(waitCtx, principal)
	assert.ErrorIs(t, err, context.DeadlineExceeded, "the extended lock is still held")
}

func TestUncertainContactCreateBlocksUntilResolved(t *testing.T) {
	for name, end := range map[string]func(*ContactLock){
		"released with the outcome unknown": func(l *ContactLock) { l.Release(context.Background()) },
		"holder died":                       func(*ContactLock) {},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			kv := newBucket(t)()
			c := &clock{now: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)}
			s := newStore(t, kv, c)
			first, err := s.LockContact(ctx, principal)
			require.NoError(t, err)
			assert.False(t, first.CreateBlocked())
			_, err = first.MarkCreating(ctx)
			require.NoError(t, err)
			end(first)
			c.Advance(ContactLockTTL)

			next, err := s.LockContact(ctx, principal)
			require.NoError(t, err, "the lock itself is free")
			assert.True(t, next.CreateBlocked(), "the next holder must not create another contact yet")
			next.Release(ctx)

			c.Advance(30 * 24 * time.Hour)
			later, err := s.LockContact(ctx, principal)
			require.NoError(t, err)
			assert.True(t, later.CreateBlocked(), "elapsed time alone does not resolve the create")
			later.Resolve()
			later.Release(ctx)
			assert.Equal(t, uint64(0), kv.messages(t), "a resolved lock leaves nothing behind")
		})
	}
}

func TestSpacedEmptyLookupsAskAnOperatorOnce(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)}
	s := newStore(t, newBucket(t)(), c)
	first, err := s.LockContact(ctx, principal)
	require.NoError(t, err)
	_, err = first.MarkCreating(ctx)
	require.NoError(t, err)
	first.RecordEmptyLookup()
	first.Release(ctx)

	// lookup takes the lock, as a later attempt or check does, records that
	// its listing missed the contact, and asks an operator when due.
	lookup := func() (needsAttention, blocked bool) {
		l, err := s.LockContact(ctx, principal)
		require.NoError(t, err)
		defer l.Release(ctx)
		l.RecordEmptyLookup()
		needsAttention = l.NeedsAttention()
		if needsAttention {
			require.NoError(t, l.MarkEscalated(ctx))
		}
		return needsAttention, l.CreateBlocked()
	}
	for range ContactAbsentLookups - 1 {
		c.Advance(ContactLookupSpacing)
		needsAttention, _ := lookup()
		assert.False(t, needsAttention)
		c.Advance(time.Minute)
		needsAttention, _ = lookup()
		assert.False(t, needsAttention, "a lookup closer than the spacing does not count")
	}
	c.Advance(ContactLookupSpacing)
	needsAttention, blocked := lookup()
	assert.True(t, needsAttention, "spaced lookups that missed the contact ask an operator")
	assert.True(t, blocked, "a create the lookups missed may still land")

	c.Advance(ContactLookupSpacing)
	needsAttention, blocked = lookup()
	assert.False(t, needsAttention, "an operator is asked once")
	assert.True(t, blocked)
}

func TestEscalationIsSavedBeforeTheOperatorIsAsked(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)}
	s := newStore(t, newBucket(t)(), c)
	first, err := s.LockContact(ctx, principal)
	require.NoError(t, err)
	_, err = first.MarkCreating(ctx)
	require.NoError(t, err)
	first.Release(ctx)
	due := func() *ContactLock {
		c.Advance(ContactLookupSpacing)
		l, err := s.LockContact(ctx, principal)
		require.NoError(t, err)
		for range ContactAbsentLookups {
			l.emptyLookups = append(l.emptyLookups, c.now)
		}
		require.True(t, l.NeedsAttention())
		return l
	}

	// The record changed under the holder: nothing is saved.
	l := due()
	entry, err := s.kv.Get(ctx, l.Key())
	require.NoError(t, err)
	_, err = s.kv.Put(ctx, l.Key(), entry.Value())
	require.NoError(t, err)
	assert.ErrorIs(t, l.MarkEscalated(ctx), ErrLockLost)
	assert.True(t, l.NeedsAttention(), "a failed save leaves the escalation to a later check")

	// Saved, it holds even if the holder dies without releasing.
	c.Advance(ContactLockTTL)
	require.NoError(t, due().MarkEscalated(ctx))
	c.Advance(ContactLockTTL + time.Second)
	next, err := s.LockContact(ctx, principal)
	require.NoError(t, err)
	defer next.Release(ctx)
	next.emptyLookups = append(next.emptyLookups, c.now, c.now, c.now)
	assert.False(t, next.NeedsAttention(), "the operator is not asked again")
}

func TestUnresolvedContactCreatesAreDueAfterTheSpacing(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)}
	s := newStore(t, newBucket(t)(), c)
	resolved, err := s.LockContact(ctx, "resolved")
	require.NoError(t, err)
	resolved.Release(ctx)
	lock, err := s.LockContact(ctx, principal)
	require.NoError(t, err)
	_, err = lock.MarkCreating(ctx)
	require.NoError(t, err)

	due, err := s.UnresolvedContactCreates(ctx)
	require.NoError(t, err)
	assert.Empty(t, due, "a held lock is not due")

	lock.Release(ctx)
	c.Advance(ContactLookupSpacing)
	due, err = s.UnresolvedContactCreates(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{principal}, due)
	entry, err := s.kv.Get(ctx, lock.Key())
	require.NoError(t, err)
	assert.NotContains(t, string(entry.Value()), principal, "the principal is sealed")

	escalated, err := s.LockContact(ctx, principal)
	require.NoError(t, err)
	require.NoError(t, escalated.MarkEscalated(ctx))
	escalated.Release(ctx)
	c.Advance(ContactLookupSpacing)
	due, err = s.UnresolvedContactCreates(ctx)
	require.NoError(t, err)
	assert.Empty(t, due, "a create handed to an operator is not checked again")
}

func TestContactCreateIsExportedAndErased(t *testing.T) {
	ctx := context.Background()
	kv := newBucket(t)()
	c := &clock{now: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)}
	s := newStore(t, kv, c)
	none, err := s.ExportContactCreate(ctx, principal)
	require.NoError(t, err)
	assert.Nil(t, none)
	require.NoError(t, s.EraseContactCreate(ctx, principal), "erasing nothing succeeds")

	lock, err := s.LockContact(ctx, principal)
	require.NoError(t, err)
	_, err = lock.MarkCreating(ctx)
	require.NoError(t, err)
	lock.Release(ctx)

	exported, err := s.ExportContactCreate(ctx, principal)
	require.NoError(t, err)
	assert.Equal(t, &ContactCreate{CreatingSince: c.Now()}, exported)
	assert.ErrorIs(t, s.Erase(ctx, principal, "lfx-event"), ErrContactCreateUnresolved,
		"erasure is not reported complete while the contact lock holds the principal")

	require.NoError(t, s.EraseContactCreate(ctx, principal))
	exported, err = s.ExportContactCreate(ctx, principal)
	require.NoError(t, err)
	assert.Nil(t, exported)
	assert.Equal(t, uint64(0), kv.messages(t), "erasure leaves no marker")
	assert.NoError(t, s.Erase(ctx, principal, "lfx-event"))
}

func TestOperatorDeletingTheContactLockAllowsACreate(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)}
	s := newStore(t, newBucket(t)(), c)
	first, err := s.LockContact(ctx, principal)
	require.NoError(t, err)
	_, err = first.MarkCreating(ctx)
	require.NoError(t, err)
	first.Release(ctx)

	require.NoError(t, s.kv.Delete(ctx, first.Key()))

	next, err := s.LockContact(ctx, principal)
	require.NoError(t, err)
	assert.False(t, next.CreateBlocked())
}

func TestCheckLease(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)}
	s := newStore(t, newBucket(t)(), c)
	claim := claimNew(t, s, request("key-1"))

	assert.NoError(t, s.CheckLease(ctx, claim.Attempt.UID, claim.LeaseToken))
	assert.ErrorIs(t, s.CheckLease(ctx, claim.Attempt.UID, "other-token"), ErrLeaseLost)
	c.Advance(DefaultLease)
	assert.ErrorIs(t, s.CheckLease(ctx, claim.Attempt.UID, claim.LeaseToken), ErrLeaseLost)
}
