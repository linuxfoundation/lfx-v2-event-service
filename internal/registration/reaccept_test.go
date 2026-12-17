// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"errors"
	"net/http"
	"slices"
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
	assert.Equal(t, []cvent.Answer{
		{QuestionID: companyQ, Values: []string{"Acme"}},
		{QuestionID: dietQ, Values: []string{"Vegetarian"}},
		{QuestionID: topicsQ, Values: []string{}},
	}, x.Answers, "an unanswered question is cleared: Cvent merges answers, so the cancelled registration's would stay")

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

// clearingHarness is a harness whose event lists the company and topics as
// reusable, so the diet question is hidden on edit as sensitive, and whose
// submission answers the company only.
func clearingHarness(t *testing.T) (*harness, CreateRequest) {
	t.Helper()
	h := newHarness(t)
	h.r.tickets = newTicketsRequiring(t, true, h.reader, `{"reusable": ["`+companyQ+`", "`+topicsQ+`"]}`)
	h.cancelledInCvent()
	req := h.request("key-1")
	req.Submission.Answers = []cvent.Answer{{QuestionID: companyQ, Values: []string{"Acme"}}}
	return h, req
}

func TestRefusedClearsAreDroppedReusableFirst(t *testing.T) {
	company := cvent.Answer{QuestionID: companyQ, Values: []string{"Acme"}}
	diet := cvent.Answer{QuestionID: dietQ, Values: []string{}}
	topics := cvent.Answer{QuestionID: topicsQ, Values: []string{}}
	for name, tc := range map[string]struct {
		refused []string
		sent    [][]cvent.Answer
	}{
		"every clear taken": {sent: [][]cvent.Answer{{company, diet, topics}}},
		"a reusable question refused: the sensitive one is still cleared": {
			refused: []string{topicsQ},
			sent:    [][]cvent.Answer{{company, diet, topics}, {company, diet}},
		},
		"the sensitive question refused: nothing is cleared": {
			refused: []string{dietQ},
			sent:    [][]cvent.Answer{{company, diet, topics}, {company, diet}, {company}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, req := clearingHarness(t)
			h.writer.reacceptRefusesClear = tc.refused

			a, err := h.r.Register(context.Background(), who, req)

			require.NoError(t, err)
			assert.Equal(t, attempts.StateAwaitingConfirmation, a.State)
			assert.Equal(t, attendee, a.AttendeeID)
			var sent [][]cvent.Answer
			for _, x := range h.writer.reaccepts {
				sent = append(sent, x.Answers)
			}
			assert.Equal(t, tc.sent, sent)
		})
	}
}

func TestOnlyRefusedValuesAreSentAgain(t *testing.T) {
	for name, tc := range map[string]struct {
		err   error
		sends int
		code  string
	}{
		"values refused every time": {
			err:   &cvent.Error{Reason: cvent.ReasonRejected, Status: http.StatusUnprocessableEntity},
			sends: 3, code: CodeReregistrationRefused,
		},
		"not its values": {
			err:   &cvent.Error{Reason: cvent.ReasonNotFound, Status: http.StatusNotFound},
			sends: 1, code: CodeCventRejected,
		},
		"the outcome unknown": {err: &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}, sends: 1},
	} {
		t.Run(name, func(t *testing.T) {
			h, req := clearingHarness(t)
			h.writer.reacceptErr = tc.err

			a, err := h.r.Register(context.Background(), who, req)

			require.NoError(t, err)
			assert.Len(t, h.writer.reaccepts, tc.sends)
			assert.Equal(t, tc.code, a.ErrorCode)
			if tc.code == "" {
				assert.Equal(t, attempts.StateAwaitingConfirmation, a.State, "an unknown outcome is read back, never sent again")
			}
		})
	}
}

func TestWithoutReusableQuestionsEveryClearIsSensitive(t *testing.T) {
	h := newHarness(t)
	h.cancelledInCvent()
	h.writer.reacceptRefusesClear = []string{topicsQ}

	a := h.register(t, "key-1")

	assert.Equal(t, attempts.StateAwaitingConfirmation, a.State)
	require.Len(t, h.writer.reaccepts, 2, "every question is hidden on edit, so that set is the first again; topics names no sensitive topic, so that set is the answers alone")
	assert.Equal(t, []cvent.Answer{
		{QuestionID: companyQ, Values: []string{"Acme"}},
		{QuestionID: dietQ, Values: []string{"Vegetarian"}},
	}, h.writer.reaccepts[1].Answers)
}

func TestAReusableQuestionNamingASensitiveTopicIsStillCleared(t *testing.T) {
	h, req := clearingHarness(t)
	h.r.tickets = newTicketsRequiring(t, true, h.reader, `{"reusable": ["`+companyQ+`", "`+dietQ+`", "`+topicsQ+`"]}`)
	h.writer.reacceptRefusesClear = []string{topicsQ}

	_, err := h.r.Register(context.Background(), who, req)

	require.NoError(t, err)
	require.Len(t, h.writer.reaccepts, 2)
	assert.Equal(t, []cvent.Answer{
		{QuestionID: companyQ, Values: []string{"Acme"}},
		{QuestionID: dietQ, Values: []string{}},
	}, h.writer.reaccepts[1].Answers, "the edit form hides it, so it is cleared with the sensitive ones")
}

func TestAQuestionNotListedAsReusableIsStillCleared(t *testing.T) {
	h, req := clearingHarness(t)
	h.r.tickets = newTicketsRequiring(t, true, h.reader, `{"reusable": ["`+companyQ+`"]}`)
	req.Submission.Answers = []cvent.Answer{{QuestionID: dietQ, Values: []string{"Vegetarian"}}}
	h.writer.reacceptRefusesClear = []string{companyQ}

	_, err := h.r.Register(context.Background(), who, req)

	require.NoError(t, err)
	require.Len(t, h.writer.reaccepts, 2)
	assert.Equal(t, []cvent.Answer{
		{QuestionID: dietQ, Values: []string{"Vegetarian"}},
		{QuestionID: topicsQ, Values: []string{}},
	}, h.writer.reaccepts[1].Answers, "the edit form hides an answer not listed as reusable, so it is cleared with the sensitive ones")
}

func TestWithoutReusableQuestionsATopicNamedSensitiveIsStillCleared(t *testing.T) {
	company := cvent.Answer{QuestionID: companyQ, Values: []string{"Acme"}}
	diet := cvent.Answer{QuestionID: dietQ, Values: []string{}}
	topics := cvent.Answer{QuestionID: topicsQ, Values: []string{}}
	for name, tc := range map[string]struct {
		refused []string
		sent    [][]cvent.Answer
	}{
		// Every question is hidden on edit, so clearing the hidden ones is
		// the first set again, and is not sent.
		"another question refused: the one naming a sensitive topic is still cleared": {
			refused: []string{topicsQ},
			sent:    [][]cvent.Answer{{company, diet, topics}, {company, diet}},
		},
		"the one naming a sensitive topic refused: nothing is cleared": {
			refused: []string{dietQ},
			sent:    [][]cvent.Answer{{company, diet, topics}, {company, diet}, {company}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, req := clearingHarness(t)
			h.r.tickets = newTicketsRequiring(t, true, h.reader, `{}`)
			h.writer.reacceptRefusesClear = tc.refused

			a, err := h.r.Register(context.Background(), who, req)

			require.NoError(t, err)
			assert.Equal(t, attempts.StateAwaitingConfirmation, a.State)
			var sent [][]cvent.Answer
			for _, x := range h.writer.reaccepts {
				sent = append(sent, x.Answers)
			}
			assert.Equal(t, tc.sent, sent)
		})
	}
}

func TestClearingsGoFromEveryQuestionToNone(t *testing.T) {
	q := func(id, text string) cvent.Question {
		return cvent.Question{ID: id, Text: text, Type: "OpenEndedTextOneLine"}
	}
	const answeredQ, reusableQ, hiddenQ, sensitiveQ = companyQ, topicsQ, "d4444444-4444-4444-8444-444444444444", dietQ
	questions := []cvent.Question{q(answeredQ, "Company"), q(reusableQ, "Topics"), q(hiddenQ, "Hotel"),
		q(sensitiveQ, "Dietary needs")}
	answers := []cvent.Answer{{QuestionID: answeredQ, Values: []string{"Acme"}}}
	cleared := func(ids ...string) []cvent.Answer {
		out := slices.Clone(answers)
		for _, id := range ids {
			out = append(out, cvent.Answer{QuestionID: id, Values: []string{}})
		}
		return out
	}

	got := clearings(questions, []string{answeredQ, reusableQ, sensitiveQ}, answers)

	assert.Equal(t, [][]cvent.Answer{
		cleared(reusableQ, hiddenQ, sensitiveQ),
		cleared(hiddenQ, sensitiveQ),
		cleared(sensitiveQ),
		answers,
	}, got, "every question, then those hidden on edit (a sensitive topic even if listed as reusable), "+
		"then those naming a sensitive topic, then none")
	for i := 1; i < len(got); i++ {
		for _, a := range got[i] {
			assert.Contains(t, got[i-1], a, "each set clears a subset of the one before it")
		}
	}
}

// answered records the cancelled attendee's answers as the screening lists
// them: the questions holding one.
func (h *harness) answered(questions ...string) {
	h.writer.mu.Lock()
	defer h.writer.mu.Unlock()
	a := &h.writer.attendees[contactID][0]
	a.AnswersRead, a.AnsweredQuestions = true, questions
}

func TestOnlyQuestionsHoldingAnAnswerAreCleared(t *testing.T) {
	company := cvent.Answer{QuestionID: companyQ, Values: []string{"Acme"}}
	diet := cvent.Answer{QuestionID: dietQ, Values: []string{}}
	topics := cvent.Answer{QuestionID: topicsQ, Values: []string{}}
	for name, tc := range map[string]struct {
		answered []string
		refused  []string
		sent     [][]cvent.Answer
	}{
		"a blank question Cvent will not clear is not sent: one write, as on LF's test event": {
			answered: []string{companyQ, strings.ToUpper(topicsQ)}, refused: []string{dietQ},
			sent: [][]cvent.Answer{{company, topics}},
		},
		"no answer held counts as unknown: every question is cleared, stepping down": {
			answered: nil, refused: []string{dietQ},
			sent: [][]cvent.Answer{{company, diet, topics}, {company, diet}, {company}},
		},
		"every question answered: each is cleared": {
			answered: []string{companyQ, dietQ, topicsQ},
			sent:     [][]cvent.Answer{{company, diet, topics}},
		},
		"an answer Cvent will not clear still steps down": {
			answered: []string{dietQ, topicsQ}, refused: []string{dietQ},
			sent: [][]cvent.Answer{{company, diet, topics}, {company, diet}, {company}},
		},
		"an answer to a question no longer on the form is not sent": {
			answered: []string{"99999999-9999-4999-8999-999999999999"},
			sent:     [][]cvent.Answer{{company}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, req := clearingHarness(t)
			h.answered(tc.answered...)
			h.writer.reacceptRefusesClear = tc.refused

			a, err := h.r.Register(context.Background(), who, req)

			require.NoError(t, err)
			assert.Equal(t, attempts.StateAwaitingConfirmation, a.State)
			var sent [][]cvent.Answer
			for _, x := range h.writer.reaccepts {
				sent = append(sent, x.Answers)
			}
			assert.Equal(t, tc.sent, sent)
		})
	}
}

func TestAnswersNotReadClearEveryUnansweredQuestion(t *testing.T) {
	h, req := clearingHarness(t)
	h.writer.mu.Lock()
	h.writer.attendees[contactID][0].AnsweredQuestions = []string{topicsQ}
	h.writer.mu.Unlock()

	_, err := h.r.Register(context.Background(), who, req)

	require.NoError(t, err)
	require.Len(t, h.writer.reaccepts, 1)
	assert.Equal(t, []cvent.Answer{
		{QuestionID: companyQ, Values: []string{"Acme"}},
		{QuestionID: dietQ, Values: []string{}},
		{QuestionID: topicsQ, Values: []string{}},
	}, h.writer.reaccepts[0].Answers, "without the answers, a question may hold one: each is cleared")
}

func TestToClear(t *testing.T) {
	questions := []cvent.Question{{ID: companyQ}, {ID: dietQ}, {ID: topicsQ}}

	assert.Equal(t, questions, toClear(questions, cvent.Attendee{}), "answers unknown: every question")
	assert.Equal(t, questions, toClear(questions, cvent.Attendee{AnsweredQuestions: []string{dietQ}}),
		"answers listed but not read: every question")
	assert.Equal(t, questions, toClear(questions, cvent.Attendee{AnswersRead: true}),
		"answers read with none held, as an empty list an account may return: every question")
	got := toClear(questions, cvent.Attendee{AnswersRead: true, AnsweredQuestions: []string{strings.ToUpper(dietQ)}})
	assert.Equal(t, []cvent.Question{{ID: dietQ}}, got)
	assert.Equal(t, []cvent.Question{{ID: companyQ}, {ID: dietQ}, {ID: topicsQ}}, questions, "the form's questions are not changed")
}
