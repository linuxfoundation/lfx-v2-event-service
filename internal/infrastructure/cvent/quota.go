// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package cvent

import (
	"context"
	"sync/atomic"
	"time"
)

// QuotaGate holds the pause that follows the account's daily quota running
// out. Cvent's limit is account-wide and every 429 counts toward it, so once
// one replica sees the quota exhausted, every client of every replica stops
// calling Cvent until the quota resets.
type QuotaGate interface {
	// PausedUntil returns when the pause ends; zero when there is none.
	PausedUntil() time.Time
	// Pause records that the quota is exhausted until the given time.
	Pause(ctx context.Context, until time.Time)
}

// LocalQuotaGate is a QuotaGate held by one process.
type LocalQuotaGate struct {
	until atomic.Int64
}

// PausedUntil implements QuotaGate.
func (g *LocalQuotaGate) PausedUntil() time.Time {
	if n := g.until.Load(); n != 0 {
		return time.Unix(0, n).UTC()
	}
	return time.Time{}
}

// Pause implements QuotaGate. It keeps the later of two pauses.
func (g *LocalQuotaGate) Pause(_ context.Context, until time.Time) {
	n := until.UnixNano()
	for {
		cur := g.until.Load()
		if cur >= n || g.until.CompareAndSwap(cur, n) {
			return
		}
	}
}

// QuotaResetAfter returns when the daily quota exhausted at now resets.
// Cvent's responses do not report it; it is taken as the next midnight UTC.
func QuotaResetAfter(now time.Time) time.Time {
	return now.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
}
