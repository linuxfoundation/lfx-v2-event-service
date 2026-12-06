// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"math"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// Every form read reaches Cvent, whose request budget is shared account-wide,
// so each principal gets a small burst and then a slow refill. The limit is
// per replica; coordinating Cvent quota across replicas is separate work.
const (
	formReadBurst    = 5
	formReadInterval = 6 * time.Second
)

// principalLimiter is a token bucket per principal.
type principalLimiter struct {
	limit rate.Limit
	burst int
	now   func() time.Time

	mu        sync.Mutex
	buckets   map[string]*rate.Limiter
	lastPrune time.Time
}

func newPrincipalLimiter(interval time.Duration, burst int) *principalLimiter {
	return &principalLimiter{
		limit:   rate.Every(interval),
		burst:   burst,
		now:     time.Now,
		buckets: map[string]*rate.Limiter{},
	}
}

// allow takes a token for the principal. When none is left it returns the
// whole seconds to wait for the next one.
func (l *principalLimiter) allow(principal string) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.prune(now)
	bucket, ok := l.buckets[principal]
	if !ok {
		bucket = rate.NewLimiter(l.limit, l.burst)
		l.buckets[principal] = bucket
	}
	if bucket.AllowN(now, 1) {
		return true, 0
	}
	wait := (1 - bucket.TokensAt(now)) / float64(l.limit)
	// The tolerance keeps float error from rounding an exact 2s up to 3s.
	return false, max(1, int(math.Ceil(wait-1e-6)))
}

// prune drops buckets that have refilled completely: they behave exactly like
// new ones, so keeping them would only grow memory with every principal seen.
func (l *principalLimiter) prune(now time.Time) {
	refill := time.Duration(float64(l.burst) / float64(l.limit) * float64(time.Second))
	if now.Sub(l.lastPrune) < refill {
		return
	}
	l.lastPrune = now
	for principal, bucket := range l.buckets {
		if bucket.TokensAt(now) >= float64(l.burst) {
			delete(l.buckets, principal)
		}
	}
}
