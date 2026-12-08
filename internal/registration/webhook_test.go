// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/webhook"
)

// item is a queued webhook entry as the receiver writes it: lower-case IDs.
func item(typ, attendeeID string) webhook.Item {
	return webhook.Item{Type: typ, MessageID: "61b429dc-5a38-4837-b165-f804fa53feb5",
		AttendeeID: strings.ToLower(attendeeID), EventID: strings.ToLower(cventEventID)}
}

func (h *harness) webhook(t *testing.T, typ string) string {
	t.Helper()
	outcome, err := h.r.HandleWebhook(context.Background(), item(typ, attendee))
	require.NoError(t, err)
	return outcome
}

func TestAWebhookConfirmsAnLFXRegistrationAtOnce(t *testing.T) {
	h := newHarness(t)
	a := h.register(t, "key-1")
	h.inCvent(nil)

	assert.Equal(t, WebhookReconciled, h.webhook(t, "InviteeOrGuestAccepted"))

	got := h.attempt(t, a.UID)
	assert.Equal(t, attempts.StateConfirmed, got.State, "without waiting for the backoff")
	assert.Equal(t, confirmation, got.ConfirmationNumber)
	assert.Equal(t, 1, h.writer.creates(), "a webhook never writes to Cvent")
}

func TestAWebhookThatCannotSettleARegistrationCountsNoMiss(t *testing.T) {
	h := newHarness(t)
	a := h.register(t, "key-1")

	for range ReconcileEscalateAfter + 1 {
		assert.Equal(t, WebhookReconciled, h.webhook(t, "InviteeOrGuestModified"))
	}

	got := h.attempt(t, a.UID)
	assert.Equal(t, attempts.StateAwaitingConfirmation, got.State, "Cvent cannot find it yet")
	assert.Zero(t, got.Progress.Misses, "webhooks add looks; they never hasten escalation")
	assert.Zero(t, got.Progress.ReconcileCount, "nor move the schedule's backoff")
}

func TestACancellationInCventIsRecordedFromItsWebhook(t *testing.T) {
	h := newHarness(t)
	a := h.register(t, "key-1")
	h.inCvent(nil)
	h.webhook(t, "InviteeOrGuestAccepted")
	h.inCvent(func(at *cvent.Attendee) { at.Status = "Cancelled" })

	assert.Equal(t, WebhookReconciled, h.webhook(t, "InviteeOrGuestCancelled"))

	assert.Equal(t, attempts.StateCancelled, h.attempt(t, a.UID).State)
	assert.Equal(t, WebhookSkipped, h.webhook(t, "InviteeOrGuestCancelled"), "a repeat finds nothing to look at")
}

func TestWebhooksInAnyOrderEndInCventsCurrentState(t *testing.T) {
	for name, order := range map[string][]string{
		"in order":     {"InviteeOrGuestAccepted", "InviteeOrGuestCancelled"},
		"out of order": {"InviteeOrGuestCancelled", "InviteeOrGuestAccepted"},
		"repeated":     {"InviteeOrGuestCancelled", "InviteeOrGuestAccepted", "InviteeOrGuestCancelled"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			a := h.register(t, "key-1")
			// Accepted, then cancelled before either webhook was worked.
			h.inCvent(func(at *cvent.Attendee) { at.Status = "Cancelled" })

			for _, typ := range order {
				h.webhook(t, typ)
			}

			got := h.attempt(t, a.UID)
			assert.Equal(t, attempts.StateFailedNeedsAttention, got.State)
			assert.Equal(t, CodeAttendeeCancelled, got.ErrorCode, "cancelled before it was confirmed")
		})
	}
}

func TestACheckInOfAConfirmedRegistrationReadsNothingFromCvent(t *testing.T) {
	h := newHarness(t)
	a := h.register(t, "key-1")
	h.inCvent(nil)
	assert.Equal(t, WebhookReconciled, h.webhook(t, "InviteeOrGuestMarkedAsParticipant"), "it may confirm")
	require.Equal(t, attempts.StateConfirmed, h.attempt(t, a.UID).State)
	calls := h.writer.calls.Load()

	for _, typ := range []string{"InviteeOrGuestMarkedAsParticipant", "InviteeOrGuestUnmarkedAsParticipant"} {
		assert.Equal(t, WebhookSkipped, h.webhook(t, typ), typ)
	}
	assert.Equal(t, calls, h.writer.calls.Load())
	assert.Equal(t, WebhookReconciled, h.webhook(t, "InviteeOrGuestModified"))
}

func TestAWebhookForAnotherAttendeeReadsNothingFromCvent(t *testing.T) {
	h := newHarness(t)
	h.register(t, "key-1")
	calls := h.writer.calls.Load()
	stranger := "1a2b3c4d-5e6f-4a8b-9c0d-1e2f3a4b5c6d"

	outcome, err := h.r.HandleWebhook(context.Background(), item("InviteeOrGuestAccepted", stranger))
	require.NoError(t, err)
	assert.Equal(t, WebhookExternal, outcome, "registered in Cvent directly")

	other := item("InviteeOrGuestAccepted", stranger)
	other.EventID = "e2e2e2e2-0000-4000-8000-000000000002"
	outcome, err = h.r.HandleWebhook(context.Background(), other)
	require.NoError(t, err)
	assert.Equal(t, WebhookEventNotConfigured, outcome)

	assert.Equal(t, calls, h.writer.calls.Load())
}

func TestAWebhookWaitsForTheQuotaAndForAPassInFlight(t *testing.T) {
	h := newHarness(t)
	a := h.register(t, "key-1")
	h.inCvent(nil)
	ctx := context.Background()

	h.r.quota.Pause(ctx, time.Now().Add(time.Hour))
	calls := h.writer.calls.Load()
	_, err := h.r.HandleWebhook(ctx, item("InviteeOrGuestAccepted", attendee))
	require.ErrorIs(t, err, ErrQuotaPaused, "retried later")
	assert.Equal(t, calls, h.writer.calls.Load())

	h.r.quota = &cvent.LocalQuotaGate{}
	p, ok, err := h.store.ClaimReconciliationNow(ctx, a.UID)
	require.NoError(t, err)
	require.True(t, ok)
	_, err = h.r.HandleWebhook(ctx, item("InviteeOrGuestAccepted", attendee))
	require.ErrorIs(t, err, attempts.ErrPassInFlight, "retried once the pass ends")

	p.End(ctx)
	assert.Equal(t, WebhookReconciled, h.webhook(t, "InviteeOrGuestAccepted"))
	assert.Equal(t, attempts.StateConfirmed, h.attempt(t, a.UID).State)
}

func TestAWebhookThatHitsTheQuotaPausesBackgroundReads(t *testing.T) {
	h := newHarness(t)
	h.register(t, "key-1")
	h.writer.readErr = &cvent.Error{Reason: cvent.ReasonQuotaExhausted, Status: 429}

	_, err := h.r.HandleWebhook(context.Background(), item("InviteeOrGuestAccepted", attendee))

	require.Error(t, err)
	assert.True(t, h.r.paused())
}

func TestAWebhookForARegistrationOfAnEventNoLongerConfiguredReadsNothing(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	req := attempts.Request{Principal: lfid, EventUID: "removed-event", IdempotencyKey: "key-1",
		RegistrationTypeID: attendeeType, AdmissionItemID: itemID, FormRevision: "rev-1"}
	c, err := h.store.Claim(ctx, req)
	require.NoError(t, err)
	_, err = h.store.RecordContact(ctx, c.Attempt.UID, c.LeaseToken, contactID)
	require.NoError(t, err)
	_, err = h.store.MarkCreating(ctx, c.Attempt.UID, c.LeaseToken)
	require.NoError(t, err)
	_, err = h.store.MarkAwaiting(ctx, c.Attempt.UID, attendee)
	require.NoError(t, err)
	_, err = h.store.Confirm(ctx, c.Attempt.UID, confirmation)
	require.NoError(t, err)
	calls := h.writer.calls.Load()

	assert.Equal(t, WebhookSkipped, h.webhook(t, "InviteeOrGuestCancelled"), "Cvent was not read")
	assert.Equal(t, calls, h.writer.calls.Load())
}
