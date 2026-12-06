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

	release, err := s.LockContact(ctx, principal)
	require.NoError(t, err)
	acquired := make(chan func(context.Context))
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

	release(ctx)
	(<-acquired)(ctx)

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
	release, err := s.LockContact(ctx, principal)
	require.NoError(t, err, "a holder that died does not block forever")

	stale(ctx)
	waitCtx, cancel := context.WithTimeout(ctx, 2*contactLockPoll)
	defer cancel()
	_, err = s.LockContact(waitCtx, principal)
	assert.ErrorIs(t, err, context.DeadlineExceeded, "the stale holder's release keeps the new lock")

	release(ctx)
	assert.Equal(t, uint64(0), kv.messages(t), "a released lock leaves no marker")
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
