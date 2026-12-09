// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

const confirmation = "EXAMPLE1234"

// inCvent makes the attendee readable as Cvent holds it after a $0 create:
// Accepted, with a confirmation number and an order that charges nothing.
func (h *harness) inCvent(change func(*cvent.Attendee)) cvent.Attendee {
	a := cvent.Attendee{ID: attendee, EventID: cventEventID, ContactID: contactID, Status: "Accepted",
		RegistrationTypeID: attendeeType, AdmissionItemID: itemID,
		ConfirmationNumber: confirmation, ReferenceID: ReferenceID(h.request("").Attribution)}
	if change != nil {
		change(&a)
	}
	h.writer.mu.Lock()
	defer h.writer.mu.Unlock()
	h.writer.byID[a.ID] = a
	h.writer.orders[a.ID] = []cvent.Order{{ID: "order-1", AttendeeID: a.ID}}
	return a
}

// pass lets every backoff elapse, then runs a reconciliation pass.
func (h *harness) pass(t *testing.T) {
	t.Helper()
	h.advance(time.Hour)
	require.NoError(t, h.r.ReconcileUnsettled(context.Background()))
}

func (h *harness) unsettled(t *testing.T) []string {
	t.Helper()
	uids, err := h.store.Unsettled(context.Background())
	require.NoError(t, err)
	return uids
}

func (h *harness) attempt(t *testing.T, uid string) *attempts.Attempt {
	t.Helper()
	a, err := h.store.Get(context.Background(), uid)
	require.NoError(t, err)
	return a
}

func TestAttendeeIsConfirmedOnceAcceptedWithNothingOwed(t *testing.T) {
	h := newHarness(t)
	a := h.register(t, "key-1")
	require.Equal(t, attempts.StateAwaitingConfirmation, a.State)
	h.inCvent(nil)

	require.NoError(t, h.r.ReconcileUnsettled(context.Background()))
	assert.Equal(t, attempts.StateAwaitingConfirmation, h.attempt(t, a.UID).State, "the read-back waits for Cvent")

	h.pass(t)
	got := h.attempt(t, a.UID)
	assert.Equal(t, attempts.StateConfirmed, got.State)
	assert.Equal(t, confirmation, got.ConfirmationNumber)
	unsettled, err := h.store.Unsettled(context.Background())
	require.NoError(t, err)
	assert.Empty(t, unsettled)
	assert.Equal(t, 1, h.writer.creates(), "reconciliation never writes to Cvent")
}

func TestReadBackFallsBackToTheContactsAttendees(t *testing.T) {
	h := newHarness(t)
	a := h.register(t, "key-1")

	h.pass(t)
	assert.Equal(t, attempts.StateAwaitingConfirmation, h.attempt(t, a.UID).State, "a 404 right after the create is expected")

	at := h.inCvent(nil)
	h.writer.mu.Lock()
	delete(h.writer.byID, attendee)
	h.writer.attendees[contactID] = []cvent.Attendee{at}
	h.writer.mu.Unlock()
	h.pass(t)

	assert.Equal(t, attempts.StateConfirmed, h.attempt(t, a.UID).State)
}

func TestAttendeesThatCannotBeConfirmedGoToAnOperator(t *testing.T) {
	for name, tc := range map[string]struct {
		attendee func(*cvent.Attendee)
		orders   []cvent.Order
		code     string
	}{
		"amount due": {orders: []cvent.Order{{ID: "o", AmountDue: 25}}, code: CodeBalanceNotZero},
		"charged while pending": {attendee: func(a *cvent.Attendee) { a.Status = "Pending" },
			orders: []cvent.Order{{ID: "o", AmountDue: 25}}, code: CodeBalanceNotZero},
		"amount paid":   {orders: []cvent.Order{{ID: "o", AmountOrdered: 25, AmountPaid: 25}}, code: CodeBalanceNotZero},
		"overpaid":      {orders: []cvent.Order{{ID: "o", AmountDue: -100}}, code: CodeBalanceNotZero},
		"other event":   {attendee: func(a *cvent.Attendee) { a.EventID = "e2e2e2e2-0000-4000-8000-000000000002" }, code: CodeAttendeeMismatch},
		"other contact": {attendee: func(a *cvent.Attendee) { a.ContactID = otherID }, code: CodeAttendeeMismatch},
		"cancelled":     {attendee: func(a *cvent.Attendee) { a.Status = "Cancelled" }, code: CodeAttendeeCancelled},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			a := h.register(t, "key-1")
			h.inCvent(tc.attendee)
			if tc.orders != nil {
				h.writer.orders[attendee] = tc.orders
			}

			h.pass(t)

			got := h.attempt(t, a.UID)
			assert.Equal(t, attempts.StateFailedNeedsAttention, got.State, "never confirmed")
			assert.Equal(t, tc.code, got.ErrorCode)
			assert.Empty(t, got.ConfirmationNumber)
			assert.Empty(t, h.unsettled(t), "an escalated attempt is no longer marked")
		})
	}
}

func TestUnsettledAttemptsGoToAnOperatorAfterRepeatedPasses(t *testing.T) {
	for name, tc := range map[string]struct {
		attendee func(*cvent.Attendee)
		noOrders bool
		code     string
	}{
		"no order":                {noOrders: true, code: CodeBalanceUnknown},
		"never accepted":          {attendee: func(a *cvent.Attendee) { a.Status = "Pending" }, code: CodeAttendeeNotAccepted},
		"no confirmation number":  {attendee: func(a *cvent.Attendee) { a.ConfirmationNumber = "" }, code: CodeConfirmationMissing},
		"event and contact unset": {attendee: func(a *cvent.Attendee) { a.EventID, a.ContactID = "", "" }, code: CodeAttendeeUnverified},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			a := h.register(t, "key-1")
			h.inCvent(tc.attendee)
			if tc.noOrders {
				delete(h.writer.orders, attendee)
			}

			for range ReconcileEscalateAfter - 1 {
				h.pass(t)
				require.Equal(t, attempts.StateAwaitingConfirmation, h.attempt(t, a.UID).State)
			}
			h.pass(t)

			got := h.attempt(t, a.UID)
			assert.Equal(t, attempts.StateFailedNeedsAttention, got.State)
			assert.Equal(t, tc.code, got.ErrorCode)
			assert.Empty(t, h.unsettled(t), "an escalated attempt is no longer marked")
		})
	}
}

func TestUnavailableCventNeverEscalates(t *testing.T) {
	for name, fail := range map[string]func(*fakeWriter, error){
		"every read":  func(w *fakeWriter, err error) { w.readErr = err },
		"orders only": func(w *fakeWriter, err error) { w.ordersErr = err },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			a := h.register(t, "key-1")
			h.inCvent(nil)
			fail(h.writer, &cvent.Error{Reason: cvent.ReasonServerError, Status: 503})

			for range 2 * ReconcileEscalateAfter {
				h.pass(t)
			}
			require.Equal(t, attempts.StateAwaitingConfirmation, h.attempt(t, a.UID).State)

			// Cvent is back but the attendee is not accepted yet: the passes
			// that could not read it do not count.
			fail(h.writer, nil)
			h.inCvent(func(a *cvent.Attendee) { a.Status = "Pending" })
			for range ReconcileEscalateAfter - 1 {
				h.pass(t)
				require.Equal(t, attempts.StateAwaitingConfirmation, h.attempt(t, a.UID).State)
			}
			h.pass(t)
			assert.Equal(t, attempts.StateFailedNeedsAttention, h.attempt(t, a.UID).State)
		})
	}
}

func TestUnreadableCventDataEscalatesAfterRepeatedPasses(t *testing.T) {
	bad := &cvent.Error{Reason: cvent.ReasonBadResponse}
	for name, tc := range map[string]struct {
		fail func(*fakeWriter)
		code string
	}{
		"orders without readable amounts": {func(w *fakeWriter) { w.ordersErr = bad }, CodeBalanceUnknown},
		"unreadable attendee":             {func(w *fakeWriter) { w.readErr = bad }, CodeAttendeeUnverified},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			a := h.register(t, "key-1")
			h.inCvent(nil)
			tc.fail(h.writer)

			for range ReconcileEscalateAfter - 1 {
				h.pass(t)
				require.Equal(t, attempts.StateAwaitingConfirmation, h.attempt(t, a.UID).State)
			}
			h.pass(t)

			got := h.attempt(t, a.UID)
			assert.Equal(t, attempts.StateFailedNeedsAttention, got.State, "unreadable data is not an outage")
			assert.Equal(t, tc.code, got.ErrorCode)
		})
	}
}

func TestUnreadableAttendeeListEscalatesAnUncertainCreate(t *testing.T) {
	h := newHarness(t)
	h.writer.attendeeErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	a := h.register(t, "key-1")
	require.Equal(t, attempts.StateOutcomeUnknown, a.State)
	h.writer.attendeesErr = &cvent.Error{Reason: cvent.ReasonBadResponse}

	for range ReconcileEscalateAfter - 1 {
		h.pass(t)
		require.Equal(t, attempts.StateOutcomeUnknown, h.attempt(t, a.UID).State)
	}
	h.pass(t)

	got := h.attempt(t, a.UID)
	assert.Equal(t, attempts.StateFailedNeedsAttention, got.State, "an unreadable list is not an outage")
	assert.Equal(t, CodeCreateOutcomeUnknown, got.ErrorCode)
	assert.Equal(t, 1, h.writer.creates())
}

func TestUnavailableCventNeverEscalatesAnUncertainCreate(t *testing.T) {
	h := newHarness(t)
	h.writer.attendeeErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	a := h.register(t, "key-1")
	h.writer.attendeesErr = &cvent.Error{Reason: cvent.ReasonNetwork}

	for range 2 * ReconcileEscalateAfter {
		h.pass(t)
	}

	assert.Equal(t, attempts.StateOutcomeUnknown, h.attempt(t, a.UID).State)
}

func TestUncertainCreateIsRecoveredWithoutWritingAgain(t *testing.T) {
	h := newHarness(t)
	h.writer.attendeeErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	a := h.register(t, "key-1")
	require.Equal(t, attempts.StateOutcomeUnknown, a.State)
	h.writer.attendeeErr = nil

	h.pass(t)
	assert.Equal(t, attempts.StateOutcomeUnknown, h.attempt(t, a.UID).State, "nothing found yet")

	// Cvent processed the create after all.
	at := h.inCvent(nil)
	h.writer.mu.Lock()
	h.writer.attendees[contactID] = []cvent.Attendee{{ID: "old", Status: "Cancelled"}, at}
	h.writer.mu.Unlock()
	h.pass(t)

	got := h.attempt(t, a.UID)
	assert.Equal(t, attempts.StateConfirmed, got.State)
	assert.Equal(t, attendee, got.AttendeeID)
	assert.Equal(t, 1, h.writer.creates(), "the create is never sent again")
}

func TestUncertainCreateThatNeverAppearsGoesToAnOperator(t *testing.T) {
	h := newHarness(t)
	h.writer.attendeeErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	a := h.register(t, "key-1")

	for range ReconcileEscalateAfter {
		h.pass(t)
	}

	got := h.attempt(t, a.UID)
	assert.Equal(t, attempts.StateFailedNeedsAttention, got.State, "uncertainty is never turned into a new create")
	assert.Equal(t, CodeCreateOutcomeUnknown, got.ErrorCode)
	assert.Equal(t, 1, h.writer.creates())
}

func TestAnAttendeeWithoutTheCreatesReferenceIsNotAdopted(t *testing.T) {
	h := newHarness(t)
	h.writer.attendeeErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	a := h.register(t, "key-1")
	// Made in Cvent directly, not by this create.
	at := h.inCvent(func(a *cvent.Attendee) { a.ReferenceID = "" })
	h.writer.attendees[contactID] = []cvent.Attendee{at}

	h.pass(t)

	got := h.attempt(t, a.UID)
	assert.Equal(t, attempts.StateFailedNeedsAttention, got.State, "never confirmed as this attempt's")
	assert.Equal(t, CodeAttendeeUnmatched, got.ErrorCode)
	assert.Empty(t, got.AttendeeID)
}

func TestAnAttemptRecordedWithoutAReferenceIsNotMatchedBlindly(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	// As recorded before the reference was kept.
	claim, err := h.store.Claim(ctx, attempts.Request{Principal: lfid, EventUID: eventUID, IdempotencyKey: "key-1",
		RegistrationTypeID: attendeeType, AdmissionItemID: itemID, FormRevision: "rev"})
	require.NoError(t, err)
	_, err = h.store.RecordContact(ctx, claim.Attempt.UID, claim.LeaseToken, contactID)
	require.NoError(t, err)
	_, err = h.store.MarkCreating(ctx, claim.Attempt.UID, claim.LeaseToken)
	require.NoError(t, err)
	_, err = h.store.MarkOutcomeUnknown(ctx, claim.Attempt.UID, CodeCreateOutcomeUnknown)
	require.NoError(t, err)
	h.writer.attendees[contactID] = []cvent.Attendee{h.inCvent(nil)}

	h.pass(t)

	got := h.attempt(t, claim.Attempt.UID)
	assert.Equal(t, attempts.StateFailedNeedsAttention, got.State, "an operator decides; it is not confirmed")
	assert.Equal(t, CodeReferenceUnknown, got.ErrorCode)
}

func TestSeveralLiveAttendeesAfterAnUncertainCreateGoToAnOperator(t *testing.T) {
	h := newHarness(t)
	h.writer.attendeeErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	a := h.register(t, "key-1")
	h.writer.attendees[contactID] = []cvent.Attendee{{ID: "a1", Status: "Accepted"}, {ID: "a2", Status: "Accepted"}}

	h.pass(t)

	got := h.attempt(t, a.UID)
	assert.Equal(t, attempts.StateFailedNeedsAttention, got.State)
	assert.Equal(t, CodeAttendeeAmbiguous, got.ErrorCode)
	assert.Empty(t, h.unsettled(t))
}

func TestInterruptedCreateIsReconciledOnceStale(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	claim, err := h.store.Claim(ctx, attempts.Request{Principal: lfid, EventUID: eventUID, IdempotencyKey: "key-1",
		RegistrationTypeID: attendeeType, AdmissionItemID: itemID, FormRevision: "rev", ReferenceID: "lfx"})
	require.NoError(t, err)
	_, err = h.store.RecordContact(ctx, claim.Attempt.UID, claim.LeaseToken, contactID)
	require.NoError(t, err)
	_, err = h.store.MarkCreating(ctx, claim.Attempt.UID, claim.LeaseToken)
	require.NoError(t, err)
	// The writer died after Cvent created the attendee.
	at := h.inCvent(func(a *cvent.Attendee) { a.ReferenceID = "lfx" })
	h.writer.attendees[contactID] = []cvent.Attendee{at}

	require.NoError(t, h.r.ReconcileUnsettled(ctx))
	assert.Equal(t, attempts.StateCreatingInCvent, h.attempt(t, claim.Attempt.UID).State, "the create may still be running")

	h.advance(attempts.StaleCreating)
	require.NoError(t, h.r.ReconcileUnsettled(ctx))
	assert.Equal(t, attempts.StateConfirmed, h.attempt(t, claim.Attempt.UID).State)
	assert.Zero(t, h.writer.creates())
}

func TestInterruptedCreateWithNothingInCventStaysUncertain(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	claim, err := h.store.Claim(ctx, attempts.Request{Principal: lfid, EventUID: eventUID, IdempotencyKey: "key-1",
		RegistrationTypeID: attendeeType, AdmissionItemID: itemID, FormRevision: "rev", ReferenceID: "lfx"})
	require.NoError(t, err)
	_, err = h.store.RecordContact(ctx, claim.Attempt.UID, claim.LeaseToken, contactID)
	require.NoError(t, err)
	_, err = h.store.MarkCreating(ctx, claim.Attempt.UID, claim.LeaseToken)
	require.NoError(t, err)

	h.advance(attempts.StaleCreating)
	require.NoError(t, h.r.ReconcileUnsettled(ctx))

	got := h.attempt(t, claim.Attempt.UID)
	assert.Equal(t, attempts.StateOutcomeUnknown, got.State, "the writer may have created it; it is never assumed absent")
	assert.Equal(t, CodeCreateOutcomeUnknown, got.ErrorCode)
	assert.Zero(t, got.Progress.ReconcileCount, "the backoff starts again in the new state")
	assert.Equal(t, 1, got.Progress.Misses, "that look found nothing")
	assert.Equal(t, []string{claim.Attempt.UID}, h.unsettled(t))
	assert.Zero(t, h.writer.creates())
}

func TestCancellationInCventIsRecorded(t *testing.T) {
	h := newHarness(t)
	a := h.register(t, "key-1")
	h.inCvent(nil)
	h.pass(t)
	require.Equal(t, attempts.StateConfirmed, h.attempt(t, a.UID).State)

	h.inCvent(func(a *cvent.Attendee) { a.Status = "Cancelled" })
	h.advance(attempts.ConfirmedRecheck)
	require.NoError(t, h.r.ReconcileAll(context.Background()))

	assert.Equal(t, attempts.StateCancelled, h.attempt(t, a.UID).State, "the reservation is released")
}

func TestConfirmedRegistrationIsKeptWhenCventCannotShowIt(t *testing.T) {
	for name, change := range map[string]func(*fakeWriter){
		"not found":   func(w *fakeWriter) { delete(w.byID, attendee) },
		"unavailable": func(w *fakeWriter) { w.readErr = &cvent.Error{Reason: cvent.ReasonServerError, Status: 503} },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			a := h.register(t, "key-1")
			h.inCvent(nil)
			h.pass(t)
			require.Equal(t, attempts.StateConfirmed, h.attempt(t, a.UID).State)
			change(h.writer)

			h.advance(attempts.ConfirmedRecheck)
			_ = h.r.ReconcileAll(context.Background())

			assert.Equal(t, attempts.StateConfirmed, h.attempt(t, a.UID).State, "a seat is never released on a read failure")
		})
	}
}

func TestConfirmedRegistrationsOfAPastEventAreNotRead(t *testing.T) {
	h := newHarness(t)
	a := h.register(t, "key-1")
	h.inCvent(nil)
	h.pass(t)
	h.reader.event.EndDate = time.Now().Add(-8 * 24 * time.Hour).UTC().Format(time.RFC3339)
	h.inCvent(func(a *cvent.Attendee) { a.Status = "Cancelled" })
	calls := h.writer.calls.Load()

	h.advance(attempts.ConfirmedRecheck)
	require.NoError(t, h.r.ReconcileAll(context.Background()))

	assert.Equal(t, attempts.StateConfirmed, h.attempt(t, a.UID).State)
	assert.Equal(t, calls, h.writer.calls.Load(), "registrations are not read once their event ended a week ago")
}

func TestEscalatedAttemptIsConfirmedIfCventSettlesItLater(t *testing.T) {
	h := newHarness(t)
	a := h.register(t, "key-1")
	h.inCvent(nil)
	delete(h.writer.orders, attendee)
	for range ReconcileEscalateAfter {
		h.pass(t)
	}
	require.Equal(t, CodeBalanceUnknown, h.attempt(t, a.UID).ErrorCode)

	h.advance(attempts.ConfirmedRecheck)
	require.NoError(t, h.r.ReconcileAll(context.Background()))
	require.Equal(t, attempts.StateFailedNeedsAttention, h.attempt(t, a.UID).State, "still no order")

	h.writer.orders[attendee] = []cvent.Order{{ID: "order-1", AttendeeID: attendee}}
	h.advance(attempts.ConfirmedRecheck)
	require.NoError(t, h.r.ReconcileAll(context.Background()))
	assert.Equal(t, attempts.StateConfirmed, h.attempt(t, a.UID).State)
}

func TestChargedRegistrationIsNotRechecked(t *testing.T) {
	h := newHarness(t)
	a := h.register(t, "key-1")
	h.inCvent(nil)
	h.writer.orders[attendee] = []cvent.Order{{ID: "o", AmountDue: 25}}
	h.pass(t)
	require.Equal(t, CodeBalanceNotZero, h.attempt(t, a.UID).ErrorCode)
	h.writer.orders[attendee] = []cvent.Order{{ID: "o"}}
	calls := h.writer.calls.Load()

	h.advance(attempts.ConfirmedRecheck)
	require.NoError(t, h.r.ReconcileAll(context.Background()))

	assert.Equal(t, attempts.StateFailedNeedsAttention, h.attempt(t, a.UID).State, "an operator decides")
	assert.Equal(t, calls, h.writer.calls.Load())
}

func TestExhaustedQuotaPausesReconciliation(t *testing.T) {
	h := newHarness(t)
	a := h.register(t, "key-1")
	h.inCvent(nil)
	h.writer.readErr = &cvent.Error{Reason: cvent.ReasonQuotaExhausted, Status: 429}

	h.pass(t)
	calls := h.writer.calls.Load()
	h.writer.readErr = nil
	h.pass(t)

	assert.Equal(t, calls, h.writer.calls.Load(), "no background read until the quota resets")
	assert.Equal(t, attempts.StateAwaitingConfirmation, h.attempt(t, a.UID).State)
}

func TestRunReconciliationConfirmsAndStops(t *testing.T) {
	h := newHarness(t)
	a := h.register(t, "key-1")
	h.inCvent(nil)
	h.advance(time.Hour)
	h.r.rs.interval, h.r.rs.startDelay = 10*time.Millisecond, 0
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.r.RunReconciliation(ctx); close(done) }()

	assert.Eventually(t, func() bool { return h.attempt(t, a.UID).State == attempts.StateConfirmed },
		5*time.Second, 10*time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("reconciliation did not stop")
	}
}

func TestAttemptsAreReconciledAfterTheEventIsSwitchedOff(t *testing.T) {
	h := newHarness(t)
	a := h.register(t, "key-1")
	h.inCvent(nil)
	off := NewRegistrar(newTickets(t, false, h.reader), h.writer, h.store)

	h.advance(time.Hour)
	require.NoError(t, off.ReconcileUnsettled(context.Background()))

	assert.Equal(t, attempts.StateConfirmed, h.attempt(t, a.UID).State)
}

func TestConfirmedAttemptsOfAnUnconfiguredEventAreNotCompared(t *testing.T) {
	h := newHarness(t)
	a := h.register(t, "key-1")
	h.inCvent(nil)
	h.pass(t)
	require.Equal(t, attempts.StateConfirmed, h.attempt(t, a.UID).State)
	regs, err := config.ParseRegistrations(true, `{}`)
	require.NoError(t, err)
	store := &countingEscalations{Attempts: h.store}
	removed := NewRegistrar(NewTickets(regs, h.reader), h.writer, store)
	h.inCvent(func(a *cvent.Attendee) { a.Status = "Cancelled" })
	calls := h.writer.calls.Load()

	for range ReconcileEscalateAfter + 1 {
		h.advance(attempts.ConfirmedRecheck)
		require.NoError(t, removed.ReconcileAll(context.Background()))
	}

	assert.Equal(t, attempts.StateConfirmed, h.attempt(t, a.UID).State)
	assert.Equal(t, calls, h.writer.calls.Load(), "a past event's registrations are not read daily forever")
	assert.Zero(t, store.escalations, "nor handed to an operator")
}

type countingEscalations struct {
	Attempts
	escalations int
}

func (c *countingEscalations) MarkNeedsAttention(ctx context.Context, uid, code string) (*attempts.Attempt, error) {
	c.escalations++
	return c.Attempts.MarkNeedsAttention(ctx, uid, code)
}

func TestTheDailyScanFindsAnAttemptWhoseMarkWasLost(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.register(t, "key-1")
	h.inCvent(nil)
	require.NoError(t, h.kv.Purge(ctx, "reconcile."+a.UID))

	h.pass(t)
	require.Equal(t, attempts.StateAwaitingConfirmation, h.attempt(t, a.UID).State)
	require.NoError(t, h.r.ReconcileAll(ctx))

	assert.Equal(t, attempts.StateConfirmed, h.attempt(t, a.UID).State)
}

func TestOneFailedClaimDoesNotStopTheOthers(t *testing.T) {
	h := newHarness(t)
	a := h.register(t, "key-1")
	h.inCvent(nil)
	h.advance(time.Hour)
	failing := NewRegistrar(h.r.tickets, h.writer, failingClaims{Attempts: h.store, good: a.UID})

	require.NoError(t, failing.ReconcileUnsettled(context.Background()))

	assert.Equal(t, attempts.StateConfirmed, h.attempt(t, a.UID).State)
}

// failingClaims lists a bad attempt before a good one and fails claiming it.
type failingClaims struct {
	Attempts
	good string
}

func (f failingClaims) Unsettled(context.Context) ([]string, error) {
	return []string{"bad", f.good}, nil
}

func (f failingClaims) ClaimReconciliation(ctx context.Context, uid string) (*attempts.Pass, bool, error) {
	if uid == "bad" {
		return nil, false, errors.New("store down")
	}
	return f.Attempts.ClaimReconciliation(ctx, uid)
}

func TestAttemptsWithNoPassDueDoNotKeepAFailingRunGoing(t *testing.T) {
	h := newHarness(t)
	store := &scriptedClaims{Attempts: h.store}
	r := NewRegistrar(h.r.tickets, h.writer, store)
	store.uids = []string{"fail-1", "not-due", "fail-2", "not-due", "fail-3", "not-due", "fail-4"}

	err := r.ReconcileUnsettled(context.Background())

	require.Error(t, err)
	assert.Equal(t, []string{"fail-1", "not-due", "fail-2", "not-due", "fail-3"}, store.claimed,
		"the run stops after three failed passes, however many attempts had no pass due")
}

// scriptedClaims lists uids and fails claiming those named fail-*; others
// have no pass due.
type scriptedClaims struct {
	Attempts
	uids    []string
	claimed []string
}

func (s *scriptedClaims) Unsettled(context.Context) ([]string, error) { return s.uids, nil }

func (s *scriptedClaims) ClaimReconciliation(_ context.Context, uid string) (*attempts.Pass, bool, error) {
	s.claimed = append(s.claimed, uid)
	if strings.HasPrefix(uid, "fail") {
		return nil, false, errors.New("store down")
	}
	return nil, false, nil
}

func TestQuotaExhaustedInContactChecksPausesReconciliation(t *testing.T) {
	h := newHarness(t)
	h.writer.createContactErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	first := h.register(t, "key-1")
	require.Equal(t, CodeContactOutcomeUnknown, first.ErrorCode)
	h.writer.createContactErr = nil
	checker := NewRegistrar(h.r.tickets, h.writer, dueStore{Store: h.store, principal: lfid})
	h.writer.listErr = &cvent.Error{Reason: cvent.ReasonQuotaExhausted, Status: 429}
	h.advance(attempts.ContactLookupSpacing)

	require.NoError(t, checker.CheckContactCreates(context.Background()))
	h.writer.listErr = nil
	calls := h.writer.calls.Load()
	require.NoError(t, checker.CheckContactCreates(context.Background()))
	h.advance(time.Hour)
	require.NoError(t, checker.ReconcileUnsettled(context.Background()))

	assert.Equal(t, calls, h.writer.calls.Load(), "neither loop reads Cvent until the quota resets")
}

// liftableGate is a quota gate an operator can lift, as deleting the shared
// key does.
type liftableGate struct{ cvent.LocalQuotaGate }

func (g *liftableGate) lift() { g.LocalQuotaGate = cvent.LocalQuotaGate{} }

func TestLiftingTheQuotaPauseResumesBackgroundWork(t *testing.T) {
	h := newHarness(t)
	a := h.register(t, "key-1")
	h.inCvent(nil)
	gate := &liftableGate{}
	WithQuotaGate(gate)(h.r)
	gate.Pause(context.Background(), time.Now().Add(time.Hour))
	calls := h.writer.calls.Load()

	h.pass(t)
	assert.Equal(t, calls, h.writer.calls.Load(), "no Cvent read while the quota is paused")
	assert.Equal(t, attempts.StateAwaitingConfirmation, h.attempt(t, a.UID).State)

	gate.lift()
	h.pass(t)
	assert.Equal(t, attempts.StateConfirmed, h.attempt(t, a.UID).State, "lifting the shared pause resumes reconciliation")
}

func TestQuotaExhaustedPausesTheRegistrarsOwnGate(t *testing.T) {
	h := newHarness(t)
	h.register(t, "key-1")
	h.writer.readErr = &cvent.Error{Reason: cvent.ReasonQuotaExhausted, Status: 429}

	h.pass(t)

	assert.True(t, h.r.paused(), "a Writer that keeps no pause still stops background reads")
}

// A gate shared with the Cvent client is paused by the client. A pause an
// operator lifted after the client refused a read is not recreated.
func TestLiftedSharedPauseIsNotRecreatedByTheRegistrar(t *testing.T) {
	h := newHarness(t)
	h.register(t, "key-1")
	gate := &cvent.LocalQuotaGate{}
	WithQuotaGate(gate)(h.r)
	h.writer.readErr = &cvent.Error{Reason: cvent.ReasonQuotaExhausted}

	h.pass(t)

	assert.True(t, gate.PausedUntil().IsZero())
}
