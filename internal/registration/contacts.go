// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"log/slog"
	"time"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

const (
	// ContactCheckInterval is how often RunContactChecks looks for unresolved
	// contact creates. Each is looked up at most every
	// attempts.ContactLookupSpacing.
	ContactCheckInterval = 5 * time.Minute
	// contactCheckLockWait bounds the wait for a contact lock an attempt
	// holds; that attempt does the lookup itself.
	contactCheckLockWait = 5 * time.Second
)

// RunContactChecks runs CheckContactCreates every interval until ctx ends.
// Every replica may run it: the contact lock serializes the checks.
func (r *Registrar) RunContactChecks(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := r.CheckContactCreates(ctx); err != nil && ctx.Err() == nil {
				slog.ErrorContext(ctx, "contact create check failed", log.ErrKey, err)
			}
		}
	}
}

// CheckContactCreates looks, by LFID, for the contact of each contact create
// whose outcome is unknown, so it is resolved without waiting for the person
// to try again. A contact found resolves it; a lookup that misses it counts
// towards asking an operator. It never creates a contact.
//
// It shares reconciliation's quota pause: nothing is read while Cvent's daily
// quota is exhausted, and a lookup that finds it exhausted pauses both.
func (r *Registrar) CheckContactCreates(ctx context.Context) error {
	if r.paused() {
		return nil
	}
	principals, err := r.store.UnresolvedContactCreates(ctx)
	if err != nil {
		return err
	}
	for _, principal := range principals {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if r.paused() {
			return nil
		}
		r.checkContactCreate(ctx, principal)
	}
	return nil
}

func (r *Registrar) checkContactCreate(ctx context.Context, principal string) {
	ctx, done := r.metrics.measure(ctx, opContactCheck)
	defer done()
	wait, cancel := context.WithTimeout(ctx, contactCheckLockWait)
	defer cancel()
	lock, err := r.store.LockContact(wait, principal)
	if err != nil {
		return
	}
	defer lock.Release(context.WithoutCancel(ctx))
	// Another replica may have looked, or the create been resolved, since
	// the principal was listed.
	if !lock.CheckDue() {
		return
	}
	contacts, err := r.cvent.ListContactsBySourceID(ctx, principal)
	if err != nil {
		if !r.quotaExhausted(ctx, err) {
			slog.WarnContext(ctx, "contact create check lookup failed", "contact_lock", lock.Key(), log.ErrKey, err)
		}
		return
	}
	if len(contacts) > 0 {
		lock.Resolve()
		slog.InfoContext(ctx, "contact create resolved: the contact exists", "contact_lock", lock.Key())
		return
	}
	lock.RecordEmptyLookup()
	r.escalateContact(ctx, lock)
}

// escalate asks an operator, once, to resolve a contact create that spaced
// lookups have not found. Creation stays blocked: Cvent may still process it.
// The operator checks Cvent for a contact with the person's LFID and, if none
// exists, deletes the lock's key.
func (r *Registrar) escalateContact(ctx context.Context, lock *attempts.ContactLock) {
	if !lock.NeedsAttention() {
		return
	}
	// Recorded first, so a failed save cannot make a later check ask again.
	if err := lock.MarkEscalated(ctx); err != nil {
		slog.WarnContext(ctx, "contact create escalation not recorded; a later check retries",
			"contact_lock", lock.Key(), log.ErrKey, err)
		return
	}
	r.metrics.recordNeedsAttention(ctx, CodeContactOutcomeUnknown)
	slog.ErrorContext(ctx, "contact create needs attention: not found after spaced lookups",
		"contact_lock", lock.Key(), "error_code", CodeContactOutcomeUnknown)
}
