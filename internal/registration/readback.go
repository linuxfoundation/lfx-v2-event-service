// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

var (
	// readBackDelays are when, after a submission whose outcome Cvent has
	// yet to show, its attendee is read back: Cvent shows a new
	// registration Accepted seconds after it accepts the write. After the
	// last, the reconciliation schedule carries on alone.
	readBackDelays = []time.Duration{2 * time.Second, 5 * time.Second, 10 * time.Second, 20 * time.Second}
	// readBackQueue bounds the submissions waiting to be followed, and
	// maxReadBacks the ones followed at once. A submission past either is
	// left to the reconciliation schedule.
	readBackQueue = 256
	maxReadBacks  = 64
)

// ReadBacks reads a new registration back from Cvent a few times in its
// first seconds, so it is confirmed without waiting for the reconciliation
// schedule, which first looks 30 seconds after the write. Each read-back is
// a pass like a webhook's: it neither counts towards the schedule's backoff
// nor postpones it, and it stops once the registration is settled. It runs
// with the background registrar, so its Cvent reads are paced apart from
// people registering. Read-backs are kept in memory: those of a replica that
// stops are left to the schedule.
type ReadBacks struct {
	r      *Registrar
	queue  chan readBack
	delays []time.Duration
	max    int
}

type readBack struct {
	uid string
	at  time.Time
}

// NewReadBacks returns ReadBacks running passes with r.
func NewReadBacks(r *Registrar) *ReadBacks {
	return &ReadBacks{r: r, queue: make(chan readBack, readBackQueue), delays: readBackDelays, max: maxReadBacks}
}

// Soon asks for the attempt to be read back shortly. It never blocks: when
// the queue is full, the reconciliation schedule reads it back instead.
func (b *ReadBacks) Soon(uid string) {
	select {
	case b.queue <- readBack{uid: uid, at: time.Now()}:
	default:
		slog.Warn("early read-back queue full: left to reconciliation", "registration_uid", uid)
	}
}

// Run follows the asked read-backs until ctx ends, then waits for those
// running to stop.
func (b *ReadBacks) Run(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	slots := make(chan struct{}, b.max)
	for {
		select {
		case <-ctx.Done():
			return
		case rb := <-b.queue:
			select {
			case slots <- struct{}{}:
			default:
				slog.WarnContext(ctx, "too many early read-backs: left to reconciliation", "registration_uid", rb.uid)
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-slots }()
				b.follow(ctx, rb)
			}()
		}
	}
}

// follow reads the attempt back at each delay after it was asked, until it
// is settled or gone.
func (b *ReadBacks) follow(ctx context.Context, rb readBack) {
	for _, d := range b.delays {
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(rb.at.Add(d))):
		}
		a, err := b.r.store.Get(ctx, rb.uid)
		if err != nil || !unsettled(a.State) {
			return
		}
		// Another pass reading it now, or a Cvent read that failed (the
		// pass logs it), is looked at again at the next delay. While the
		// Cvent quota is paused a pass returns at once, calling nothing.
		_, _ = b.r.reconcileNow(ctx, a, opReadBack)
	}
}
