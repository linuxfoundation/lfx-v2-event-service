// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"errors"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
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
	// attempt recorded: registered in Cvent directly or by another
	// integration (#13), or by an attempt yet to record its attendee, which
	// scheduled reconciliation settles.
	WebhookExternal = "external"
	// WebhookEventNotConfigured is an attendee of a Cvent event no LFX event
	// is configured with.
	WebhookEventNotConfigured = "event_not_configured"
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
		if r.tickets.events.HasCventEvent(item.EventID) {
			return WebhookExternal, nil
		}
		return WebhookEventNotConfigured, nil
	case err != nil:
		return "", err
	}
	if a.State == attempts.StateConfirmed && attendanceOnly[item.Type] {
		// Check-in changes no registration: no Cvent read is spent on it.
		return WebhookSkipped, nil
	}
	if r.paused() {
		return "", ErrQuotaPaused
	}
	ctx, done := r.metrics.measure(ctx, opWebhookPass)
	ctx, cancel := context.WithTimeout(ctx, reconcilePassTimeout)
	defer cancel()
	p, ok, err := r.store.ClaimReconciliationNow(ctx, a.UID)
	if err != nil {
		return "", err
	}
	if !ok {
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
