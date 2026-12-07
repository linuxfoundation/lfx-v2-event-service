// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package attempts

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

const (
	// reconcilePrefix marks an attempt whose Cvent outcome is still being
	// established. The value is the attempt's record key.
	reconcilePrefix = "reconcile."
	// StaleCreating is how long an attempt may stay creating_in_cvent before
	// reconciliation takes its writer for dead: the attendee create it began
	// ends long before.
	StaleCreating = 5 * time.Minute
	// ConfirmedRecheck is how often a confirmed attempt is compared with
	// Cvent, so a cancellation made there is recorded, and an attempt handed
	// to an operator is looked at again, in case Cvent now settles it. It is
	// shorter than a day so a daily scan always finds it due.
	ConfirmedRecheck = 23 * time.Hour
)

// reconcileBackoff spaces the passes over an attempt in one state; the last
// interval repeats.
var reconcileBackoff = []time.Duration{
	30 * time.Second, time.Minute, 2 * time.Minute, 5 * time.Minute,
	10 * time.Minute, 20 * time.Minute, 30 * time.Minute, time.Hour,
}

// errNotDue ends a reconciliation claim that is not due.
var errNotDue = errors.New("reconciliation not due")

// reconciled reports whether reconciliation looks at attempts in the state.
func (s State) reconciled() bool {
	switch s {
	case StateCreatingInCvent, StateAwaitingConfirmation, StateOutcomeUnknown, StateConfirmed,
		StateFailedNeedsAttention:
		return true
	}
	return false
}

// unsettled reports whether the attempt's Cvent outcome is still being
// established, so it is marked for prompt reconciliation.
func (s State) unsettled() bool {
	switch s {
	case StateCreatingInCvent, StateAwaitingConfirmation, StateOutcomeUnknown:
		return true
	}
	return false
}

// reconcileDue reports whether a reconciliation pass over the attempt is due.
// Passes in one state follow reconcileBackoff from when it was entered; a
// creating_in_cvent attempt is due once stale, a confirmed one daily.
func reconcileDue(a *stored, now time.Time) bool {
	last := a.UpdatedAt
	if a.Progress.ReconcileCount > 0 && a.Progress.LastReconciledAt.After(last) {
		last = a.Progress.LastReconciledAt
	}
	switch a.State {
	case StateCreatingInCvent:
		return !now.Before(a.UpdatedAt.Add(StaleCreating))
	case StateConfirmed, StateFailedNeedsAttention:
		return !now.Before(last.Add(ConfirmedRecheck))
	case StateAwaitingConfirmation, StateOutcomeUnknown:
		i := min(a.Progress.ReconcileCount, len(reconcileBackoff)-1)
		return !now.Before(last.Add(reconcileBackoff[i]))
	}
	return false
}

// ClaimReconciliation starts a reconciliation pass over the attempt if one is
// due, counting it. Only one replica wins a due pass: the claim is a
// compare-and-set of the attempt's record. It returns false, without error,
// when no pass is due or the attempt is gone.
func (s *Store) ClaimReconciliation(ctx context.Context, uid string) (*Attempt, bool, error) {
	var state State
	a, err := s.update(ctx, uid, func(a *stored, now time.Time) error {
		state = a.State
		if !reconcileDue(a, now) {
			return errNotDue
		}
		a.Progress.ReconcileCount++
		a.Progress.LastReconciledAt = now
		return nil
	})
	switch {
	case errors.Is(err, errNotDue):
		if !state.unsettled() {
			// A mark left by a failed removal.
			s.unmarkReconcile(ctx, uid)
		}
		return nil, false, nil
	case errors.Is(err, ErrNotFound):
		s.unmarkReconcile(ctx, uid)
		return nil, false, nil
	case err != nil:
		return nil, false, err
	}
	if a.State.unsettled() {
		// Restores a mark lost between saving the attempt and writing it,
		// once the daily scan finds the attempt.
		s.ensureReconcileMark(ctx, uid)
	}
	return a, true, nil
}

// Unsettled returns the UIDs of the attempts marked for prompt
// reconciliation. A mark can be lost if the service stops between saving an
// attempt and writing it; ReconcilableAttempts finds those, and claiming a
// pass over one writes its mark again.
func (s *Store) Unsettled(ctx context.Context) ([]string, error) {
	return s.listKeys(ctx, reconcilePrefix)
}

// RecordMiss counts a pass that read Cvent and could not settle the attempt.
func (s *Store) RecordMiss(ctx context.Context, uid string) (*Attempt, error) {
	return s.update(ctx, uid, func(a *stored, _ time.Time) error {
		a.Progress.Misses++
		return nil
	})
}

// ReconcilableAttempts scans every record and returns the UIDs of the
// attempts reconciliation looks at: unsettled, confirmed and those handed to
// an operator. It reads every record, so it is meant for a daily pass. A
// record that cannot be read is skipped: the UIDs of the others are returned
// with an error that counts the skipped ones.
func (s *Store) ReconcilableAttempts(ctx context.Context) ([]string, error) {
	keys, err := s.listKeys(ctx, recordPrefix)
	if err != nil {
		return nil, err
	}
	var uids []string
	skipped := 0
	for _, key := range keys {
		rec, _, err := s.load(ctx, recordPrefix+key)
		if err != nil {
			if ctx.Err() != nil {
				return uids, ctx.Err()
			}
			skipped++
			continue
		}
		if rec == nil {
			continue
		}
		for _, a := range rec.Attempts {
			if a.State.reconciled() {
				uids = append(uids, a.UID)
			}
		}
	}
	if skipped > 0 {
		return uids, fmt.Errorf("%d of %d registration records could not be read", skipped, len(keys))
	}
	return uids, nil
}

// listKeys returns the keys under prefix, without it.
func (s *Store) listKeys(ctx context.Context, prefix string) ([]string, error) {
	lister, err := s.kv.ListKeysFiltered(ctx, prefix+">")
	if err != nil {
		return nil, err
	}
	defer func() { _ = lister.Stop() }()
	var out []string
	for key := range lister.Keys() {
		out = append(out, strings.TrimPrefix(key, prefix))
	}
	slices.Sort(out)
	return out, ctx.Err()
}

// markReconcile records whether the attempt needs prompt reconciliation after
// a change from one state to another. Failures are left to the daily scan.
func (s *Store) markReconcile(ctx context.Context, key, uid string, from, to State) {
	switch {
	case to.unsettled():
		if from != to {
			_, _ = s.kv.Put(ctx, reconcilePrefix+uid, []byte(key))
		}
	case from.unsettled():
		s.unmarkReconcile(ctx, uid)
		// A concurrent change may have made the attempt unsettled again and
		// written its mark just before this removed it.
		if a, err := s.Get(ctx, uid); err == nil && a.State.unsettled() {
			_, _ = s.kv.Put(ctx, reconcilePrefix+uid, []byte(key))
		}
	}
}

// purgeReconcileMarks removes the marks left for a record's attempts, except
// those of attempts it still holds, which a claim made during an erase may
// have marked.
func (s *Store) purgeReconcileMarks(ctx context.Context, key string) error {
	lister, err := s.kv.ListKeysFiltered(ctx, reconcilePrefix+">")
	if err != nil {
		return err
	}
	defer func() { _ = lister.Stop() }()
	var matched []string
	for k := range lister.Keys() {
		entry, err := s.kv.Get(ctx, k)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if string(entry.Value()) == key {
			matched = append(matched, strings.TrimPrefix(k, reconcilePrefix))
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	live, err := s.liveUIDs(ctx, key)
	if err != nil {
		return err
	}
	for _, uid := range matched {
		if !live[uid] {
			s.unmarkReconcile(ctx, uid)
		}
	}
	return nil
}

// ensureReconcileMark writes the attempt's mark if it is missing.
func (s *Store) ensureReconcileMark(ctx context.Context, uid string) {
	key, err := s.pointer(ctx, uid)
	if err != nil {
		return
	}
	_, _ = s.kv.Create(ctx, reconcilePrefix+uid, []byte(key))
}

func (s *Store) unmarkReconcile(ctx context.Context, uid string) {
	if err := s.kv.Delete(ctx, reconcilePrefix+uid); err != nil && !errors.Is(err, jetstream.ErrKeyNotFound) {
		return
	}
	_ = s.dropMarker(ctx, reconcilePrefix+uid)
}
