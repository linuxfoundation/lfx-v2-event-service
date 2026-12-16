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
// reads its attendee back before answering. Cvent's create answers with the
// attendee's ID only, and shows it Accepted, with its confirmation number,
// about a second later; it can answer 404 just after the create. The first
// wait lets one read settle it in the usual case, about 2 Cvent calls (the
// attendee and its orders). About 5 seconds in all: a registration Cvent
// has not shown by then is answered pending and left to reconciliation.
var confirmDelays = []time.Duration{time.Second, 1500 * time.Millisecond, 2500 * time.Millisecond}

// confirmBudget bounds the reads back, Cvent's answers included, so a slow
// Cvent never holds the request near the server's write timeout (60 s) on
// top of the submission's own calls.
var confirmBudget = 10 * time.Second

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
// (event, contact, Accepted, a confirmation number, nothing charged), so it
// neither counts towards the schedule's backoff nor postpones it. It stops
// as soon as the attempt is settled or escalated, when the Cvent quota is
// paused or Cvent refuses the service's credentials, when the caller goes
// away, or after confirmBudget; the attempt is then left to reconciliation.
func (r *Registrar) confirmInRequest(ctx context.Context, a *attempts.Attempt) *attempts.Attempt {
	if r.paused() {
		return a
	}
	ctx, cancel := context.WithTimeout(ctx, r.confirmBudget)
	defer cancel()
	for _, d := range r.confirmDelays {
		select {
		case <-ctx.Done():
			return a
		case <-time.After(d):
		}
		// Another pass reading it now, or a Cvent read that failed (the pass
		// logs it), is read again after the next wait.
		// A read that found Cvent's daily quota spent paused it: nothing
		// more is read until the reset.
		_, err := r.reconcileNow(ctx, a, opConfirm, inRequest)
		if r.paused() || AccessDenied(err) {
			return a
		}
		next, err := r.store.Get(ctx, a.UID)
		if err != nil {
			slog.WarnContext(ctx, "registration state not read after its confirmation read",
				"registration_uid", a.UID, log.ErrKey, err)
			continue
		}
		a = next
		if !inRequest(a.State) {
			return a
		}
	}
	return a
}
