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
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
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

func TestAWebhookForAnotherAttendeeIsLookedAtOnlyForAConfiguredEvent(t *testing.T) {
	h := newHarness(t)
	h.register(t, "key-1")
	stranger := "1a2b3c4d-5e6f-4a8b-9c0d-1e2f3a4b5c6d"

	calls := h.writer.calls.Load()
	other := item("InviteeOrGuestAccepted", stranger)
	other.EventID = "e2e2e2e2-0000-4000-8000-000000000002"
	outcome, err := h.r.HandleWebhook(context.Background(), other)
	require.NoError(t, err)
	assert.Equal(t, WebhookEventNotConfigured, outcome)
	assert.Equal(t, calls, h.writer.calls.Load(), "Cvent is not read")

	outcome, err = h.r.HandleWebhook(context.Background(), item("InviteeOrGuestAccepted", stranger))
	require.NoError(t, err)
	assert.Equal(t, WebhookExternal, outcome, "registered in Cvent directly, not linkable")
	assert.Equal(t, calls+1, h.writer.calls.Load(), "its attendee is read to link it")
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

const (
	madeInCvent = "e7e7e7e7-0000-4000-8000-000000000007"
	cventOnly   = "c7c7c7c7-0000-4000-8000-000000000007"
	someoneElse = "asmith"
)

// madeInCventFor records in the fake Cvent an accepted registration made
// there, on a contact carrying sourceID.
func (h *harness) madeInCventFor(sourceID string, change func(*cvent.Attendee)) {
	h.inCvent(func(a *cvent.Attendee) {
		a.ID, a.ContactID, a.ReferenceID, a.AdmissionItemID = madeInCvent, cventOnly, "", itemID
		if change != nil {
			change(a)
		}
	})
	h.writer.mu.Lock()
	defer h.writer.mu.Unlock()
	h.writer.contacts = append(h.writer.contacts, cvent.Contact{ID: cventOnly, Email: email, SourceID: sourceID})
}

func (h *harness) external(t *testing.T, typ string) string {
	t.Helper()
	outcome, err := h.r.HandleWebhook(context.Background(), item(typ, madeInCvent))
	require.NoError(t, err)
	return outcome
}

func TestARegistrationMadeInCventIsLinkedToTheLFIDOnItsContact(t *testing.T) {
	h := newHarness(t)
	h.madeInCventFor(someoneElse, nil)
	calls := h.writer.calls.Load()

	assert.Equal(t, WebhookLinked, h.external(t, "InviteeOrGuestAccepted"))

	assert.Equal(t, calls+2, h.writer.calls.Load(), "the attendee and its contact are read")
	assert.Equal(t, 0, h.writer.creates(), "nothing is written to Cvent")
	a, err := h.store.ByAttendee(context.Background(), madeInCvent)
	require.NoError(t, err)
	assert.Equal(t, attempts.OriginCvent, a.Origin)
	assert.Equal(t, someoneElse, a.Principal, "the person whose LFID the contact carries")
	assert.Equal(t, eventUID, a.EventUID)
	assert.Equal(t, attempts.StateConfirmed, a.State)
	assert.Equal(t, itemID, a.AdmissionItemID)
	assert.Equal(t, confirmation, a.ConfirmationNumber)

	assert.Equal(t, WebhookReconciled, h.external(t, "InviteeOrGuestModified"), "found like any registration")
	h.inCvent(func(at *cvent.Attendee) { at.ID, at.Status = madeInCvent, "Cancelled" })
	assert.Equal(t, WebhookReconciled, h.external(t, "InviteeOrGuestCancelled"))
	assert.Equal(t, attempts.StateCancelled, h.attempt(t, a.UID).State)
}

func TestARegistrationMadeInCventIsNotLinkedWithoutAnLFID(t *testing.T) {
	for name, tc := range map[string]struct {
		sourceID string
		change   func(*cvent.Attendee)
	}{
		"no sourceId, though the email is the person's": {"", nil},
		"a sourceId that is not a username":             {"j doe", nil},
		"a sourceId too long for one":                   {strings.Repeat("j", maxLFIDLength+1), nil},
		"a sourceId with a control character":           {"j\x7fdoe", nil},
		"a sourceId with a non-ASCII space":             {"j\u00a0doe", nil},
		"a sourceId with an FGA wildcard":               {"*", nil},
		"a sourceId naming an FGA type":                 {"user:jdoe", nil},
		"a sourceId naming an FGA relation":             {"team#member", nil},
		"not accepted":                                  {someoneElse, func(a *cvent.Attendee) { a.Status = "Cancelled" }},
		"no confirmation number":                        {someoneElse, func(a *cvent.Attendee) { a.ConfirmationNumber = "" }},
		"for another event":                             {someoneElse, func(a *cvent.Attendee) { a.EventID = "0e0e0e0e-0000-4000-8000-000000000000" }},
		"without a contact":                             {someoneElse, func(a *cvent.Attendee) { a.ContactID = "" }},
		"a guest, though its contact carries an LFID":   {someoneElse, func(a *cvent.Attendee) { a.Guest = true }},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.madeInCventFor(tc.sourceID, tc.change)

			assert.Equal(t, WebhookExternal, h.external(t, "InviteeOrGuestAccepted"))

			_, err := h.store.ByAttendee(context.Background(), madeInCvent)
			assert.ErrorIs(t, err, attempts.ErrNotFound)
		})
	}
}

func TestAnLFIDAtTheLengthLimitIsLinked(t *testing.T) {
	h := newHarness(t)
	h.madeInCventFor(strings.Repeat("j", maxLFIDLength), nil)
	assert.Equal(t, WebhookLinked, h.external(t, "InviteeOrGuestAccepted"))
}

func TestAnAttendeeOrContactCventCannotFindIsNotLinked(t *testing.T) {
	h := newHarness(t)
	assert.Equal(t, WebhookExternal, h.external(t, "InviteeOrGuestAccepted"), "no attendee")

	h.inCvent(func(a *cvent.Attendee) { a.ID, a.ContactID = madeInCvent, cventOnly })
	assert.Equal(t, WebhookExternal, h.external(t, "InviteeOrGuestAccepted"), "no contact")
}

func TestACheckInOfAnUnlinkedAttendeeReadsNothing(t *testing.T) {
	h := newHarness(t)
	h.madeInCventFor(someoneElse, nil)
	calls := h.writer.calls.Load()

	for _, typ := range []string{"InviteeOrGuestMarkedAsParticipant", "InviteeOrGuestUnmarkedAsParticipant"} {
		assert.Equal(t, WebhookExternal, h.external(t, typ), typ)
	}
	assert.Equal(t, calls, h.writer.calls.Load())
}

func TestARegistrationMadeInCventIsNotLinkedToSomeoneAlreadyRegistered(t *testing.T) {
	h := newHarness(t)
	h.register(t, "key-1")
	h.madeInCventFor(lfid, nil)

	assert.Equal(t, WebhookDuplicate, h.external(t, "InviteeOrGuestAccepted"))

	_, err := h.store.ByAttendee(context.Background(), madeInCvent)
	assert.ErrorIs(t, err, attempts.ErrNotFound)
}

func TestLinkingWaitsForTheQuotaAndForCvent(t *testing.T) {
	h := newHarness(t)
	h.madeInCventFor(someoneElse, nil)
	ctx := context.Background()

	h.r.quota.Pause(ctx, time.Now().Add(time.Hour))
	calls := h.writer.calls.Load()
	_, err := h.r.HandleWebhook(ctx, item("InviteeOrGuestAccepted", madeInCvent))
	require.ErrorIs(t, err, ErrQuotaPaused)
	assert.Equal(t, calls, h.writer.calls.Load())

	h.r.quota = &cvent.LocalQuotaGate{}
	h.writer.readErr = &cvent.Error{Reason: cvent.ReasonQuotaExhausted, Status: 429}
	_, err = h.r.HandleWebhook(ctx, item("InviteeOrGuestAccepted", madeInCvent))
	require.Error(t, err, "retried later")
	assert.True(t, h.r.paused(), "and background reads pause")
}

func TestARegistrationOfACventEventSharedByTwoLFXEventsIsNotLinked(t *testing.T) {
	h := newHarness(t)
	regs, err := config.ParseRegistrations(true, `{
		"lfx-a": {"enabled": false, "cvent_event_id": "`+cventEventID+`"},
		"lfx-b": {"enabled": false, "cvent_event_id": "`+cventEventID+`"}}`)
	require.NoError(t, err)
	r := NewRegistrar(NewTickets(regs, h.reader), h.writer, h.store)
	h.madeInCventFor(someoneElse, nil)
	calls := h.writer.calls.Load()

	outcome, err := r.HandleWebhook(context.Background(), item("InviteeOrGuestAccepted", madeInCvent))

	require.NoError(t, err)
	assert.Equal(t, WebhookExternal, outcome, "its LFX event is unknown")
	assert.Equal(t, calls, h.writer.calls.Load())
}

func TestARegistrationOfACventEventWithAnAliasIsLinkedToTheEventItNames(t *testing.T) {
	h := newHarness(t)
	regs, err := config.ParseRegistrations(true, `{
		"event-slug": {"enabled": false, "cvent_event_id": "`+cventEventID+`", "alias_of": "lfx-id"},
		"lfx-id": {"enabled": false, "cvent_event_id": "`+cventEventID+`"}}`)
	require.NoError(t, err)
	r := NewRegistrar(NewTickets(regs, h.reader), h.writer, h.store)
	h.madeInCventFor(someoneElse, nil)

	outcome, err := r.HandleWebhook(context.Background(), item("InviteeOrGuestAccepted", madeInCvent))

	require.NoError(t, err)
	assert.Equal(t, WebhookLinked, outcome)
	a, err := h.store.ByAttendee(context.Background(), madeInCvent)
	require.NoError(t, err)
	assert.Equal(t, "lfx-id", a.EventUID, "not the alias")
}

func TestACancellationOfAnUnlinkedAttendeeReadsNothing(t *testing.T) {
	h := newHarness(t)
	h.madeInCventFor(someoneElse, nil)
	calls := h.writer.calls.Load()

	assert.Equal(t, WebhookExternal, h.external(t, "InviteeOrGuestCancelled"))
	assert.Equal(t, calls, h.writer.calls.Load())
}

func TestARegistrationReinstatedInCventIsLinkedAgain(t *testing.T) {
	h := newHarness(t)
	h.madeInCventFor(someoneElse, nil)
	require.Equal(t, WebhookLinked, h.external(t, "InviteeOrGuestAccepted"))
	first, err := h.store.ByAttendee(context.Background(), madeInCvent)
	require.NoError(t, err)
	h.inCvent(func(at *cvent.Attendee) { at.ID, at.ContactID, at.Status = madeInCvent, cventOnly, "Cancelled" })
	require.Equal(t, WebhookReconciled, h.external(t, "InviteeOrGuestCancelled"))
	require.Equal(t, attempts.StateCancelled, h.attempt(t, first.UID).State)

	h.inCvent(func(at *cvent.Attendee) { at.ID, at.ContactID, at.ReferenceID = madeInCvent, cventOnly, "" })
	assert.Equal(t, WebhookLinked, h.external(t, "InviteeOrGuestAccepted"))

	again, err := h.store.ByAttendee(context.Background(), madeInCvent)
	require.NoError(t, err)
	assert.NotEqual(t, first.UID, again.UID)
	assert.Equal(t, attempts.StateConfirmed, again.State, "it holds the reservation again")
}

func TestARegistrationOfAnAttemptYetToRecordItsAttendeeIsNotADuplicate(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	c, err := h.store.Claim(ctx, attempts.Request{Principal: lfid, EventUID: eventUID, IdempotencyKey: "key-1",
		RegistrationTypeID: attendeeType, AdmissionItemID: itemID, FormRevision: "rev-1"})
	require.NoError(t, err)
	_, err = h.store.RecordContact(ctx, c.Attempt.UID, c.LeaseToken, cventOnly)
	require.NoError(t, err)
	_, err = h.store.MarkCreating(ctx, c.Attempt.UID, c.LeaseToken)
	require.NoError(t, err)
	h.madeInCventFor(lfid, nil)

	assert.Equal(t, WebhookExternal, h.external(t, "InviteeOrGuestAccepted"), "left to reconciliation")
}

func TestARegistrationSubstitutedInCventIsReleasedAndLinkedToTheNewPerson(t *testing.T) {
	for name, tc := range map[string]struct {
		sourceID string
		outcome  string
	}{
		"to a contact with an LFID":    {someoneElse, WebhookLinked},
		"to a contact without an LFID": {"", WebhookExternal},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			a := h.register(t, "key-1")
			h.inCvent(nil)
			require.Equal(t, WebhookReconciled, h.webhook(t, "InviteeOrGuestAccepted"))
			require.Equal(t, attempts.StateConfirmed, h.attempt(t, a.UID).State)
			h.inCvent(func(at *cvent.Attendee) { at.ContactID, at.ReferenceID = cventOnly, "" })
			h.writer.mu.Lock()
			h.writer.contacts = append(h.writer.contacts, cvent.Contact{ID: cventOnly, Email: email, SourceID: tc.sourceID})
			h.writer.mu.Unlock()

			assert.Equal(t, tc.outcome, h.webhook(t, "InviteeSubstitutedInAnEvent"), "in the same message")

			got := h.attempt(t, a.UID)
			assert.Equal(t, attempts.StateCancelled, got.State, "the registration is another contact's now")
			assert.Empty(t, got.ConfirmationNumber)
			now, err := h.store.ByAttendee(context.Background(), attendee)
			if tc.outcome == WebhookLinked {
				require.NoError(t, err)
				assert.Equal(t, someoneElse, now.Principal)
				assert.Equal(t, attempts.StateConfirmed, now.State)
			} else {
				require.NoError(t, err)
				assert.Equal(t, a.UID, now.UID, "the released registration")
			}
		})
	}
}

func TestALinkWhoseContactNoLongerCarriesTheLFIDIsRemovedFromThePerson(t *testing.T) {
	for name, tc := range map[string]struct {
		change  func(*fakeWriter)
		outcome string
	}{
		"sourceId corrected": {func(w *fakeWriter) { w.contacts[len(w.contacts)-1].SourceID = "bsmith" }, WebhookLinked},
		"contact gone":       {func(w *fakeWriter) { w.contacts = w.contacts[:len(w.contacts)-1] }, WebhookExternal},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.madeInCventFor(someoneElse, nil)
			require.Equal(t, WebhookLinked, h.external(t, "InviteeOrGuestAccepted"))
			a, err := h.store.ByAttendee(context.Background(), madeInCvent)
			require.NoError(t, err)
			require.Equal(t, WebhookReconciled, h.external(t, "InviteeOrGuestModified"))
			require.Equal(t, attempts.StateConfirmed, h.attempt(t, a.UID).State, "kept while the contact carries the LFID")
			h.writer.mu.Lock()
			tc.change(h.writer)
			h.writer.mu.Unlock()

			assert.Equal(t, tc.outcome, h.external(t, "InviteeOrGuestModified"), "in the same message")

			_, err = h.store.Get(context.Background(), a.UID)
			require.ErrorIs(t, err, attempts.ErrNotFound, "it was never theirs: nothing is kept for them")
			exported, err := h.store.Export(context.Background(), someoneElse, eventUID)
			require.NoError(t, err)
			assert.Empty(t, exported)
			_, err = h.store.Claim(context.Background(), attempts.Request{Principal: someoneElse, EventUID: eventUID,
				IdempotencyKey: "key-9", RegistrationTypeID: attendeeType, AdmissionItemID: itemID, FormRevision: "rev-1"})
			require.NoError(t, err, "the reservation is released")
			now, err := h.store.ByAttendee(context.Background(), madeInCvent)
			if tc.outcome == WebhookLinked {
				require.NoError(t, err)
				assert.Equal(t, "bsmith", now.Principal, "linked to the person now on the contact")
			} else {
				assert.ErrorIs(t, err, attempts.ErrNotFound)
			}
		})
	}
}

func TestAPastEventsLinkIsStillCheckedWhenAWebhookPromptsIt(t *testing.T) {
	h := newHarness(t)
	h.madeInCventFor(someoneElse, nil)
	require.Equal(t, WebhookLinked, h.external(t, "InviteeOrGuestAccepted"))
	a, err := h.store.ByAttendee(context.Background(), madeInCvent)
	require.NoError(t, err)
	h.reader.event.EndDate = time.Now().Add(-30 * 24 * time.Hour).UTC().Format(time.RFC3339)
	h.writer.mu.Lock()
	h.writer.contacts[len(h.writer.contacts)-1].SourceID = "bsmith"
	h.writer.mu.Unlock()

	h.advance(attempts.ConfirmedRecheck)
	require.NoError(t, h.r.ReconcileAll(context.Background()))
	assert.Equal(t, attempts.StateConfirmed, h.attempt(t, a.UID).State, "the daily check of a past event stops")

	assert.Equal(t, WebhookLinked, h.external(t, "InviteeOrGuestModified"))
	_, err = h.store.Get(context.Background(), a.UID)
	assert.ErrorIs(t, err, attempts.ErrNotFound)
}

func TestAnAttendeeCventCannotShowYetIsLookedForAgainForAWhile(t *testing.T) {
	h := newHarness(t)
	fresh := item("InviteeOrGuestAccepted", madeInCvent)
	fresh.ReceivedAt = time.Now()

	_, err := h.r.HandleWebhook(context.Background(), fresh)
	require.Error(t, err, "retried with the queue's backoff")

	old := fresh
	old.ReceivedAt = time.Now().Add(-linkNotFoundGrace)
	outcome, err := h.r.HandleWebhook(context.Background(), old)
	require.NoError(t, err)
	assert.Equal(t, WebhookExternal, outcome)

	h.madeInCventFor(someoneElse, nil)
	outcome, err = h.r.HandleWebhook(context.Background(), fresh)
	require.NoError(t, err)
	assert.Equal(t, WebhookLinked, outcome)
}

func TestALinkFromReadsOvertakenByAnotherIsRetried(t *testing.T) {
	h := newHarness(t)
	h.madeInCventFor(someoneElse, nil)
	h.writer.onGetContact = func() {
		h.writer.onGetContact = nil
		// Another replica links the attendee while this one reads Cvent.
		seen, err := h.store.SeenAttendee(context.Background(), madeInCvent)
		require.NoError(t, err)
		_, _, err = h.store.RecordExternal(context.Background(), attempts.External{Principal: "bsmith",
			EventUID: eventUID, AttendeeID: madeInCvent, ContactID: cventOnly, ConfirmationNumber: confirmation}, seen)
		require.NoError(t, err)
	}

	_, err := h.r.HandleWebhook(context.Background(), item("InviteeOrGuestAccepted", madeInCvent))

	require.ErrorIs(t, err, attempts.ErrStaleRead, "retried with fresh reads")
	a, err := h.store.ByAttendee(context.Background(), madeInCvent)
	require.NoError(t, err)
	assert.Equal(t, "bsmith", a.Principal, "one link only")
}
