// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

// cancelledInCvent gives the person's contact a cancelled attendee on the
// event, as Cvent holds one after a cancellation: no admission item.
func (h *harness) cancelledInCvent() {
	h.writer.contacts = []cvent.Contact{{ID: contactID, Email: email, SourceID: lfid, Named: true}}
	a := h.inCvent(func(a *cvent.Attendee) { a.Status = "Cancelled"; a.AdmissionItemID = "" })
	h.writer.mu.Lock()
	defer h.writer.mu.Unlock()
	h.writer.attendees[contactID] = []cvent.Attendee{a}
}

// reconcileAfter moves the clocks forward by d, then runs a pass.
func (h *harness) reconcileAfter(t *testing.T, d time.Duration) {
	t.Helper()
	h.advance(d)
	require.NoError(t, h.r.ReconcileUnsettled(context.Background()))
}

func TestCancelledAttendeeIsAcceptedAgain(t *testing.T) {
	h := newHarness(t)
	h.cancelledInCvent()

	a := h.register(t, "key-1")

	assert.Equal(t, attempts.StateAwaitingConfirmation, a.State)
	assert.Equal(t, attendee, a.AttendeeID)
	assert.False(t, a.ReacceptedAt.IsZero())
	assert.Zero(t, h.writer.creates(), "Cvent refuses a second attendee for the contact")
	require.Len(t, h.writer.reaccepts, 1)
	assert.Equal(t, cvent.Reacceptance{AttendeeID: attendee, EventID: cventEventID, ContactID: contactID,
		AdmissionItemID: itemID, RegistrationTypeID: attendeeType, Answers: h.request("").Submission.Answers},
		h.writer.reaccepts[0])
	assert.Empty(t, h.writer.contactCreates)

	h.pass(t)
	got := h.attempt(t, a.UID)
	assert.Equal(t, attempts.StateConfirmed, got.State)
	assert.Equal(t, confirmation, got.ConfirmationNumber)
}

func TestReacceptedAttendeeShownLateIsWaitedFor(t *testing.T) {
	h := newHarness(t)
	h.cancelledInCvent()
	h.writer.reacceptLag = true
	a := h.register(t, "key-1")

	h.reconcileAfter(t, time.Minute)
	got := h.attempt(t, a.UID)
	assert.Equal(t, attempts.StateAwaitingConfirmation, got.State, "still cancelled in Cvent: not escalated yet")

	h.writer.showReacceptance(attendee)
	h.reconcileAfter(t, 2*time.Minute)
	assert.Equal(t, attempts.StateConfirmed, h.attempt(t, a.UID).State)
}

func TestReacceptedAttendeeStillCancelledAfterTheGraceGoesToAnOperator(t *testing.T) {
	h := newHarness(t)
	h.cancelledInCvent()
	h.writer.reacceptLag = true
	a := h.register(t, "key-1")

	h.reconcileAfter(t, ReacceptGrace+time.Minute)

	got := h.attempt(t, a.UID)
	assert.Equal(t, attempts.StateFailedNeedsAttention, got.State)
	assert.Equal(t, CodeAttendeeCancelled, got.ErrorCode)
}

func TestAnAttendeeCancelledInCventIsStillEscalatedWithoutAReacceptance(t *testing.T) {
	assert.False(t, reaccepting(&attempts.Attempt{State: attempts.StateAwaitingConfirmation}, time.Now()))
	at := time.Now()
	assert.True(t, reaccepting(&attempts.Attempt{State: attempts.StateAwaitingConfirmation, ReacceptedAt: at},
		at.Add(ReacceptGrace-time.Second)))
	assert.False(t, reaccepting(&attempts.Attempt{State: attempts.StateAwaitingConfirmation, ReacceptedAt: at},
		at.Add(ReacceptGrace)))
	assert.False(t, reaccepting(&attempts.Attempt{State: attempts.StateConfirmed, ReacceptedAt: at}, at),
		"a confirmed registration cancelled in Cvent is recorded at once")
}

func TestRefusedReacceptanceRejectsTheAttempt(t *testing.T) {
	h := newHarness(t)
	h.cancelledInCvent()
	h.writer.reacceptErr = &cvent.Error{Reason: cvent.ReasonRejected, Status: http.StatusUnprocessableEntity}

	a := h.register(t, "key-1")

	assert.Equal(t, attempts.StateRejected, a.State)
	assert.Equal(t, CodeCventRejected, a.ErrorCode)
	assert.Zero(t, h.writer.creates())
}

func TestUncertainReacceptanceAwaitsTheAttendee(t *testing.T) {
	h := newHarness(t)
	h.cancelledInCvent()
	h.writer.reacceptErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	h.writer.reacceptApplied = true

	a := h.register(t, "key-1")

	assert.Equal(t, attempts.StateAwaitingConfirmation, a.State, "reconciliation reads the attendee back")
	assert.Equal(t, attendee, a.AttendeeID)
	assert.Zero(t, h.writer.creates())
	h.pass(t)
	assert.Equal(t, attempts.StateConfirmed, h.attempt(t, a.UID).State)
}

func TestACancelledAttendeeOfAnUnlinkedContactIsNotTaken(t *testing.T) {
	h := newHarness(t)
	h.writer.contacts = []cvent.Contact{{ID: otherID, Email: email, SourceID: "someone-else", Named: true}}
	h.writer.attendees[otherID] = []cvent.Attendee{{ID: attendee, Status: "Cancelled"}}

	a := h.register(t, "key-1")

	assert.Equal(t, attempts.StateAwaitingConfirmation, a.State)
	assert.Empty(t, h.writer.reaccepts, "only the person's own contact's attendee is registered again")
	assert.Equal(t, 1, h.writer.creates())
	assert.Equal(t, contactID, a.ContactID, "a contact with the LFID is created")
}

func TestASecondContactRefusedForAnUnlinkedEmailSendsThePersonToCvent(t *testing.T) {
	refused := &cvent.Error{Reason: cvent.ReasonItemRejected, Status: http.StatusBadRequest}
	for name, tc := range map[string]struct {
		contacts []cvent.Contact
		refusal  error
		code     string
	}{
		"an unlinked contact holds the email": {
			contacts: []cvent.Contact{{ID: otherID, Email: "JDoe@Example.com", SourceID: "someone-else", Named: true}},
			refusal:  refused, code: CodeContactUnlinked,
		},
		"an unlinked contact without a sourceId": {
			contacts: []cvent.Contact{{ID: otherID, Email: email, Named: true}},
			refusal:  refused, code: CodeContactUnlinked,
		},
		"no other contact: an ordinary refusal": {
			refusal: refused, code: CodeCventRejected,
		},
		"a refusal not about the values": {
			contacts: []cvent.Contact{{ID: otherID, Email: email, Named: true}},
			refusal:  &cvent.Error{Reason: cvent.ReasonNotFound, Status: http.StatusNotFound}, code: CodeCventRejected,
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.writer.contacts = tc.contacts
			h.writer.refuseContact = func(cvent.NewContact) error { return tc.refusal }

			a := h.register(t, "key-1")

			assert.Equal(t, attempts.StateRejected, a.State)
			assert.Equal(t, tc.code, a.ErrorCode)
			assert.Zero(t, h.writer.creates())
			assert.Empty(t, h.writer.reaccepts)
		})
	}
}
