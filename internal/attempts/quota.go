// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package attempts

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// quotaKey holds when the Cvent daily-quota pause ends, as RFC 3339. It names
// no person or event.
const quotaKey = "cvent-quota.paused-until"

// quotaWriteTimeout bounds sharing a pause, which runs on a request's path.
const quotaWriteTimeout = 2 * time.Second

// QuotaGate is the Cvent daily-quota pause, shared by every replica through
// the state bucket: a pause one replica records stops every replica's Cvent
// calls until it ends. Deleting the key lifts it, for an operator who knows
// the quota was reset. It implements cvent.QuotaGate.
type QuotaGate struct {
	kv      jetstream.KeyValue
	until   atomic.Int64
	watcher jetstream.KeyWatcher
	done    chan struct{}
}

// quotaLoadTimeout bounds waiting for the current pause at startup.
const quotaLoadTimeout = 10 * time.Second

// quotaWriteRetries bounds retrying a pause that lost a race to another
// replica's.
const quotaWriteRetries = 5

// QuotaGate starts following the shared pause. It returns once the current
// pause, if any, is loaded, so a replica started during a pause never calls
// Cvent before it knows. Stop ends it.
func (s *Store) QuotaGate(ctx context.Context) (*QuotaGate, error) {
	w, err := s.kv.Watch(ctx, quotaKey)
	if err != nil {
		return nil, err
	}
	g := &QuotaGate{kv: s.kv, watcher: w, done: make(chan struct{})}
	loaded := make(chan struct{})
	go func() {
		defer close(g.done)
		initial := true
		for e := range w.Updates() {
			if e == nil {
				// The current value, if any, has been delivered.
				if initial {
					initial = false
					close(loaded)
				}
				continue
			}
			g.apply(e)
		}
	}()
	wait, cancel := context.WithTimeout(ctx, quotaLoadTimeout)
	defer cancel()
	select {
	case <-loaded:
		return g, nil
	case <-g.done:
		return nil, errors.New("cvent quota watcher ended before loading the current pause")
	case <-wait.Done():
		g.Stop()
		return nil, fmt.Errorf("loading the cvent quota pause: %w", wait.Err())
	}
}

func (g *QuotaGate) apply(e jetstream.KeyValueEntry) {
	if e.Operation() != jetstream.KeyValuePut {
		g.until.Store(0)
		return
	}
	until, err := time.Parse(time.RFC3339Nano, string(e.Value()))
	if err != nil {
		slog.Warn("unreadable cvent quota pause ignored")
		return
	}
	// A value written before this replica's own later pause reached the
	// bucket must not shorten it; only a delete lifts a pause.
	n := until.UnixNano()
	for {
		cur := g.until.Load()
		if cur >= n || g.until.CompareAndSwap(cur, n) {
			return
		}
	}
}

// PausedUntil implements cvent.QuotaGate.
func (g *QuotaGate) PausedUntil() time.Time {
	if n := g.until.Load(); n != 0 {
		return time.Unix(0, n).UTC()
	}
	return time.Time{}
}

// Pause implements cvent.QuotaGate. It takes effect here at once and is
// shared with the other replicas; if sharing fails, they pause on their own
// first 429.
func (g *QuotaGate) Pause(ctx context.Context, until time.Time) {
	n := until.UnixNano()
	for {
		cur := g.until.Load()
		if cur >= n {
			return
		}
		if g.until.CompareAndSwap(cur, n) {
			break
		}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), quotaWriteTimeout)
	defer cancel()
	if err := g.share(ctx, until); err != nil {
		slog.WarnContext(ctx, "cvent quota pause not shared with other replicas", log.ErrKey, err)
	}
}

// share records the pause unless a later one is recorded, with a checked
// update, so a shorter pause written late never replaces a longer one.
func (g *QuotaGate) share(ctx context.Context, until time.Time) error {
	value := []byte(until.UTC().Format(time.RFC3339Nano))
	var err error
	for range quotaWriteRetries {
		var entry jetstream.KeyValueEntry
		entry, err = g.kv.Get(ctx, quotaKey)
		switch {
		case errors.Is(err, jetstream.ErrKeyNotFound):
			_, err = g.kv.Create(ctx, quotaKey, value)
		case err != nil:
			return err
		default:
			if stored, perr := time.Parse(time.RFC3339Nano, string(entry.Value())); perr == nil && !stored.Before(until) {
				return nil
			}
			_, err = g.kv.Update(ctx, quotaKey, value, entry.Revision())
		}
		if err == nil || !conflict(err) {
			return err
		}
	}
	return err
}

// Stop stops following the shared pause and waits for the watcher to end. A
// watcher already stopped by the end of the context it was made with, as at
// shutdown, is not reported.
func (g *QuotaGate) Stop() {
	if err := g.watcher.Stop(); err != nil && !errors.Is(err, jetstream.ErrConsumerNotFound) &&
		!errors.Is(err, nats.ErrBadSubscription) {
		slog.Warn("cvent quota watcher did not stop cleanly", log.ErrKey, err)
	}
	<-g.done
}
