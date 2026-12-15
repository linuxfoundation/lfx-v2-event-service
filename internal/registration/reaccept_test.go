// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

// cancelledInCvent gives the person's contact a cancelled attendee on the
// event, as Cvent holds one after a cancellation: no admission item, and the
// reference of the earlier registration.
func (h *harness) cancelledInCvent() {
	h.writer.contacts = []cvent.Contact{{ID: contactID, Email: email, SourceID: lfid, Named: true}}
	a := h.inCvent(func(a *cvent.Attendee) {
		a.Status, a.AdmissionItemID, a.ReferenceID = "Cancelled", "", "utm_source=earlier"
	})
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

// failingAwaiting is the attempt store with MarkAwaiting failing, as when
// the store is unavailable right after the Cvent write.
type failingAwaiting struct{ *attempts.Store }

func (failingAwaiting) MarkAwaiting(context.Context, string, string) (*attempts.Attempt, error) {
	return nil, errors.New("state store unavailable")
}

func TestCancelledAttendeeIsAcceptedAgain(t *testing.T) {
	h := newHarness(t)
	h.cancelledInCvent()

	a := h.register(t, "key-1")

	assert.Equal(t, attempts.StateAwaitingConfirmation, a.State)
	assert.Equal(t, attendee, a.AttendeeID)
	assert.Equal(t, attendee, a.ReacceptAttendeeID)
	assert.Zero(t, h.writer.creates(), "Cvent refuses a second attendee for the contact")
	assert.Empty(t, h.writer.contactCreates)
	require.Len(t, h.writer.reaccepts, 1)
	x := h.writer.reaccepts[0]
	assert.Equal(t, cvent.Reacceptance{AttendeeID: attendee, EventID: cventEventID, ContactID: contactID,
		AdmissionItemID: itemID, RegistrationTypeID: attendeeType, Answers: x.Answers}, x)
	require.Len(t, x.Answers, 3)
	assert.Equal(t, companyQ, x.Answers[0].QuestionID)
	assert.Equal(t, dietQ, x.Answers[1].QuestionID)
	assert.Equal(t, cvent.Answer{QuestionID: topicsQ, Values: []string{}}, x.Answers[2],
		"an unanswered question is cleared: Cvent merges answers, so the cancelled registration's would stay")

	h.pass(t)
	got := h.attempt(t, a.UID)
	assert.Equal(t, attempts.StateConfirmed, got.State)
	assert.Equal(t, confirmation, got.ConfirmationNumber)
}

func TestTheOwnContactsAttendeeIsTheOneAcceptedAgain(t *testing.T) {
	h := newHarness(t)
	h.cancelledInCvent()
	h.writer.contacts = append(h.writer.contacts, cvent.Contact{ID: otherID, Email: email, SourceID: "someone-else", Named: true})
	h.writer.attendees[otherID] = []cvent.Attendee{{ID: "a77e0dee-0000-4000-8000-000000000002", Status: "Cancelled"}}

	a := h.register(t, "key-1")

	require.Len(t, h.writer.reaccepts, 1)
	assert.Equal(t, attendee, h.writer.reaccepts[0].AttendeeID)
	assert.Equal(t, contactID, a.ContactID)
}

func TestReacceptedAttendeeShownLateIsWaitedFor(t *testing.T) {
	h := newHarness(t)
	h.cancelledInCvent()
	h.writer.reacceptLag = true
	a := h.register(t, "key-1")

	h.reconcileAfter(t, time.Minute)
	assert.Equal(t, attempts.StateAwaitingConfirmation, h.attempt(t, a.UID).State,
		"still cancelled in Cvent: not escalated as cancelled")

	h.writer.showReacceptance(attendee)
	h.reconcileAfter(t, 2*time.Minute)
	assert.Equal(t, attempts.StateConfirmed, h.attempt(t, a.UID).State)
}

func TestAReacceptanceNeverShownGoesToAnOperatorAndIsRechecked(t *testing.T) {
	for name, writer := range map[string]func(*fakeWriter){
		"applied but never shown": func(w *fakeWriter) { w.reacceptLag = true },
		"outcome unknown, not applied": func(w *fakeWriter) {
			w.reacceptErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.cancelledInCvent()
			writer(h.writer)
			a := h.register(t, "key-1")
			require.Equal(t, attempts.StateAwaitingConfirmation, a.State)

			for range ReconcileEscalateAfter {
				h.pass(t)
			}

			got := h.attempt(t, a.UID)
			assert.Equal(t, attempts.StateFailedNeedsAttention, got.State)
			assert.Equal(t, CodeAttendeeNotAccepted, got.ErrorCode, "rechecked daily, unlike attendee_cancelled")
			assert.True(t, recheckable[got.ErrorCode])

			h.writer.showReacceptance(attendee)
			h.advance(attempts.ConfirmedRecheck)
			require.NoError(t, h.r.ReconcileAll(context.Background()))
			assert.Equal(t, attempts.StateConfirmed, h.attempt(t, a.UID).State, "the daily recheck confirms it")
		})
	}
}

func TestAnInterruptedReacceptanceIsReadBack(t *testing.T) {
	h := newHarness(t)
	h.cancelledInCvent()
	h.r.store = failingAwaiting{h.store}

	a, err := h.r.Register(context.Background(), who, h.request("key-1"))
	require.NoError(t, err)
	require.Equal(t, attempts.StateCreatingInCvent, a.State, "the outcome was not recorded")
	assert.Equal(t, attendee, a.ReacceptAttendeeID, "the attendee was recorded before the write")

	h.r.store = h.store
	h.pass(t)

	got := h.attempt(t, a.UID)
	assert.Equal(t, attempts.StateConfirmed, got.State, "read back, not looked for as a new attendee")
	assert.Equal(t, attendee, got.AttendeeID)
}

func TestACancelledAttendeeIsStillEscalatedWithoutAReacceptance(t *testing.T) {
	assert.False(t, reaccepting(&attempts.Attempt{State: attempts.StateAwaitingConfirmation, AttendeeID: attendee}))
	assert.True(t, reaccepting(&attempts.Attempt{State: attempts.StateAwaitingConfirmation, AttendeeID: attendee,
		ReacceptAttendeeID: strings.ToUpper(attendee)}))
	assert.False(t, reaccepting(&attempts.Attempt{State: attempts.StateAwaitingConfirmation,
		AttendeeID: "a77e0dee-0000-4000-8000-000000000009", ReacceptAttendeeID: attendee}))
	assert.False(t, reaccepting(&attempts.Attempt{State: attempts.StateConfirmed, AttendeeID: attendee,
		ReacceptAttendeeID: attendee}), "a confirmed registration cancelled in Cvent is recorded at once")
}

func TestRefusedReacceptanceRejectsTheAttempt(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		code string
	}{
		"its values: Cvent would refuse them again": {
			err:  &cvent.Error{Reason: cvent.ReasonRejected, Status: http.StatusUnprocessableEntity},
			code: CodeReregistrationRefused,
		},
		"not its values": {
			err:  &cvent.Error{Reason: cvent.ReasonNotFound, Status: http.StatusNotFound},
			code: CodeCventRejected,
		},
		"the service's credentials": {
			err:  &cvent.Error{Reason: cvent.ReasonForbidden, Status: http.StatusForbidden},
			code: CodeCventAccessDenied,
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.cancelledInCvent()
			h.writer.reacceptErr = tc.err

			a := h.register(t, "key-1")

			assert.Equal(t, attempts.StateRejected, a.State)
			assert.Equal(t, tc.code, a.ErrorCode)
			assert.Empty(t, a.AttendeeID)
			assert.Zero(t, h.writer.creates())
		})
	}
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
