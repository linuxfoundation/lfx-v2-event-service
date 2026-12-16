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

// ErrCancelUnconfirmed means Cvent could not show the registration to
// cancel: its attendee was not found, or the read lacked its event or
// contact. Nothing was sent; cancelling again reads it first.
var ErrCancelUnconfirmed = errors.New("cancellation not confirmed by Cvent")

// Cancel cancels the person's confirmed registration (#14). Cvent is always
// read first: an attendee already cancelled there, or moved to another
// contact, is recorded cancelled without a write. The cancellation is then
// claimed, so it is sent once: by one request, and not again during the
// minute-by-minute read-back, when the attempt is returned as it is. After
// that, a cancellation Cvent still does not show is sent again on request:
// the first did not take, and Cvent treats a repeat as the same one. Cvent sends whatever
// cancellation email the event is set up to send. Cvent shows a
// cancellation only seconds after accepting it, so a cancellation it
// accepted, or whose outcome is unknown, is read back within the request
// (confirmCancelInRequest), as a new registration is; one Cvent has not
// shown by then is read back by reconciliation every minute for 10
// minutes, then daily, and the registration stays confirmed until then. Recording it cancelled releases the reservation and publishes
// the cancellation to the person's index.
//
// It returns the attempt: cancelled, or confirmed with its cancellation
// pending. It fails with attempts.ErrNotFound, ErrNotOwner, *CancelError,
// ErrCancelUnconfirmed, attempts.ErrEditInProgress while an answer edit is
// in flight, a *StateError, or a Cvent error when Cvent could not
// be read, nothing having been sent.
func (r *Registrar) Cancel(ctx context.Context, principal, uid string) (*attempts.Attempt, error) {
	a, sent, err := r.cancel(ctx, principal, uid)
	if err != nil || !sent {
		return a, err
	}
	return r.confirmCancelInRequest(ctx, a), nil
}

// cancel is Cancel up to sending the cancellation: sent reports that Cvent
// accepted it or did not answer, so it is read back.
func (r *Registrar) cancel(ctx context.Context, principal, uid string) (a *attempts.Attempt, sent bool, err error) {
	a, err = r.Status(ctx, principal, uid)
	if err != nil {
		return nil, false, err
	}
	switch {
	case a.State == attempts.StateCancelled:
		return a, false, nil
	case a.Origin == attempts.OriginCvent:
		return nil, false, &CancelError{Code: CodeCancelInCvent, EventUID: a.EventUID}
	case a.State != attempts.StateConfirmed || a.AttendeeID == "":
		return nil, false, &CancelError{Code: CodeNotCancellable, EventUID: a.EventUID}
	}
	eventID, ok := r.tickets.events.CventEventID(a.EventUID)
	if !ok {
		// Its event is no longer configured here.
		return nil, false, &CancelError{Code: CodeCancelInCvent, EventUID: a.EventUID}
	}
	ctx, done := r.metrics.measure(ctx, opCancel)
	defer done()
	logger := slog.With("registration_uid", a.UID, "event_uid", a.EventUID)

	at, err := r.cvent.GetAttendee(ctx, a.AttendeeID)
	if notFound(err) {
		// A confirmed attendee is never assumed gone: nothing is recorded.
		logger.WarnContext(ctx, "cancellation not sent: confirmed attendee not found in Cvent")
		return nil, false, ErrCancelUnconfirmed
	}
	if err != nil {
		return nil, false, err
	}
	if !cvent.SameID(at.EventID, eventID) {
		logger.WarnContext(ctx, "cancellation not sent: Cvent did not show the attendee's event")
		return nil, false, ErrCancelUnconfirmed
	}
	if gone, reason := noLongerTheirs(a, at); gone {
		a, err = r.recordCancelled(ctx, logger, a, reason)
		return a, false, err
	}
	if at.ContactID == "" {
		// The registration cannot be shown to be still the person's.
		logger.WarnContext(ctx, "cancellation not sent: Cvent did not show the attendee's contact")
		return nil, false, ErrCancelUnconfirmed
	}
	if r.store.CancelPending(a) {
		// Sent already, and being read back: nothing is rechecked or sent.
		return a, false, nil
	}
	if !strings.EqualFold(at.Status, acceptedStatus) {
		logger.WarnContext(ctx, "cancellation not sent: attendee is not accepted in Cvent", "cvent_status", at.Status)
		return nil, false, &CancelError{Code: CodeCancelInCvent, EventUID: a.EventUID}
	}
	if charged, err := r.charged(ctx, eventID, at.ID); err != nil {
		return nil, false, err
	} else if charged {
		// Only Cvent refunds.
		logger.WarnContext(ctx, "cancellation not sent: the registration is charged in Cvent")
		return nil, false, &CancelError{Code: CodeCancelInCvent, EventUID: a.EventUID}
	}
	claimed, ok, err := r.store.ClaimCancel(ctx, a.UID)
	switch {
	case errors.Is(err, attempts.ErrInvalidTransition):
		// Settled meanwhile, as by a cancellation read back.
		if got, gerr := r.store.Get(ctx, a.UID); gerr == nil && got.State == attempts.StateCancelled {
			return got, false, nil
		}
		return nil, false, &CancelError{Code: CodeNotCancellable, EventUID: a.EventUID}
	case errors.Is(err, attempts.ErrEditInProgress):
		// An edit in flight sends the attendee as Accepted: the
		// cancellation waits for it to end.
		return nil, false, err
	case err != nil:
		return nil, false, &StateError{Err: err}
	case !ok:
		// Sent already, and still read back every minute: not sent again yet.
		return claimed, false, nil
	}
	err = r.cvent.CancelAttendee(ctx, cvent.Cancellation{
		AttendeeID: a.AttendeeID, EventID: eventID, ContactID: at.ContactID,
		AdmissionItemID: either(at.AdmissionItemID, a.AdmissionItemID),
	})
	var e *cvent.Error
	switch {
	case err == nil:
		logger.InfoContext(ctx, "cancellation sent to Cvent; reading it back")
		return claimed, true, nil
	case errors.As(err, &e) && e.Reason == cvent.ReasonOutcomeUnknown:
		logger.WarnContext(ctx, "cancellation outcome unknown; reading it back")
		return claimed, true, nil
	case refused(err):
		r.releaseCancel(ctx, logger, a.UID)
		logger.ErrorContext(ctx, "cancellation refused by Cvent; the person is sent to Cvent", deniedAttrs(err)...)
		return nil, false, &CancelError{Code: CodeCancelInCvent, EventUID: a.EventUID}
	default:
		// Not sent: an outage, or the request was refused before Cvent.
		r.releaseCancel(ctx, logger, a.UID)
		logger.WarnContext(ctx, "cancellation not sent", log.ErrKey, err)
		return nil, false, err
	}
}

// refused reports whether Cvent refused a write for good.
func refused(err error) bool {
	var e *cvent.Error
	if !errors.As(err, &e) {
		return false
	}
	switch e.Reason {
	case cvent.ReasonRejected, cvent.ReasonItemRejected, cvent.ReasonNotFound, cvent.ReasonInvalidInput, cvent.ReasonForbidden:
		return true
	}
	return false
}

func (r *Registrar) releaseCancel(ctx context.Context, logger *slog.Logger, uid string) {
	if err := r.store.ReleaseCancel(context.WithoutCancel(ctx), uid); err != nil {
		logger.WarnContext(ctx, "cancellation claim not withdrawn; it is read back", log.ErrKey, err)
	}
}

// charged reports whether an open order of the attendee shows an amount
// ordered, paid or due.
func (r *Registrar) charged(ctx context.Context, eventID, attendeeID string) (bool, error) {
	orders, err := r.cvent.ListOrdersForAttendee(ctx, eventID, attendeeID)
	if badResponse(err) {
		// Amounts that cannot be read are not taken as zero.
		return true, nil
	}
	if err != nil {
		return false, err
	}
	for _, o := range orders {
		if !o.Cancelled && (o.AmountDue != 0 || o.AmountOrdered != 0 || o.AmountPaid != 0) {
			return true, nil
		}
	}
	return false, nil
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
