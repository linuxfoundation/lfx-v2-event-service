// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"errors"
	"strings"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
)

// ErrNotMadeHere means no confirmed registration of the person's recorded
// the attendee for the event.
var ErrNotMadeHere = errors.New("no confirmed registration made here")

// ErrDiscountUnsettled means the attendee is recorded here by a registration
// whose discount has not been settled: Cvent may show it Accepted, at full
// price, before the discount and its refund are done, or whatever the
// outcome of an escalated one. It is not yet a confirmed registration.
var ErrDiscountUnsettled = errors.New("registration with an unsettled discount")

// MadeHere returns the person's confirmed registration for the event that
// recorded the Cvent attendee, so the reader of their accepted registration
// can be given its UID, to cancel or edit it. It reads the state store only,
// never Cvent: the attendee comes from the Cvent read already made.
//
// It fails with ErrDiscountUnsettled when the attendee's registration here is
// the person's own, for this event, and waits on a discount that is not
// settled, so Cvent's Accepted is not reported as a registration yet.
//
// It fails with ErrNotMadeHere when the attendee was never recorded here, or
// its newest registration is another person's, another event's or not
// confirmed (still pending, rejected or cancelled), and with a *StateError
// when the store cannot be read. A registration made in Cvent and linked to
// the person is returned too; its Origin says it is cancelled in Cvent.
func (r *Registrar) MadeHere(ctx context.Context, principal, eventUID, attendeeID string) (*attempts.Attempt, error) {
	a, err := r.store.ByAttendee(ctx, attendeeID)
	if errors.Is(err, attempts.ErrNotFound) {
		return nil, ErrNotMadeHere
	}
	if err != nil {
		return nil, &StateError{Err: err}
	}
	// A stored registration always has a principal, so an empty one matches
	// none; a blank attendee ID is never indexed.
	if a.Principal != principal || !r.sameEvent(a.EventUID, eventUID) {
		return nil, ErrNotMadeHere
	}
	if a.State != attempts.StateConfirmed {
		if a.Progress.Discount.Step != "" &&
			(a.State == attempts.StateAwaitingConfirmation || a.State == attempts.StateFailedNeedsAttention) {
			return nil, ErrDiscountUnsettled
		}
		return nil, ErrNotMadeHere
	}
	return a, nil
}

// sameEvent reports whether two event keys are the same event: the same key,
// or two keys of one Cvent event, such as an event's slug and its LFX event ID
// (alias_of). A registration is recorded under the key it was made with.
func (r *Registrar) sameEvent(a, b string) bool {
	if a == b {
		return true
	}
	idA, okA := r.tickets.events.CventEventID(a)
	idB, okB := r.tickets.events.CventEventID(b)
	return okA && okB && strings.EqualFold(idA, idB)
}

// UnsettledOnly is the Registrar as a MadeHere for a deployment where native
// registration is off: it says only whether a registration waits on an
// unsettled discount (ErrDiscountUnsettled), so recovery-only mode never has
// Cvent's full-price Accepted shown as confirmed, and gives no UID or
// cancellation for any other registration.
func (r *Registrar) UnsettledOnly() UnsettledOnly { return UnsettledOnly{r} }

// UnsettledOnly is the result of Registrar.UnsettledOnly.
type UnsettledOnly struct{ r *Registrar }

// MadeHere fails with ErrDiscountUnsettled for a registration that waits on a
// discount, and with ErrNotMadeHere for anything else.
func (u UnsettledOnly) MadeHere(ctx context.Context, principal, eventUID, attendeeID string) (*attempts.Attempt, error) {
	_, err := u.r.MadeHere(ctx, principal, eventUID, attendeeID)
	switch {
	case err == nil, errors.Is(err, ErrNotMadeHere):
		return nil, ErrNotMadeHere
	}
	// An unsettled discount, or a store failure the reader logs.
	return nil, err
}
