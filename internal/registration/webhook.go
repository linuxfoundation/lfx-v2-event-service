// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"
	"unicode"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/webhook"
)

// Outcomes of the Cvent webhook work HandleWebhook does.
const (
	// WebhookReconciled is an attendee an LFX attempt recorded: its
	// registration was compared with Cvent at once.
	WebhookReconciled = "reconciled"
	// WebhookSkipped is an attendee an LFX attempt recorded whose state
	// reconciliation does not look at, such as cancelled, a check-in of a
	// confirmed registration, or a settled registration of an event no
	// longer configured: Cvent is not read.
	WebhookSkipped = "skipped"
	// WebhookExternal is an attendee of a configured event that no LFX
	// attempt recorded and that is not linked: its contact carries no LFID,
	// it is not accepted, or the message is a check-in. It may also be the
	// attendee of an attempt yet to record it, which scheduled reconciliation
	// settles.
	WebhookExternal = "external"
	// WebhookEventNotConfigured is an attendee of a Cvent event no LFX event
	// is configured with.
	WebhookEventNotConfigured = "event_not_configured"
	// WebhookLinked is a registration made in Cvent, accepted, whose contact
	// carries an LFID: it was linked to that person (#13).
	WebhookLinked = "linked"
	// WebhookDuplicate is a registration made in Cvent for a person who
	// already holds a registration for the event here: it is not linked.
	WebhookDuplicate = "duplicate"
)

// attendanceOnly are the message types that record attendance, which does
// not change a confirmed registration. Event day brings one per check-in.
var attendanceOnly = map[string]bool{
	"InviteeOrGuestMarkedAsParticipant":   true,
	"InviteeOrGuestUnmarkedAsParticipant": true,
}

// ErrQuotaPaused means background Cvent reads wait for the daily quota to
// reset; the work is retried later.
var ErrQuotaPaused = errors.New("cvent daily quota exhausted; background reads paused")

// HandleWebhook does the work of one queued Cvent webhook entry (#11). Cvent
// says only that something changed for an attendee, so the entry is a prompt,
// not a fact: an attendee an LFX attempt recorded has its registration read
// back from Cvent at once, as scheduled reconciliation would, never written.
// Entries can arrive twice or out of order; each read finds Cvent's current
// state. An error means the work should be retried.
func (r *Registrar) HandleWebhook(ctx context.Context, item webhook.Item) (string, error) {
	a, err := r.store.ByAttendee(ctx, item.AttendeeID)
	switch {
	case errors.Is(err, attempts.ErrNotFound):
		return r.handleExternal(ctx, item)
	case err != nil:
		return "", err
	}
	if a.State == attempts.StateCancelled {
		if attendanceOnly[item.Type] || item.Type == cancelledMessage {
			return WebhookSkipped, nil
		}
		// Perhaps reinstated in Cvent, or moved to another person's contact:
		// it is linked as a registration made in Cvent if it can be.
		return r.handleExternal(ctx, item)
	}
	if a.State == attempts.StateConfirmed && attendanceOnly[item.Type] {
		// Check-in changes no registration: no Cvent read is spent on it.
		return WebhookSkipped, nil
	}
	outcome, err := r.reconcileNow(ctx, a, opWebhookPass, nil)
	if err != nil || outcome != WebhookReconciled || item.Type == cancelledMessage {
		return outcome, err
	}
	// A pass that released the registration, as on a substitution or a
	// corrected sourceId, links the attendee to the person now on its
	// contact: Cvent may send no other message for it.
	after, err := r.store.ByAttendee(ctx, item.AttendeeID)
	switch {
	case errors.Is(err, attempts.ErrNotFound), err == nil && after.State == attempts.StateCancelled:
		return r.handleExternal(ctx, item)
	case err != nil:
		// Retried: the pass is run again, then the link.
		return "", err
	}
	return outcome, nil
}

// reconcileNow runs a reconciliation pass over the attempt at once, its
// Cvent calls counted under op. With only, the pass reads Cvent only while
// the attempt, as claimed, is in a state only accepts: one another pass
// settled meanwhile is released without a read.
func (r *Registrar) reconcileNow(ctx context.Context, a *attempts.Attempt, op string,
	only func(attempts.State) bool) (string, error) {
	if r.paused() {
		return "", ErrQuotaPaused
	}
	ctx, done := r.metrics.measure(ctx, op)
	ctx, cancel := context.WithTimeout(ctx, reconcilePassTimeout)
	defer cancel()
	p, ok, err := r.store.ClaimReconciliationNow(ctx, a.UID)
	if err != nil {
		return "", err
	}
	if !ok {
		return WebhookSkipped, nil
	}
	if only != nil && !only(p.Attempt.State) {
		endPass(ctx, p)
		return WebhookSkipped, nil
	}
	defer done()
	looked, err := r.runPass(ctx, p, true)
	if err != nil {
		r.quotaExhausted(ctx, err)
		return "", err
	}
	if !looked {
		return WebhookSkipped, nil
	}
	return WebhookReconciled, nil
}

// handleExternal links an attendee no LFX attempt recorded, made in Cvent,
// to the person whose LFID its contact carries (#13): the contact's sourceId,
// the identity this service trusts for Cvent contacts. An email match alone
// is never trusted. It reads the attendee and its contact, never writes to
// Cvent, and links only an accepted registration with a confirmation
// number. A guest, registered by another attendee, is never linked, even
// when its contact carries an LFID. Its cancellation and later changes are
// found as for any confirmed registration. A check-in or a cancellation
// spends no Cvent read: neither can be linked. A registration whose
// webhooks were missed is found by the daily sync, which links it here too
// (SyncCventRegistrations).
func (r *Registrar) handleExternal(ctx context.Context, item webhook.Item) (string, error) {
	if !r.tickets.events.HasCventEvent(item.EventID) {
		return WebhookEventNotConfigured, nil
	}
	eventUID, ok := r.tickets.events.EventForCvent(item.EventID)
	if !ok || attendanceOnly[item.Type] || item.Type == cancelledMessage {
		return WebhookExternal, nil
	}
	if r.paused() {
		return "", ErrQuotaPaused
	}
	ctx, done := r.metrics.measure(ctx, opWebhookLink)
	defer done()
	outcome, err := r.link(ctx, item, eventUID)
	if err != nil {
		r.quotaExhausted(ctx, err)
	}
	return outcome, err
}

func (r *Registrar) link(ctx context.Context, item webhook.Item, eventUID string) (string, error) {
	logger := slog.With("event_uid", eventUID)
	seen, err := r.store.SeenAttendee(ctx, item.AttendeeID)
	if err != nil {
		return "", err
	}
	at, err := r.cvent.GetAttendee(ctx, item.AttendeeID)
	if notFound(err) {
		return r.notReadable(item)
	}
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(at.EventID, item.EventID) || !strings.EqualFold(at.Status, acceptedStatus) ||
		at.ConfirmationNumber == "" || at.ContactID == "" || at.Guest {
		return WebhookExternal, nil
	}
	contact, err := r.cvent.GetContact(ctx, at.ContactID)
	if notFound(err) {
		return r.notReadable(item)
	}
	if err != nil {
		return "", err
	}
	if !isLFID(contact.SourceID) {
		return WebhookExternal, nil
	}
	a, recorded, err := r.store.RecordExternal(ctx, attempts.External{
		Principal: contact.SourceID, EventUID: eventUID, AttendeeID: item.AttendeeID, ContactID: at.ContactID,
		AdmissionItemID: at.AdmissionItemID, ConfirmationNumber: at.ConfirmationNumber,
	}, seen)
	if errors.Is(err, attempts.ErrStaleRead) {
		// Changed here since Cvent was read: retried with fresh reads.
		return "", err
	}
	if errors.Is(err, attempts.ErrLinkedElsewhere) {
		logger.InfoContext(ctx, "registration made in Cvent not linked: it is linked to another person "+
			"until reconciliation finds it no longer theirs")
		return WebhookExternal, nil
	}
	if errors.Is(err, attempts.ErrAttendeePending) {
		logger.InfoContext(ctx, "registration made in Cvent not linked yet: an attempt on its contact has yet to record its attendee")
		return WebhookExternal, nil
	}
	if errors.Is(err, attempts.ErrReservationHeld) {
		logger.WarnContext(ctx, "registration made in Cvent not linked: the person already holds one for the event")
		return WebhookDuplicate, nil
	}
	if err != nil {
		return "", err
	}
	if recorded {
		logger.InfoContext(ctx, "registration made in Cvent linked", "registration_uid", a.UID)
	}
	return WebhookLinked, nil
}

// linkNotFoundGrace is how long after a webhook arrived an attendee or
// contact Cvent cannot find is looked for again: one just created may not be
// readable yet.
const linkNotFoundGrace = 15 * time.Minute

// errNotReadableYet retries the link of an attendee or contact Cvent does
// not show yet.
var errNotReadableYet = errors.New("cvent does not show the attendee or its contact yet")

// notReadable retries a link Cvent could not read yet while the webhook is
// recent, with the queue's backoff; after that the attendee is external.
func (r *Registrar) notReadable(item webhook.Item) (string, error) {
	if !item.ReceivedAt.IsZero() && time.Since(item.ReceivedAt) < linkNotFoundGrace {
		return "", errNotReadableYet
	}
	return WebhookExternal, nil
}

// isLFID reports whether a contact's sourceId can be an LFID username. It
// is compared exactly, as when a contact is reused (Dec 2 amendment to
// lfx-self-serve#6524). The characters OpenFGA gives a meaning to in a user
// (a wildcard, a type or a relation) are refused, since the LFID becomes the
// registration's owner there.
func isLFID(sourceID string) bool {
	return sourceID != "" && len(sourceID) <= maxLFIDLength && !strings.ContainsAny(sourceID, "*:#") &&
		!strings.ContainsFunc(sourceID, func(r rune) bool { return r <= ' ' || r == 0x7f || unicode.IsSpace(r) })
}

// cancelledMessage is the webhook message of a cancelled attendee.
const cancelledMessage = "InviteeOrGuestCancelled"

// maxLFIDLength bounds a sourceId taken as an LFID.
const maxLFIDLength = 255

func notFound(err error) bool {
	var e *cvent.Error
	return errors.As(err, &e) && e.Reason == cvent.ReasonNotFound
}
