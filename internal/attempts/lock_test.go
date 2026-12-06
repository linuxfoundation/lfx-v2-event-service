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

func TestSpacedEmptyLookupsAllowACreate(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)}
	s := newStore(t, newBucket(t)(), c)
	first, err := s.LockContact(ctx, principal)
	require.NoError(t, err)
	_, err = first.MarkCreating(ctx)
	require.NoError(t, err)
	first.RecordEmptyLookup()
	first.Release(ctx)

	// lookup takes the lock, as a later attempt does, and records that its
	// listing did not find the contact.
	lookup := func() bool {
		l, err := s.LockContact(ctx, principal)
		require.NoError(t, err)
		defer l.Release(ctx)
		l.RecordEmptyLookup()
		return l.CreateBlocked()
	}
	for range ContactAbsentLookups - 1 {
		c.Advance(ContactLookupSpacing)
		assert.True(t, lookup())
		c.Advance(time.Minute)
		assert.True(t, lookup(), "a lookup closer than the spacing does not count")
	}
	c.Advance(ContactLookupSpacing)
	assert.False(t, lookup(), "spaced lookups that never found the contact allow a create")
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
