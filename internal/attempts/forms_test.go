// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package attempts

import (
	"bytes"
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const formEvent = "6B0E14BF-42C2-4621-A35C-9D0B3EEB8042"

func TestAFormReadIsKeptAndLoaded(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)
	_, _, err := s.LoadForm(ctx, formEvent)
	require.ErrorIs(t, err, ErrNotFound, "none kept yet")

	at := time.Date(2026, 12, 16, 19, 0, 0, 0, time.UTC)
	require.NoError(t, s.SaveForm(ctx, formEvent, []byte("read-1"), at))
	data, readAt, err := s.LoadForm(ctx, formEvent)
	require.NoError(t, err)
	assert.Equal(t, []byte("read-1"), data)
	assert.True(t, at.Equal(readAt))

	_, _, err = s.LoadForm(ctx, "6b0e14bf-42c2-4621-a35c-9d0b3eeb8042")
	assert.NoError(t, err, "the event ID's case does not matter")
}

func TestAnOlderFormReadNeverReplacesANewerOne(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)
	at := time.Date(2026, 12, 16, 19, 0, 0, 0, time.UTC)
	require.NoError(t, s.SaveForm(ctx, formEvent, []byte("newer"), at))
	require.NoError(t, s.SaveForm(ctx, formEvent, []byte("older"), at.Add(-time.Second)))
	require.NoError(t, s.SaveForm(ctx, formEvent, []byte("same time"), at))

	data, _, err := s.LoadForm(ctx, formEvent)
	require.NoError(t, err)
	assert.Equal(t, []byte("newer"), data)

	require.NoError(t, s.SaveForm(ctx, formEvent, []byte("newest"), at.Add(time.Second)))
	data, _, err = s.LoadForm(ctx, formEvent)
	require.NoError(t, err)
	assert.Equal(t, []byte("newest"), data)
}

func TestReplicasSavingFormReadsAtOnceKeepTheNewest(t *testing.T) {
	ctx := context.Background()
	connect := newBucket(t)
	at := time.Date(2026, 12, 16, 19, 0, 0, 0, time.UTC)
	var wg sync.WaitGroup
	for i := range 8 {
		s := newStore(t, connect(), nil)
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.NoError(t, s.SaveForm(ctx, formEvent, []byte{byte('a' + i)}, at.Add(time.Duration(i)*time.Second)))
		}()
	}
	wg.Wait()
	data, readAt, err := newStore(t, connect(), nil).LoadForm(ctx, formEvent)
	require.NoError(t, err)
	assert.Equal(t, []byte{'h'}, data)
	assert.True(t, at.Add(7*time.Second).Equal(readAt))
}

func TestAForgottenFormReadIsNotLoadedNorRestoredByAnEarlierRead(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: time.Date(2026, 12, 16, 19, 0, 0, 0, time.UTC)}
	s := newStore(t, newBucket(t)(), c)
	begun := c.Now()
	require.NoError(t, s.SaveForm(ctx, formEvent, []byte("read-1"), begun))
	c.Advance(time.Second)
	require.NoError(t, s.ForgetForm(ctx, formEvent))

	_, _, err := s.LoadForm(ctx, formEvent)
	require.ErrorIs(t, err, ErrNotFound)

	// A read begun before the forget, saved after it, is not kept.
	require.NoError(t, s.SaveForm(ctx, formEvent, []byte("read-2"), begun.Add(500*time.Millisecond)))
	_, _, err = s.LoadForm(ctx, formEvent)
	require.ErrorIs(t, err, ErrNotFound)

	c.Advance(time.Second)
	require.NoError(t, s.SaveForm(ctx, formEvent, []byte("read-3"), c.Now()))
	data, _, err := s.LoadForm(ctx, formEvent)
	require.NoError(t, err)
	assert.Equal(t, []byte("read-3"), data)
}

func TestForgettingAFormNeverReadIsKept(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: time.Date(2026, 12, 16, 19, 0, 0, 0, time.UTC)}
	s := newStore(t, newBucket(t)(), c)
	require.NoError(t, s.ForgetForm(ctx, formEvent))
	require.NoError(t, s.SaveForm(ctx, formEvent, []byte("before"), c.Now().Add(-time.Second)))
	_, _, err := s.LoadForm(ctx, formEvent)
	require.ErrorIs(t, err, ErrNotFound, "a read begun before the forget is not kept")
}

// chartBucket is a bucket with the Helm chart's value size limit.
func chartBucket(t *testing.T) *bucket {
	t.Helper()
	b := newBucket(t)()
	kv, err := b.js.CreateOrUpdateKeyValue(context.Background(), jetstream.KeyValueConfig{
		Bucket: "chart-limits", MaxValueSize: 64 << 10})
	require.NoError(t, err)
	stream, err := b.js.Stream(context.Background(), "KV_chart-limits")
	require.NoError(t, err)
	return &bucket{KeyValue: kv, stream: stream, js: b.js}
}

func TestTheLargestFormReadKeptFitsTheChartsBucket(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, chartBucket(t), nil)
	at := time.Now()
	// The largest read whose record fits, base64 encoded in JSON.
	largest := 0
	for n := MaxFormRecord; n > 0; n-- {
		v, err := json.Marshal(formRead{ReadAt: at, Data: make([]byte, n)})
		require.NoError(t, err)
		if len(v) <= MaxFormRecord {
			largest = n
			break
		}
	}
	require.Greater(t, largest, 40<<10, "a real form read fits")
	require.NoError(t, s.SaveForm(ctx, formEvent, bytes.Repeat([]byte("a"), largest), at), "kept by the bucket")
	data, _, err := s.LoadForm(ctx, formEvent)
	require.NoError(t, err)
	assert.Len(t, data, largest)

	err = s.SaveForm(ctx, formEvent, bytes.Repeat([]byte("b"), largest+3), at.Add(time.Second))
	require.ErrorIs(t, err, ErrFormReadTooLarge, "refused before the bucket would refuse it")
	data, _, err = s.LoadForm(ctx, formEvent)
	require.NoError(t, err)
	assert.Equal(t, byte('a'), data[0], "the earlier read stays")

	assert.Error(t, s.SaveForm(ctx, formEvent, nil, at.Add(2*time.Second)), "an empty read is refused")
}

func TestForgettingDropsAReadDatedAheadByAnotherReplica(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: time.Date(2026, 12, 16, 19, 0, 0, 0, time.UTC)}
	connect := newBucket(t)
	ahead := newStore(t, connect(), nil)
	s := newStore(t, connect(), c)
	require.NoError(t, ahead.SaveForm(ctx, formEvent, []byte("ahead"), c.Now().Add(30*time.Second)))

	require.NoError(t, s.ForgetForm(ctx, formEvent))
	_, _, err := s.LoadForm(ctx, formEvent)
	require.ErrorIs(t, err, ErrNotFound, "dropped although dated ahead")

	require.NoError(t, ahead.SaveForm(ctx, formEvent, []byte("in flight"), c.Now().Add(30*time.Second)))
	_, _, err = s.LoadForm(ctx, formEvent)
	require.ErrorIs(t, err, ErrNotFound, "a read begun before the forget is still not kept")

	require.NoError(t, s.SaveForm(ctx, formEvent, []byte("later"), c.Now().Add(31*time.Second)))
	_, _, err = s.LoadForm(ctx, formEvent)
	require.NoError(t, err, "a read begun after it is kept")
}

func TestAFormReadKeyIsACventEventIDOnly(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)
	for _, id := range []string{"", "a.b", "reservations.>", "*", "a b", "é"} {
		assert.Error(t, s.SaveForm(ctx, id, []byte("x"), time.Now()), "%q", id)
		_, _, err := s.LoadForm(ctx, id)
		assert.Error(t, err, "%q", id)
		assert.NotErrorIs(t, err, ErrNotFound, "%q", id)
		assert.Error(t, s.ForgetForm(ctx, id), "%q", id)
	}
}

func TestAFormReadIsNotAnAttemptsKey(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)
	require.NoError(t, s.SaveForm(ctx, formEvent, []byte("read"), time.Now()))
	unsettled, err := s.Unsettled(ctx)
	require.NoError(t, err)
	assert.Empty(t, unsettled)
	keys, err := s.listKeys(ctx, recordPrefix)
	require.NoError(t, err)
	assert.Empty(t, keys)
}

func TestAFormReadSavedDuringAnotherUpdateIsRetried(t *testing.T) {
	ctx := context.Background()
	kv := &racingReplicated{KeyValue: newBucket(t)()}
	s := newStore(t, kv, nil)
	at := time.Date(2026, 12, 16, 19, 0, 0, 0, time.UTC)
	require.NoError(t, s.SaveForm(ctx, formEvent, []byte("read-1"), at))

	kv.races = 1 // another replica updates the key between the read and the update
	require.NoError(t, s.SaveForm(ctx, formEvent, []byte("read-2"), at.Add(time.Second)))
	data, _, err := s.LoadForm(ctx, formEvent)
	require.NoError(t, err)
	assert.Equal(t, []byte("read-2"), data)
}
