// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package attempts

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQuotaPauseIsSharedBetweenReplicas(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: time.Date(2026, 12, 7, 18, 0, 0, 0, time.UTC)}
	connect := newBucket(t)
	one, err := newStore(t, connect(), c).QuotaGate(ctx)
	require.NoError(t, err)
	defer one.Stop()
	two, err := newStore(t, connect(), c).QuotaGate(ctx)
	require.NoError(t, err)
	defer two.Stop()
	midnight := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)

	one.Pause(ctx, midnight)

	assert.Equal(t, midnight, one.PausedUntil(), "at once where the 429 was seen")
	assert.Eventually(t, func() bool { return two.PausedUntil().Equal(midnight) }, 2*time.Second, 10*time.Millisecond,
		"and on every other replica")

	late, err := newStore(t, connect(), c).QuotaGate(ctx)
	require.NoError(t, err)
	defer late.Stop()
	assert.Equal(t, midnight, late.PausedUntil(), "a replica starting later has the pause before it calls Cvent")

	one.Pause(ctx, midnight.Add(-time.Hour))
	assert.Equal(t, midnight, one.PausedUntil(), "an earlier end does not shorten the pause")
	// A replica that saw the quota run out just before midnight writes the
	// earlier end late, after another recorded the next day's.
	next := midnight.Add(24 * time.Hour)
	two.Pause(ctx, next)
	require.NoError(t, one.share(ctx, midnight))
	entry, err := one.kv.Get(ctx, quotaKey)
	require.NoError(t, err)
	assert.Equal(t, next.Format(time.RFC3339Nano), string(entry.Value()), "the later pause stays recorded")
	assert.Eventually(t, func() bool { return one.PausedUntil().Equal(next) }, 2*time.Second, 10*time.Millisecond)

	// A watched value older than this replica's own pause does not shorten it.
	later := next.Add(24 * time.Hour)
	two.until.Store(later.UnixNano())
	_, err = two.kv.Put(ctx, quotaKey, []byte(next.Format(time.RFC3339Nano)))
	require.NoError(t, err)
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, later, two.PausedUntil())

	require.NoError(t, one.kv.Delete(ctx, quotaKey))
	assert.Eventually(t, func() bool { return two.PausedUntil().IsZero() && one.PausedUntil().IsZero() },
		2*time.Second, 10*time.Millisecond, "an operator lifts the pause by deleting the key")
}

func TestStoppingTheQuotaWatcherAfterShutdownIsQuiet(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	ctx, cancel := context.WithCancel(context.Background())
	c := &clock{now: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)}
	g, err := newStore(t, newBucket(t)(), c).QuotaGate(ctx)
	require.NoError(t, err)

	// Shutdown cancels the context the watcher was made with, which already
	// unsubscribes it, before the container stops it.
	cancel()
	<-g.done
	g.Stop()

	assert.NotContains(t, logs.String(), "did not stop cleanly")
}
