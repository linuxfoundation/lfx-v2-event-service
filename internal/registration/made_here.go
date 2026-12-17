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

// MadeHere returns the person's confirmed registration for the event that
// recorded the Cvent attendee, so the reader of their accepted registration
// can be given its UID, to cancel or edit it. It reads the state store only,
// never Cvent: the attendee comes from the Cvent read already made.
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
	if a.Principal != principal || !r.sameEvent(a.EventUID, eventUID) || a.State != attempts.StateConfirmed {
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
