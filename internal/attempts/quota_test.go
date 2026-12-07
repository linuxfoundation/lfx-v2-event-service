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
	assert.Eventually(t, func() bool { return late.PausedUntil().Equal(midnight) }, 2*time.Second, 10*time.Millisecond,
		"a replica starting later finds the pause")

	one.Pause(ctx, midnight.Add(-time.Hour))
	assert.Equal(t, midnight, one.PausedUntil(), "an earlier end does not shorten the pause")

	require.NoError(t, one.kv.Delete(ctx, quotaKey))
	assert.Eventually(t, func() bool { return two.PausedUntil().IsZero() && one.PausedUntil().IsZero() },
		2*time.Second, 10*time.Millisecond, "an operator lifts the pause by deleting the key")
}
