// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package attempts

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const syncEvent = "6b0e14bf-42c2-4621-a35c-9d0b3eeb8042"

func TestAnEventIsSyncedOncePerInterval(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)}
	connect := newBucket(t)
	one, two := newStore(t, connect(), c), newStore(t, connect(), c)

	ok, err := one.ClaimEventSync(ctx, syncEvent, 24*time.Hour)
	require.NoError(t, err)
	assert.True(t, ok, "the first claim wins")
	ok, err = two.ClaimEventSync(ctx, "6B0E14BF-42C2-4621-A35C-9D0B3EEB8042", 24*time.Hour)
	require.NoError(t, err)
	assert.False(t, ok, "another replica, in either case of the ID, waits for the interval")
	other, err := two.ClaimEventSync(ctx, "e2e2e2e2-0000-4000-8000-000000000002", 24*time.Hour)
	require.NoError(t, err)
	assert.True(t, other, "each event has its own claim")

	c.Advance(24*time.Hour - time.Second)
	ok, err = two.ClaimEventSync(ctx, syncEvent, 24*time.Hour)
	require.NoError(t, err)
	assert.False(t, ok)
	c.Advance(time.Second)
	ok, err = two.ClaimEventSync(ctx, syncEvent, 24*time.Hour)
	require.NoError(t, err)
	assert.True(t, ok, "due again after the interval")
	ok, err = one.ClaimEventSync(ctx, syncEvent, 24*time.Hour)
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestReplicasClaimingTogetherSyncOnce(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)}
	connect := newBucket(t)
	for round := range 2 {
		var won atomic.Int32
		var wg sync.WaitGroup
		for range 8 {
			s := newStore(t, connect(), c)
			wg.Add(1)
			go func() {
				defer wg.Done()
				ok, err := s.ClaimEventSync(ctx, syncEvent, time.Hour)
				assert.NoError(t, err)
				if ok {
					won.Add(1)
				}
			}()
		}
		wg.Wait()
		assert.EqualValues(t, 1, won.Load(), "round %d: a create race and an update race each have one winner", round)
		c.Advance(time.Hour)
	}
}

func TestAnUnreadableSyncTimeIsClaimedAgain(t *testing.T) {
	ctx := context.Background()
	kv := newBucket(t)()
	s := newStore(t, kv, &clock{now: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)})
	_, err := kv.Put(ctx, syncPrefix+syncEvent, []byte("garbage"))
	require.NoError(t, err)

	ok, err := s.ClaimEventSync(ctx, syncEvent, 24*time.Hour)

	require.NoError(t, err)
	assert.True(t, ok)
}

func TestAClaimLostBetweenReadAndWriteIsNotTaken(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)}
	kv := &racingReplicated{KeyValue: newBucket(t)()}
	s := newStore(t, kv, c)
	ok, err := s.ClaimEventSync(ctx, syncEvent, time.Hour)
	require.NoError(t, err)
	require.True(t, ok)
	c.Advance(time.Hour)

	kv.races = 1
	ok, err = s.ClaimEventSync(ctx, syncEvent, time.Hour)

	require.NoError(t, err)
	assert.False(t, ok, "another replica claimed it after it was read")
}
