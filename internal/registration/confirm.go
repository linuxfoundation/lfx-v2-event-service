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

// confirmDelays are the waits, one before each read, with which a submission
// reads its attendee back before answering; each read is due their sum so far
// after the read-back starts, whatever the reads before it took. Cvent's create
// answers with the attendee's ID only, and shows it Accepted, with its
// confirmation number, about a second later; it can answer 404 just after the
// create. The first wait lets one read settle it in the usual case, about 2
// Cvent calls (the attendee and its orders): on prod (Dec 16 and 17) three of
// four were shown to the read 1 second after the write. The fourth was shown
// between 1.3 and 2.8 seconds after it, so the next reads follow 0.6 seconds
// apart until 2.8 seconds, then further apart (1, 1.6, 2.2, 2.8, 3.8 and 5.3
// seconds): one read each until Cvent shows it. About 5 seconds in all: a
// registration Cvent has not shown by then is answered pending and left to
// reconciliation.
var confirmDelays = []time.Duration{
	time.Second, 600 * time.Millisecond, 600 * time.Millisecond, 600 * time.Millisecond,
	time.Second, 1500 * time.Millisecond,
}

// confirmBudget bounds the reads back, Cvent's answers included, so a slow
// Cvent never holds the request near the server's write timeout (60 s) on
// top of the submission's own calls.
var confirmBudget = 10 * time.Second

// cancelDelays are the waits, one before each read, with which a cancellation
// Cvent accepted is read back before it is answered, due as confirmDelays are.
// Cvent shows a cancellation in a read about 7 seconds after accepting it
// (sandbox, Dec 8), later than a new attendee, so the reads come 1.5, 3.5, 6
// and 9 seconds after it, one attendee read each. One Cvent has not shown by
// then is answered pending and left to reconciliation.
var cancelDelays = []time.Duration{1500 * time.Millisecond, 2 * time.Second, 2500 * time.Millisecond, 3 * time.Second}

// cancelBudget bounds a cancellation's reads back, Cvent's answers
// included, as confirmBudget does a submission's.
var cancelBudget = 12 * time.Second

// inRequest reports whether a submission in state s is read back before it
// is answered: Cvent accepted the write, or did not answer it. A create is
// never sent again; one whose outcome is unknown is looked for on the
// person's contact (one Cvent call), and confirmed if Cvent shows it.
func inRequest(s attempts.State) bool {
	return s == attempts.StateAwaitingConfirmation || s == attempts.StateOutcomeUnknown
}

// confirmInRequest reads back, within the request, the attendee a submission
// wrote, and returns the attempt as last recorded: confirmed in the usual
// case. Each read is a pass like a webhook's, with reconciliation's checks
// (event, contact, Accepted, a confirmation number, nothing charged).
func (r *Registrar) confirmInRequest(ctx context.Context, a *attempts.Attempt) *attempts.Attempt {
	return r.readBackInRequest(ctx, a, opConfirm, r.confirmDelays, r.confirmBudget, inRequest,
		func(a *attempts.Attempt) bool { return inRequest(a.State) })
}

// confirmCancelInRequest reads back, within the request, the attendee whose
// cancellation Cvent accepted or did not answer, and returns the attempt as
// last recorded: cancelled in the usual case. Cvent shows a cancellation
// seconds after accepting it; each read is a pass over the confirmed
// attempt, one attendee read, that records the cancellation it finds.
func (r *Registrar) confirmCancelInRequest(ctx context.Context, a *attempts.Attempt) *attempts.Attempt {
	// Within the request, a confirmed attempt is one whose cancellation is
	// still pending: this request just claimed it.
	return r.readBackInRequest(ctx, a, opCancelConfirm, r.cancelDelays, r.cancelBudget, isConfirmed,
		func(a *attempts.Attempt) bool { return isConfirmed(a.State) })
}

func isConfirmed(s attempts.State) bool { return s == attempts.StateConfirmed }

// readBackInRequest reads the attempt back from Cvent after each of
// delays while waiting reports it unsettled, and returns it as last
// recorded. Each read is a prompted pass (reconcileNow) over an attempt in a
// state only accepts, so it neither counts towards the schedule's backoff
// nor postpones it. It stops as soon as the attempt is settled or
// escalated, when the Cvent quota is paused or Cvent refuses the service's
// credentials, when the caller goes away, or after budget; the
// attempt is then left to reconciliation.
func (r *Registrar) readBackInRequest(ctx context.Context, a *attempts.Attempt, op string,
	delays []time.Duration, budget time.Duration,
	only func(attempts.State) bool, waiting func(*attempts.Attempt) bool) *attempts.Attempt {
	if r.paused() {
		return a
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	// Each read is due at a fixed time from the start, the sum of the waits
	// so far, so a slow read does not push the later ones back; one due
	// while a read ran follows it at once.
	start := time.Now()
	var due time.Duration
	for _, d := range delays {
		due += d
		select {
		case <-ctx.Done():
			return a
		case <-time.After(time.Until(start.Add(due))):
		}
		// Another pass reading it now, or a Cvent read that failed (the pass
		// logs it), is read again after the next wait.
		// A read that found Cvent's daily quota spent paused it: nothing
		// more is read until the reset.
		_, err := r.reconcileNow(ctx, a, op, only)
		if r.paused() || AccessDenied(err) {
			return a
		}
		next, err := r.store.Get(ctx, a.UID)
		if err != nil {
			slog.WarnContext(ctx, "registration state not read after a read back",
				"registration_uid", a.UID, log.ErrKey, err)
			continue
		}
		a = next
		if !waiting(a) {
			return a
		}
	}
	return a
}
