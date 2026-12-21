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

	"github.com/google/uuid"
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
	// PassLease is how long a claimed pass keeps the attempt. A pass must end
	// well within it; until it expires no other pass can be claimed, even
	// after the pass changes the attempt's state.
	PassLease = 2 * time.Minute
	// CancelRecheck is how often a confirmed attempt whose cancellation was
	// sent is read back from Cvent, which shows a cancellation seconds after
	// accepting it (sandbox, Dec 8).
	CancelRecheck = time.Minute
	// CancelReadBack is how long it is read back that often; after that it is
	// compared daily, like any confirmed attempt.
	CancelReadBack = 10 * time.Minute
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
	if now.Before(a.Progress.PassExpires) {
		// A pass is in flight.
		return false
	}
	last := a.UpdatedAt
	if a.Progress.ReconcileCount > 0 && a.Progress.LastReconciledAt.After(last) {
		last = a.Progress.LastReconciledAt
	}
	switch a.State {
	case StateCreatingInCvent:
		return !now.Before(a.UpdatedAt.Add(StaleCreating))
	case StateConfirmed, StateFailedNeedsAttention:
		if a.State == StateConfirmed && a.Progress.CancelPending(now) {
			sent := a.Progress.CancelSentAt
			if last.After(sent) {
				sent = last
			}
			return !now.Before(sent.Add(CancelRecheck))
		}
		return !now.Before(last.Add(ConfirmedRecheck))
	case StateAwaitingConfirmation, StateOutcomeUnknown:
		i := min(a.Progress.ReconcileCount, len(reconcileBackoff)-1)
		return !now.Before(last.Add(reconcileBackoff[i]))
	}
	return false
}

// Pass is a claimed reconciliation pass over one attempt. Everything it
// records needs its lease, so a pass that outlived it, whose reads may be
// stale, cannot undo what a newer pass decided.
type Pass struct {
	s     *Store
	token string
	// prompted is a pass ClaimReconciliationNow started, outside the schedule.
	prompted bool
	// cancelSent is a pass over a confirmed attempt whose cancellation is
	// unresolved.
	cancelSent bool
	// Attempt is the attempt as last recorded by the pass.
	Attempt *Attempt
}

type passKey struct{}

// keepScheduleKey marks a save that must not move UpdatedAt, from which the
// reconciliation backoff counts: the bookkeeping of a prompted pass.
type keepScheduleKey struct{}

func keepSchedule(ctx context.Context) context.Context {
	return context.WithValue(ctx, keepScheduleKey{}, true)
}

// ctx makes the store check the pass's lease before each change.
func (p *Pass) ctx(ctx context.Context) context.Context {
	return context.WithValue(ctx, passKey{}, p)
}

// checkPass fails with ErrPassLost when ctx carries a pass on the attempt
// whose lease is no longer live.
func checkPass(ctx context.Context, a *stored, now time.Time) error {
	p, ok := ctx.Value(passKey{}).(*Pass)
	if !ok || p.Attempt.UID != a.UID {
		return nil
	}
	if a.Progress.PassToken != p.token || !now.Before(a.Progress.PassExpires) {
		return ErrPassLost
	}
	return nil
}

func (p *Pass) record(a *Attempt, err error) (*Attempt, error) {
	if err == nil {
		p.Attempt = a
	}
	return a, err
}

// MarkOutcomeUnknown is Store.MarkOutcomeUnknown within the pass.
func (p *Pass) MarkOutcomeUnknown(ctx context.Context, code string) (*Attempt, error) {
	return p.record(p.s.MarkOutcomeUnknown(p.ctx(ctx), p.Attempt.UID, code))
}

// MarkAwaiting is Store.MarkAwaiting within the pass.
func (p *Pass) MarkAwaiting(ctx context.Context, attendeeID string) (*Attempt, error) {
	return p.record(p.s.MarkAwaiting(p.ctx(ctx), p.Attempt.UID, attendeeID))
}

// Confirm is Store.Confirm within the pass.
func (p *Pass) Confirm(ctx context.Context, confirmationNumber string) (*Attempt, error) {
	return p.record(p.s.Confirm(p.ctx(ctx), p.Attempt.UID, confirmationNumber))
}

// MarkNeedsAttention is Store.MarkNeedsAttention within the pass.
func (p *Pass) MarkNeedsAttention(ctx context.Context, code string) (*Attempt, error) {
	return p.record(p.s.MarkNeedsAttention(p.ctx(ctx), p.Attempt.UID, code))
}

// MarkCancelled is Store.MarkCancelled within the pass.
func (p *Pass) MarkCancelled(ctx context.Context) (*Attempt, error) {
	return p.record(p.s.MarkCancelled(p.ctx(ctx), p.Attempt.UID))
}

// Unlink is Store.Unlink within the pass.
func (p *Pass) Unlink(ctx context.Context) error {
	return p.s.Unlink(p.ctx(ctx), p.Attempt.UID)
}

// Prompted reports whether the pass ran outside the schedule: prompted by a
// webhook, or read back within the request of a new registration or of a
// cancellation.
func (p *Pass) Prompted() bool { return p.prompted }

// ReadsBackCancel reports whether the pass reads back a cancellation sent
// to Cvent and still unresolved, however long ago it was sent.
func (p *Pass) ReadsBackCancel() bool { return p.cancelSent }

// RecordDiscount is Store.RecordDiscount within the pass.
func (p *Pass) RecordDiscount(ctx context.Context, step DiscountStep, itemID string, send bool) (*Attempt, error) {
	return p.record(p.s.RecordDiscount(p.ctx(ctx), p.Attempt.UID, step, itemID, send))
}

// ClearDiscountSend is Store.ClearDiscountSend within the pass.
func (p *Pass) ClearDiscountSend(ctx context.Context) (*Attempt, error) {
	return p.record(p.s.ClearDiscountSend(p.ctx(ctx), p.Attempt.UID))
}

// RecordMiss counts the pass as one that read Cvent and could not settle the
// attempt.
func (p *Pass) RecordMiss(ctx context.Context) (*Attempt, error) {
	return p.record(p.s.update(p.ctx(ctx), p.Attempt.UID, func(a *stored, _ time.Time) error {
		a.Progress.Misses++
		return nil
	}))
}

// End releases the lease, so the next pass follows the backoff alone. A pass
// that is not ended keeps the attempt until its lease expires.
func (p *Pass) End(ctx context.Context) {
	if p.prompted {
		ctx = keepSchedule(ctx)
	}
	_, _ = p.s.update(p.ctx(ctx), p.Attempt.UID, func(a *stored, _ time.Time) error {
		a.Progress.PassToken, a.Progress.PassExpires = "", time.Time{}
		return nil
	})
}

// ClaimReconciliation starts a reconciliation pass over the attempt if one is
// due, counting it. Only one replica wins a due pass: the claim is a
// compare-and-set of the attempt's record, and it holds the attempt for
// PassLease. It returns false, without error, when no pass is due or the
// attempt is gone.
func (s *Store) ClaimReconciliation(ctx context.Context, uid string) (*Pass, bool, error) {
	var state State
	pending, sent := false, false
	token := uuid.NewString()
	a, err := s.update(ctx, uid, func(a *stored, now time.Time) error {
		state = a.State
		pending = a.State == StateConfirmed && a.Progress.CancelPending(now)
		sent = a.State == StateConfirmed && a.Progress.CancelSent()
		if !reconcileDue(a, now) {
			return errNotDue
		}
		a.Progress.ReconcileCount++
		a.Progress.LastReconciledAt = now
		a.Progress.PassToken, a.Progress.PassExpires = token, now.Add(PassLease)
		return nil
	})
	switch {
	case errors.Is(err, errNotDue):
		if !state.unsettled() && !pending {
			// A mark left by a failed removal.
			s.dropReconcileMark(ctx, uid)
		}
		return nil, false, nil
	case errors.Is(err, ErrNotFound):
		s.unmarkReconcile(ctx, uid)
		return nil, false, nil
	case err != nil:
		return nil, false, err
	}
	if a.State.unsettled() || pending {
		// Restores a mark lost between saving the attempt and writing it,
		// once the daily scan finds the attempt.
		s.ensureReconcileMark(ctx, uid)
	}
	return &Pass{s: s, token: token, Attempt: a, cancelSent: sent}, true, nil
}

// ClaimReconciliationNow starts a reconciliation pass over the attempt at
// once, whatever its backoff, because Cvent reported a change to its
// attendee or a request reads back what it sent. Claiming and ending the pass leave the schedule as it was: it
// neither counts towards the backoff nor postpones the next scheduled pass;
// what the pass records still does. It returns false,
// without error, when the attempt is gone, in a state reconciliation does not
// look at, or creating_in_cvent with a writer that may still be running; and
// ErrPassInFlight while another pass holds the attempt.
func (s *Store) ClaimReconciliationNow(ctx context.Context, uid string) (*Pass, bool, error) {
	token := uuid.NewString()
	a, err := s.update(keepSchedule(ctx), uid, func(a *stored, now time.Time) error {
		switch {
		case now.Before(a.Progress.PassExpires):
			return ErrPassInFlight
		case !a.State.reconciled(), a.State == StateCreatingInCvent && !reconcileDue(a, now):
			return errNotDue
		}
		a.Progress.PassToken, a.Progress.PassExpires = token, now.Add(PassLease)
		return nil
	})
	switch {
	case errors.Is(err, errNotDue), errors.Is(err, ErrNotFound):
		return nil, false, nil
	case err != nil:
		return nil, false, err
	}
	return &Pass{s: s, token: token, Attempt: a, prompted: true}, true, nil
}

// ClaimCancel claims the cancellation of a confirmed attempt before it is
// sent to Cvent, so it is sent once: by one request, and not again while it
// is read back. It records when it was claimed and marks the attempt for
// prompt reconciliation, which reads the attendee back every CancelRecheck
// for CancelReadBack and records the cancellation it finds; a claim whose
// sender stopped before sending is read back the same way. It returns false,
// with the attempt, while an earlier cancellation is still read back. It
// fails with ErrInvalidTransition unless the attempt is confirmed.
func (s *Store) ClaimCancel(ctx context.Context, uid string) (*Attempt, bool, error) {
	var key string
	claimed := false
	a, err := s.updateWithKey(keepSchedule(ctx), uid, &key, func(a *stored, now time.Time) error {
		claimed = false
		switch {
		case a.State != StateConfirmed:
			return fmt.Errorf("%w: cancel of %s", ErrInvalidTransition, a.State)
		case a.Progress.CancelPending(now):
			return errNotDue
		case a.Progress.editing(now), now.Before(a.Progress.EditUnresolvedUntil):
			return ErrEditInProgress
		}
		a.Progress.CancelSentAt = now
		claimed = true
		return nil
	})
	if errors.Is(err, errNotDue) {
		a, err = s.Get(ctx, uid)
		return a, false, err
	}
	if err != nil {
		return nil, false, err
	}
	_, _ = s.kv.Put(ctx, reconcilePrefix+uid, []byte(key))
	return a, claimed, nil
}

// CancelPending reports whether a's cancellation was sent and is still read
// back every minute, when ClaimCancel claims it again only after that.
func (s *Store) CancelPending(a *Attempt) bool { return a.Progress.CancelPending(s.now()) }

// ReleaseCancel withdraws a claimed cancellation Cvent refused, so the
// attempt is no longer read back for it.
func (s *Store) ReleaseCancel(ctx context.Context, uid string) error {
	_, err := s.update(keepSchedule(ctx), uid, func(a *stored, _ time.Time) error {
		a.Progress.CancelSentAt = time.Time{}
		return nil
	})
	return err
}

// EditLease is how long an answer edit holds its attempt. The holder
// bounds its update and read-back to end well before it; one that stops
// leaves it to expire.
const EditLease = 45 * time.Second

// EditUnresolvedHold is how long a cancellation waits after an edit whose
// update may still reach Cvent. It is far beyond the life of any request
// Cvent could still be processing; the answers are not kept, so the edit
// cannot be read back to resolve it sooner.
const EditUnresolvedHold = 10 * time.Minute

// EditClaim is an answer edit's claim on its attempt (ClaimEdit).
type EditClaim struct {
	Token string
	// guard is the cancellation guard the claim set; prior is the one it
	// found, which a safe settlement restores.
	guard, prior time.Time
}

// ClaimEdit claims a confirmed attempt for an answer edit before it is sent
// to Cvent, so an edit and a cancellation are never sent together: an edit
// sends the attendee as Accepted, which must not overtake a cancellation.
// The claim holds the attempt for EditLease and, before anything is sent,
// refuses cancellations for EditUnresolvedHold: if the holder stops, or
// cannot settle, the update may still reach Cvent. It fails with
// ErrCancelSent while a cancellation is unresolved, ErrEditInProgress while
// another edit holds it, and ErrInvalidTransition unless the attempt is
// confirmed.
func (s *Store) ClaimEdit(ctx context.Context, uid string) (EditClaim, error) {
	claim := EditClaim{Token: uuid.NewString()}
	_, err := s.update(keepSchedule(ctx), uid, func(a *stored, now time.Time) error {
		switch {
		case a.State != StateConfirmed:
			return fmt.Errorf("%w: edit of %s", ErrInvalidTransition, a.State)
		case a.Progress.CancelSent():
			return ErrCancelSent
		case a.Progress.editing(now):
			return ErrEditInProgress
		}
		claim.prior, claim.guard = a.Progress.EditUnresolvedUntil, now.Add(EditUnresolvedHold)
		a.Progress.EditToken, a.Progress.EditExpires = claim.Token, now.Add(EditLease)
		a.Progress.EditUnresolvedUntil = claim.guard
		return nil
	})
	if err != nil {
		return EditClaim{}, err
	}
	return claim, nil
}

// SettleEdit ends an edit's claim; a claim taken over since is left alone.
// safe means its update cannot reach Cvent later: Cvent refused it, it was
// not sent, or Cvent answered and shows it. Only then is its cancellation
// guard lifted, back to the one it found, unless a later edit extended it.
// Otherwise the guard stays until it expires.
func (s *Store) SettleEdit(ctx context.Context, uid string, claim EditClaim, safe bool) error {
	_, err := s.update(keepSchedule(ctx), uid, func(a *stored, _ time.Time) error {
		changed := false
		if a.Progress.EditToken == claim.Token {
			a.Progress.EditToken, a.Progress.EditExpires = "", time.Time{}
			changed = true
		}
		if safe && a.Progress.EditUnresolvedUntil.Equal(claim.guard) {
			a.Progress.EditUnresolvedUntil = claim.prior
			changed = true
		}
		if !changed {
			return errNotDue
		}
		return nil
	})
	if errors.Is(err, errNotDue) {
		return nil
	}
	return err
}

// Unsettled returns the UIDs of the attempts marked for prompt
// reconciliation. A mark can be lost if the service stops between saving an
// attempt and writing it; ReconcilableAttempts finds those, and claiming a
// pass over one writes its mark again.
func (s *Store) Unsettled(ctx context.Context) ([]string, error) {
	return s.listKeys(ctx, reconcilePrefix)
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
	case from.unsettled(), to == StateCancelled:
		// Also the mark of a confirmed attempt whose cancellation was read
		// back: a cancelled attempt is not reconciled.
		s.dropReconcileMark(ctx, uid)
	}
}

// dropReconcileMark removes the attempt's reconcile mark, then restores it
// when the attempt, read again, still needs prompt reconciliation: a
// concurrent change, such as one making it unsettled again or a cancellation
// claimed, may have written its mark just before the removal, from a state
// read before it.
func (s *Store) dropReconcileMark(ctx context.Context, uid string) {
	s.unmarkReconcile(ctx, uid)
	a, err := s.Get(ctx, uid)
	if err == nil && (a.State.unsettled() || a.State == StateConfirmed && a.Progress.CancelPending(s.now())) {
		s.ensureReconcileMark(ctx, uid)
	}
}

// purgeMarks removes the marks under prefix left for a record's attempts,
// except those of attempts it still holds, which a claim made during an
// erase may have marked.
func (s *Store) purgeMarks(ctx context.Context, prefix, key string) error {
	lister, err := s.kv.ListKeysFiltered(ctx, prefix+">")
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
			matched = append(matched, strings.TrimPrefix(k, prefix))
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
		if live[uid] {
			continue
		}
		if err := s.forgetPointer(ctx, prefix+uid); err != nil {
			return err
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
