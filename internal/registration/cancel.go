// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// Reasons a registration cannot be cancelled here (#14).
const (
	// CodeNotCancellable is a registration that is not confirmed: there is
	// nothing to cancel yet, or it never registered the person.
	CodeNotCancellable = "not_cancellable"
	// CodeCancelInCvent is a registration made in Cvent and linked to the
	// person (#13), which may have been paid for, which only Cvent can
	// refund, or one of an event no longer configured here: it is cancelled
	// in Cvent.
	CodeCancelInCvent = "cancel_in_cvent"
)

// CancelError means the registration cannot be cancelled here; Code says why.
type CancelError struct {
	Code string
	// EventUID is the registration's event.
	EventUID string
}

func (e *CancelError) Error() string { return "registration not cancellable: " + e.Code }

// ErrCancelUnconfirmed means the cancellation may not have reached Cvent:
// it was not accepted, or its outcome is unknown, and the attendee read back
// is still registered. Cancelling again reads the attendee first.
var ErrCancelUnconfirmed = errors.New("cancellation not confirmed by Cvent")

// Cancel cancels the person's confirmed registration (#14). Cvent is always
// read first, so a cancellation is never sent again without looking: an
// attendee already cancelled there, or moved to another contact, is recorded
// cancelled without a write. Otherwise the attendee is cancelled in Cvent,
// which sends whatever cancellation email the event is set up to send. Cvent
// shows a cancellation only seconds after accepting it, so a cancellation it
// accepted is recorded as sent and read back by reconciliation every minute
// for 10 minutes, then daily; the registration stays confirmed until then.
// Recording it cancelled releases the reservation and publishes the
// cancellation to the person's index.
//
// It returns the attempt: cancelled, or confirmed with its cancellation
// pending. It fails with attempts.ErrNotFound, ErrNotOwner, *CancelError,
// ErrCancelUnconfirmed, a *StateError, or a Cvent error when Cvent could not
// be read, nothing having been written.
func (r *Registrar) Cancel(ctx context.Context, principal, uid string) (*attempts.Attempt, error) {
	a, err := r.Status(ctx, principal, uid)
	if err != nil {
		return nil, err
	}
	switch {
	case a.State == attempts.StateCancelled:
		return a, nil
	case a.Origin == attempts.OriginCvent:
		return nil, &CancelError{Code: CodeCancelInCvent, EventUID: a.EventUID}
	case a.State != attempts.StateConfirmed || a.AttendeeID == "":
		return nil, &CancelError{Code: CodeNotCancellable, EventUID: a.EventUID}
	}
	eventID, ok := r.tickets.events.CventEventID(a.EventUID)
	if !ok {
		// Its event is no longer configured here.
		return nil, &CancelError{Code: CodeCancelInCvent, EventUID: a.EventUID}
	}
	ctx, done := r.metrics.measure(ctx, opCancel)
	defer done()
	logger := slog.With("registration_uid", a.UID, "event_uid", a.EventUID)

	at, err := r.cvent.GetAttendee(ctx, a.AttendeeID)
	if notFound(err) {
		// A confirmed attendee is never assumed gone: nothing is recorded.
		logger.WarnContext(ctx, "cancellation not sent: confirmed attendee not found in Cvent")
		return nil, ErrCancelUnconfirmed
	}
	if err != nil {
		return nil, err
	}
	if gone, reason := noLongerTheirs(a, at); gone {
		return r.recordCancelled(ctx, logger, a, reason)
	}
	if !strings.EqualFold(at.Status, acceptedStatus) {
		logger.WarnContext(ctx, "cancellation not sent: attendee is not accepted in Cvent", "cvent_status", at.Status)
		return nil, ErrCancelUnconfirmed
	}
	err = r.cvent.CancelAttendee(ctx, cvent.Cancellation{
		AttendeeID: a.AttendeeID, EventID: eventID,
		ContactID: either(at.ContactID, a.ContactID), AdmissionItemID: either(at.AdmissionItemID, a.AdmissionItemID),
	})
	var e *cvent.Error
	switch {
	case err == nil, errors.As(err, &e) && e.Reason == cvent.ReasonOutcomeUnknown:
		// Accepted, or perhaps: reconciliation reads it back.
		sent, serr := r.store.RecordCancelSent(context.WithoutCancel(ctx), a.UID)
		if serr != nil {
			logger.ErrorContext(ctx, "cancellation sent to Cvent but not recorded; the daily check reads it back",
				log.ErrKey, serr)
			return nil, &StateError{Err: serr}
		}
		if err != nil {
			logger.WarnContext(ctx, "cancellation outcome unknown; reading it back")
			return nil, ErrCancelUnconfirmed
		}
		logger.InfoContext(ctx, "cancellation sent to Cvent; reading it back")
		return sent, nil
	default:
		logger.WarnContext(ctx, "cancellation refused by Cvent", log.ErrKey, err)
		return nil, err
	}
}

// noLongerTheirs reports whether the attendee read back is no longer the
// person's registration: cancelled in Cvent, or moved to another contact.
func noLongerTheirs(a *attempts.Attempt, at *cvent.Attendee) (bool, string) {
	switch {
	case strings.EqualFold(at.Status, cancelledStatus):
		return true, "registration cancelled in Cvent"
	case a.ContactID != "" && at.ContactID != "" && !cvent.SameID(at.ContactID, a.ContactID):
		return true, "registration moved to another Cvent contact"
	}
	return false, ""
}

// either returns read, or recorded when Cvent did not return it.
func either(read, recorded string) string {
	if read != "" {
		return read
	}
	return recorded
}

func (r *Registrar) recordCancelled(ctx context.Context, logger *slog.Logger, a *attempts.Attempt, reason string) (*attempts.Attempt, error) {
	got, err := r.store.MarkCancelled(context.WithoutCancel(ctx), a.UID)
	if err != nil {
		return nil, &StateError{Err: err}
	}
	logger.InfoContext(ctx, reason)
	return got, nil
}
