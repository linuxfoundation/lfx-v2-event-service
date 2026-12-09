// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

// editQuestions requires the company and lets the edit form show it and the
// topics; the dietary question is sensitive.
const editQuestions = `{"required": ["` + companyQ + `"], "reusable": ["` + companyQ + `", "` + topicsQ + `"]}`

// newEditHarness is newHarness with editQuestions, a confirmed registration
// and its answers in Cvent, and a fast read-back.
func newEditHarness(t *testing.T) (*harness, *attempts.Attempt) {
	t.Helper()
	h := newHarness(t)
	a := h.confirmedRegistration(t)
	h.r.tickets = newTicketsRequiring(t, true, h.reader, editQuestions)
	h.writer.mu.Lock()
	h.writer.answers[attendee] = []cvent.Answer{
		{QuestionID: companyQ, Values: []string{"Acme"}},
		{QuestionID: dietQ, Values: []string{"Vegetarian"}},
	}
	h.writer.mu.Unlock()
	fastReadBack(t, 3)
	return h, a
}

func fastReadBack(t *testing.T, tries int) {
	t.Helper()
	saved := editReadBack
	editReadBack.tries, editReadBack.every = tries, time.Millisecond
	t.Cleanup(func() { editReadBack = saved })
}

func (h *harness) revision() string {
	return Revision(h.reader.questions, []string{companyQ}, nil)
}

func (h *harness) edit(t *testing.T, uid string, answers ...cvent.Answer) (*attempts.Attempt, error) {
	t.Helper()
	return h.r.Edit(context.Background(), lfid, uid, Edit{FormRevision: h.revision(), Answers: answers})
}

func TestTheEditFormShowsOnlyReusableAnswers(t *testing.T) {
	h, a := newEditHarness(t)
	h.writer.mu.Lock()
	h.writer.answers[attendee] = append(h.writer.answers[attendee],
		cvent.Answer{QuestionID: strings.ToUpper(topicsQ), Values: []string{"AI", "Kubernetes"}})
	h.writer.mu.Unlock()

	form, err := h.r.EditForm(context.Background(), lfid, a.UID)

	require.NoError(t, err)
	assert.Equal(t, a.UID, form.Attempt.UID)
	assert.Equal(t, h.revision(), form.Revision, "the same revision a submission form has")
	assert.Equal(t, h.reader.questions, form.Questions)
	assert.Equal(t, []string{companyQ}, form.Required)
	assert.Equal(t, []cvent.Answer{
		{QuestionID: companyQ, Values: []string{"Acme"}},
		{QuestionID: topicsQ, Values: []string{"AI", "Kubernetes"}},
	}, form.Answers, "spelled as the question, in the form's order")
	assert.Equal(t, []string{dietQ}, form.Sensitive, "the dietary answer is never read back")
	assert.Empty(t, h.writer.answerUpdates)
}

func TestTheEditFormLeavesOutAnEmptyAnswer(t *testing.T) {
	h, a := newEditHarness(t)
	h.writer.mu.Lock()
	h.writer.answers[attendee] = []cvent.Answer{{QuestionID: companyQ, Values: []string{}}}
	h.writer.mu.Unlock()

	form, err := h.r.EditForm(context.Background(), lfid, a.UID)

	require.NoError(t, err)
	assert.Empty(t, form.Answers)
}

func TestAnEditFormFromAnInconsistentQuestionReadIsNotTrusted(t *testing.T) {
	h, a := newEditHarness(t)
	h.reader.questions = append(h.reader.questions, h.reader.questions[2])

	_, err := h.r.EditForm(context.Background(), lfid, a.UID)

	var upstream *UpstreamError
	require.ErrorAs(t, err, &upstream)
}

func TestAnEditSendsTheTicketCventHolds(t *testing.T) {
	h, a := newEditHarness(t)
	const heldItem = "1e1e1e1e-0000-4000-8000-000000000001"
	h.inCvent(func(at *cvent.Attendee) { at.AdmissionItemID = heldItem })

	_, err := h.edit(t, a.UID, cvent.Answer{QuestionID: dietQ, Values: []string{"None"}})

	require.NoError(t, err)
	require.Len(t, h.writer.answerUpdates, 1)
	assert.Equal(t, heldItem, h.writer.answerUpdates[0].AdmissionItemID)
}

func TestAClearIsNotTakenAsShownWhenTheReadBackFails(t *testing.T) {
	h, a := newEditHarness(t)
	reads := 0
	h.writer.onAnswerRead = func(f *fakeWriter) {
		reads++
		if reads > 1 {
			f.answersErr = &cvent.Error{Reason: cvent.ReasonServerError, Status: 503}
		}
	}

	_, err := h.edit(t, a.UID, cvent.Answer{QuestionID: dietQ})

	require.ErrorIs(t, err, ErrEditUnconfirmed, "a failed read shows no answers, which is not a clear")
}

func TestWithoutReusableQuestionsEveryAnswerIsHidden(t *testing.T) {
	h, a := newEditHarness(t)
	h.r.tickets = newTickets(t, true, h.reader)

	form, err := h.r.EditForm(context.Background(), lfid, a.UID)

	require.NoError(t, err)
	assert.Empty(t, form.Answers)
	assert.Equal(t, []string{companyQ, dietQ, topicsQ}, form.Sensitive)
}

func TestAnEditIsSentToCventAndReadBack(t *testing.T) {
	h, a := newEditHarness(t)
	h.writer.answerLag = 1

	got, err := h.edit(t, a.UID,
		cvent.Answer{QuestionID: dietQ, Values: []string{"None"}},
		cvent.Answer{QuestionID: topicsQ, Values: []string{"Kubernetes", "AI"}})

	require.NoError(t, err)
	assert.Equal(t, a.UID, got.UID)
	assert.Equal(t, attempts.StateConfirmed, got.State)
	require.Len(t, h.writer.answerUpdates, 1, "sent once")
	assert.Equal(t, cvent.AnswerUpdate{
		AttendeeID: attendee, EventID: cventEventID, ContactID: contactID, AdmissionItemID: itemID,
		RegistrationTypeID: attendeeType,
		Answers: []cvent.Answer{
			{QuestionID: dietQ, Values: []string{"None"}},
			{QuestionID: topicsQ, Values: []string{"Kubernetes", "AI"}},
		},
	}, h.writer.answerUpdates[0])
	assert.Equal(t, []cvent.Answer{
		{QuestionID: companyQ, Values: []string{"Acme"}},
		{QuestionID: dietQ, Values: []string{"None"}},
		{QuestionID: topicsQ, Values: []string{"Kubernetes", "AI"}},
	}, h.writer.answers[attendee], "the company, left out, is kept")
	assert.Equal(t, 3, h.writer.answerReads, "read before, then twice back")
	assert.Equal(t, attempts.StateConfirmed, h.attempt(t, a.UID).State, "nothing is recorded")
}

func TestAnEditClearsAnOptionalQuestion(t *testing.T) {
	h, a := newEditHarness(t)

	_, err := h.edit(t, a.UID, cvent.Answer{QuestionID: strings.ToUpper(dietQ), Values: nil})

	require.NoError(t, err)
	require.Len(t, h.writer.answerUpdates, 1)
	assert.Equal(t, []cvent.Answer{{QuestionID: dietQ, Values: []string{}}}, h.writer.answerUpdates[0].Answers)
	assert.Equal(t, []cvent.Answer{{QuestionID: companyQ, Values: []string{"Acme"}}}, h.writer.answers[attendee])
}

func TestAnEditIsCheckedAgainstAFreshFormBeforeAnythingIsRead(t *testing.T) {
	for name, tc := range map[string]struct {
		edit    Edit
		wantErr error
	}{
		"no revision":  {edit: Edit{Answers: []cvent.Answer{{QuestionID: dietQ, Values: []string{"None"}}}}},
		"no answers":   {edit: Edit{FormRevision: "rev"}},
		"bad question": {edit: Edit{FormRevision: "rev", Answers: []cvent.Answer{{QuestionID: "diet", Values: []string{"None"}}}}},
		"twice": {edit: Edit{FormRevision: "rev", Answers: []cvent.Answer{
			{QuestionID: dietQ, Values: []string{"None"}}, {QuestionID: strings.ToUpper(dietQ)}}}},
		"empty value": {edit: Edit{FormRevision: "rev", Answers: []cvent.Answer{{QuestionID: dietQ, Values: []string{" "}}}}},
		"too long":    {edit: Edit{FormRevision: "rev", Answers: []cvent.Answer{{QuestionID: companyQ, Values: []string{strings.Repeat("x", maxAnswerValueLength+1)}}}}},
		"not utf-8":   {edit: Edit{FormRevision: "rev", Answers: []cvent.Answer{{QuestionID: companyQ, Values: []string{"\xff"}}}}},
		"stale form": {edit: Edit{FormRevision: "rev", Answers: []cvent.Answer{{QuestionID: dietQ, Values: []string{"None"}}}},
			wantErr: ErrFormChanged},
		"not a choice":   {edit: Edit{Answers: []cvent.Answer{{QuestionID: dietQ, Values: []string{"Vegan"}}}}},
		"not on form":    {edit: Edit{Answers: []cvent.Answer{{QuestionID: attendee, Values: []string{"x"}}}}},
		"clear unknown":  {edit: Edit{Answers: []cvent.Answer{{QuestionID: attendee}}}},
		"clear required": {edit: Edit{Answers: []cvent.Answer{{QuestionID: strings.ToUpper(companyQ), Values: []string{}}}}},
	} {
		t.Run(name, func(t *testing.T) {
			h, a := newEditHarness(t)
			if tc.edit.FormRevision == "" && name != "no revision" {
				tc.edit.FormRevision = h.revision()
			}
			calls := h.writer.calls.Load()

			_, err := h.r.Edit(context.Background(), lfid, a.UID, tc.edit)

			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			} else {
				var invalidErr *InvalidRequestError
				require.ErrorAs(t, err, &invalidErr)
				assert.NotContains(t, invalidErr.Error(), "Vegan", "a value is never echoed")
			}
			assert.Equal(t, calls, h.writer.calls.Load(), "Cvent's attendee is not read")
		})
	}
}

func TestOnlyTheOwnersConfirmedRegistrationMadeHereIsEdited(t *testing.T) {
	answer := cvent.Answer{QuestionID: dietQ, Values: []string{"None"}}
	t.Run("someone else's", func(t *testing.T) {
		h, a := newEditHarness(t)
		calls := h.writer.calls.Load()
		_, err := h.r.Edit(context.Background(), "asmith", a.UID, Edit{FormRevision: h.revision(), Answers: []cvent.Answer{answer}})
		require.ErrorIs(t, err, ErrNotOwner)
		_, err = h.r.EditForm(context.Background(), "asmith", a.UID)
		require.ErrorIs(t, err, ErrNotOwner)
		assert.Equal(t, calls, h.writer.calls.Load())
	})
	t.Run("not confirmed", func(t *testing.T) {
		h := newHarness(t)
		fastReadBack(t, 3)
		a := h.register(t, "key-1")
		require.NotEqual(t, attempts.StateConfirmed, a.State)
		_, err := h.edit(t, a.UID, answer)
		var ee *EditError
		require.ErrorAs(t, err, &ee)
		assert.Equal(t, CodeNotEditable, ee.Code)
		assert.Equal(t, eventUID, ee.EventUID)
		assert.Empty(t, h.writer.answerUpdates)
	})
	t.Run("made in Cvent", func(t *testing.T) {
		h := newHarness(t)
		h.madeInCventFor(lfid, nil)
		require.Equal(t, WebhookLinked, h.external(t, "InviteeOrGuestAccepted"))
		a, err := h.store.ByAttendee(context.Background(), madeInCvent)
		require.NoError(t, err)
		calls := h.writer.calls.Load()
		_, err = h.r.EditForm(context.Background(), lfid, a.UID)
		var ee *EditError
		require.ErrorAs(t, err, &ee)
		assert.Equal(t, CodeEditInCvent, ee.Code)
		assert.Equal(t, calls, h.writer.calls.Load())
	})
	t.Run("event switched off", func(t *testing.T) {
		h, a := newEditHarness(t)
		h.r.tickets = newTickets(t, false, h.reader)
		_, err := h.edit(t, a.UID, answer)
		var ee *EditError
		require.ErrorAs(t, err, &ee)
		assert.Equal(t, CodeEditInCvent, ee.Code)
		assert.Empty(t, h.writer.answerUpdates)
	})
	t.Run("event closed", func(t *testing.T) {
		h, a := newEditHarness(t)
		h.reader.event.Status = "Completed"
		_, err := h.edit(t, a.UID, answer)
		var ee *EditError
		require.ErrorAs(t, err, &ee)
		assert.Equal(t, CodeEditInCvent, ee.Code)
		assert.Empty(t, h.writer.answerUpdates)
	})
	t.Run("unknown", func(t *testing.T) {
		h, _ := newEditHarness(t)
		_, err := h.edit(t, "0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b", answer)
		require.ErrorIs(t, err, attempts.ErrNotFound)
	})
}

func TestARegistrationCventNoLongerShowsAsTheirsIsRecordedCancelledAndNotEdited(t *testing.T) {
	for name, change := range map[string]func(*cvent.Attendee){
		"cancelled in Cvent":       func(at *cvent.Attendee) { at.Status = "Cancelled" },
		"moved to another contact": func(at *cvent.Attendee) { at.ContactID = "c7c7c7c7-0000-4000-8000-000000000007" },
	} {
		t.Run(name, func(t *testing.T) {
			h, a := newEditHarness(t)
			h.inCvent(change)

			_, err := h.edit(t, a.UID, cvent.Answer{QuestionID: dietQ, Values: []string{"None"}})

			var ee *EditError
			require.ErrorAs(t, err, &ee)
			assert.Equal(t, CodeNotEditable, ee.Code)
			assert.Empty(t, h.writer.answerUpdates)
			assert.Equal(t, attempts.StateCancelled, h.attempt(t, a.UID).State)
		})
	}
}

func TestNothingIsEditedWhenCventCannotShowTheRegistrationAsTheirs(t *testing.T) {
	for name, tc := range map[string]struct {
		change  func(*harness)
		wantErr error
		code    string
	}{
		"unavailable": {change: func(h *harness) {
			h.writer.answersErr = &cvent.Error{Reason: cvent.ReasonServerError, Status: 503}
		}},
		"not found": {change: func(h *harness) {
			h.writer.mu.Lock()
			delete(h.writer.byID, attendee)
			h.writer.mu.Unlock()
		}, wantErr: ErrRegistrationUnconfirmed},
		"no contact shown": {change: func(h *harness) {
			h.inCvent(func(at *cvent.Attendee) { at.ContactID = "" })
		}, wantErr: ErrRegistrationUnconfirmed},
		"another event": {change: func(h *harness) {
			h.inCvent(func(at *cvent.Attendee) { at.EventID = "0e0e0e0e-0000-4000-8000-000000000000" })
		}, wantErr: ErrRegistrationUnconfirmed},
		"not accepted": {change: func(h *harness) {
			h.inCvent(func(at *cvent.Attendee) { at.Status = "Pending Approval" })
		}, code: CodeEditInCvent},
		"no registration type shown": {change: func(h *harness) {
			h.inCvent(func(at *cvent.Attendee) { at.RegistrationTypeID = "" })
		}, wantErr: ErrRegistrationUnconfirmed},
		"no admission item shown": {change: func(h *harness) {
			h.inCvent(func(at *cvent.Attendee) { at.AdmissionItemID = "" })
		}, wantErr: ErrRegistrationUnconfirmed},
	} {
		t.Run(name, func(t *testing.T) {
			h, a := newEditHarness(t)
			tc.change(h)

			_, err := h.edit(t, a.UID, cvent.Answer{QuestionID: dietQ, Values: []string{"None"}})

			require.Error(t, err)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			}
			if tc.code != "" {
				var ee *EditError
				require.ErrorAs(t, err, &ee)
				assert.Equal(t, tc.code, ee.Code)
			}
			assert.Empty(t, h.writer.answerUpdates)
			assert.Equal(t, attempts.StateConfirmed, h.attempt(t, a.UID).State)
		})
	}
}

func TestAnEditCventRefusesSendsThePersonToCvent(t *testing.T) {
	for name, refusal := range map[string]error{
		"rejected":      &cvent.Error{Reason: cvent.ReasonRejected, Status: 400},
		"invalid input": &cvent.Error{Reason: cvent.ReasonInvalidInput},
		"forbidden":     &cvent.Error{Reason: cvent.ReasonForbidden, Status: 403},
	} {
		t.Run(name, func(t *testing.T) {
			h, a := newEditHarness(t)
			h.writer.updateErr = refusal

			_, err := h.edit(t, a.UID, cvent.Answer{QuestionID: dietQ, Values: []string{"None"}})

			var ee *EditError
			require.ErrorAs(t, err, &ee)
			assert.Equal(t, CodeEditInCvent, ee.Code)
			assert.Equal(t, 1, h.writer.answerReads, "not read back")
		})
	}
}

func TestAnEditNotSentForAnOutageIsReturnedAsIs(t *testing.T) {
	h, a := newEditHarness(t)
	outage := &cvent.Error{Reason: cvent.ReasonRateLimited, Status: 429}
	h.writer.updateErr = outage

	_, err := h.edit(t, a.UID, cvent.Answer{QuestionID: dietQ, Values: []string{"None"}})

	require.ErrorIs(t, err, outage)
	assert.Equal(t, 1, h.writer.answerReads, "not read back")
}

func TestAnEditWhoseOutcomeIsUnknownIsReadBack(t *testing.T) {
	h, a := newEditHarness(t)
	h.writer.updateErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	h.writer.updateApplied = true

	_, err := h.edit(t, a.UID, cvent.Answer{QuestionID: dietQ, Values: []string{"None"}})

	require.NoError(t, err)
}

func TestAnEditCventDoesNotShowInTimeIsUnconfirmed(t *testing.T) {
	for name, tc := range map[string]struct {
		change  func(*fakeWriter)
		timeout time.Duration
		budget  time.Duration
	}{
		"lagging":      {change: func(f *fakeWriter) { f.answerLag = 5 }},
		"not applied":  {change: func(f *fakeWriter) { f.updateErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown} }},
		"request ends": {change: func(f *fakeWriter) { f.answerLag = 1 << 20 }, timeout: 50 * time.Millisecond},
		"budget spent": {change: func(f *fakeWriter) { f.answerLag = 1 << 20 }, budget: 50 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			h, a := newEditHarness(t)
			tc.change(h.writer)
			ctx := context.Background()
			if tc.budget > 0 {
				fastReadBack(t, 1<<20)
				editReadBack.budget = tc.budget
			}
			if tc.timeout > 0 {
				fastReadBack(t, 1<<20)
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.timeout)
				defer cancel()
			}

			start := time.Now()
			_, err := h.r.Edit(ctx, lfid, a.UID, Edit{FormRevision: h.revision(),
				Answers: []cvent.Answer{{QuestionID: dietQ, Values: []string{"None"}}}})

			require.ErrorIs(t, err, ErrEditUnconfirmed)
			assert.Less(t, time.Since(start), 2*time.Second, "bounded")
			assert.Len(t, h.writer.answerUpdates, 1, "never sent again")
			assert.Less(t, h.writer.answerReads, 1000, "the read-back stops when its time is up")
			if tc.timeout == 0 && tc.budget == 0 {
				assert.Equal(t, 1+editReadBack.tries, h.writer.answerReads, "read before, then each try")
			}
		})
	}
}

func TestAReadBackThatFailsIsTriedAgain(t *testing.T) {
	h, a := newEditHarness(t)
	h.writer.answerLag = 1
	reads := 0
	h.writer.onAnswerRead = func(f *fakeWriter) {
		reads++
		if reads == 2 {
			f.answersErr = &cvent.Error{Reason: cvent.ReasonServerError, Status: 503}
		} else {
			f.answersErr = nil
		}
	}

	_, err := h.edit(t, a.UID, cvent.Answer{QuestionID: dietQ, Values: []string{"None"}})

	require.NoError(t, err)
	assert.Equal(t, 4, reads)
}

func TestReadBackComparesValuesInAnyOrderAndClearsAsAbsent(t *testing.T) {
	sent := []cvent.Answer{
		{QuestionID: topicsQ, Values: []string{"AI", "Kubernetes"}},
		{QuestionID: dietQ, Values: []string{}},
	}
	assert.True(t, applied([]cvent.Answer{{QuestionID: strings.ToUpper(topicsQ), Values: []string{"Kubernetes", "AI"}}}, sent))
	assert.True(t, applied([]cvent.Answer{{QuestionID: topicsQ, Values: []string{"AI", "Kubernetes"}},
		{QuestionID: dietQ, Values: []string{}}}, sent))
	assert.False(t, applied([]cvent.Answer{{QuestionID: topicsQ, Values: []string{"AI"}}}, sent))
	assert.False(t, applied([]cvent.Answer{{QuestionID: topicsQ, Values: []string{"AI", "Kubernetes"}},
		{QuestionID: dietQ, Values: []string{"None"}}}, sent), "not yet cleared")
	assert.False(t, applied(nil, sent))
}

func TestEditErrorsSayWhy(t *testing.T) {
	err := error(&EditError{Code: CodeEditInCvent})
	assert.Equal(t, "registration not editable: edit_in_cvent", err.Error())
	assert.False(t, errors.Is(err, ErrEditUnconfirmed))
}

func TestAnEditIsNeverSentOverACancellation(t *testing.T) {
	h, a := newEditHarness(t)
	h.writer.cancelLag = true
	_, err := h.cancel(t, a.UID)
	require.NoError(t, err)
	require.Len(t, h.writer.cancels, 1)

	_, err = h.edit(t, a.UID, cvent.Answer{QuestionID: dietQ, Values: []string{"None"}})
	var ee *EditError
	require.ErrorAs(t, err, &ee)
	assert.Equal(t, CodeNotEditable, ee.Code, "the registration is being cancelled")
	_, err = h.r.EditForm(context.Background(), lfid, a.UID)
	require.ErrorAs(t, err, &ee)
	assert.Empty(t, h.writer.answerUpdates)
}

func TestACancellationClaimedDuringTheChecksStopsTheEdit(t *testing.T) {
	h, a := newEditHarness(t)
	reads := 0
	h.writer.onAnswerRead = func(*fakeWriter) {
		reads++
		if reads == 1 {
			// As if a cancellation were claimed after the edit's checks.
			_, _, err := h.store.ClaimCancel(context.Background(), a.UID)
			require.NoError(t, err)
		}
	}

	_, err := h.edit(t, a.UID, cvent.Answer{QuestionID: dietQ, Values: []string{"None"}})

	var ee *EditError
	require.ErrorAs(t, err, &ee)
	assert.Equal(t, CodeNotEditable, ee.Code)
	assert.Empty(t, h.writer.answerUpdates)
}

func TestNoCancellationIsSentWhileAnEditIsInFlight(t *testing.T) {
	h, a := newEditHarness(t)
	claim, err := h.store.ClaimEdit(context.Background(), a.UID)
	require.NoError(t, err)

	_, err = h.cancel(t, a.UID)
	require.ErrorIs(t, err, attempts.ErrEditInProgress)
	var stateErr *StateError
	assert.NotErrorAs(t, err, &stateErr, "not a store failure")
	_, err = h.edit(t, a.UID, cvent.Answer{QuestionID: dietQ, Values: []string{"None"}})
	require.ErrorIs(t, err, attempts.ErrEditInProgress, "one edit at a time")
	assert.Empty(t, h.writer.cancels)
	assert.Empty(t, h.writer.answerUpdates)

	require.NoError(t, h.store.SettleEdit(context.Background(), a.UID, claim, true))
	h.writer.cancelLag = true
	_, err = h.cancel(t, a.UID)
	require.NoError(t, err)
	assert.Len(t, h.writer.cancels, 1)
}

func TestAnEditSettlesItsClaimByWhatCventMayStillDo(t *testing.T) {
	for name, tc := range map[string]struct {
		change     func(*fakeWriter)
		unresolved bool
		shown      bool
	}{
		"shown":   {change: func(*fakeWriter) {}, shown: true},
		"refused": {change: func(f *fakeWriter) { f.updateErr = &cvent.Error{Reason: cvent.ReasonRejected, Status: 400} }},
		"not sent": {change: func(f *fakeWriter) {
			f.updateErr = &cvent.Error{Reason: cvent.ReasonRateLimited, Status: 429}
		}},
		"not shown in time": {change: func(f *fakeWriter) { f.answerLag = 100 }, unresolved: true},
		"outcome unknown": {change: func(f *fakeWriter) {
			f.updateErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
		}, unresolved: true},
		"outcome unknown, answers already shown": {change: func(f *fakeWriter) {
			f.updateErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
			f.answers[attendee] = []cvent.Answer{{QuestionID: dietQ, Values: []string{"None"}}}
		}, unresolved: true, shown: true},
	} {
		t.Run(name, func(t *testing.T) {
			h, a := newEditHarness(t)
			tc.change(h.writer)

			_, err := h.edit(t, a.UID, cvent.Answer{QuestionID: dietQ, Values: []string{"None"}})

			if tc.shown {
				require.NoError(t, err, "Cvent shows the answers")
			} else {
				require.Error(t, err)
			}
			require.Len(t, h.writer.answerUpdates, 1)
			got := h.attempt(t, a.UID)
			assert.Empty(t, got.Progress.EditToken, "the claim ends")
			h.writer.cancelLag = true
			_, err = h.cancel(t, a.UID)
			if tc.unresolved {
				require.ErrorIs(t, err, attempts.ErrEditInProgress, "the update may still reach Cvent")
				assert.Empty(t, h.writer.cancels)
				_, err = h.edit(t, a.UID, cvent.Answer{QuestionID: dietQ, Values: []string{"None"}})
				assert.NotErrorIs(t, err, attempts.ErrEditInProgress, "the same edit may be sent again")
			} else {
				require.NoError(t, err, "a cancellation can follow at once")
				assert.Len(t, h.writer.cancels, 1)
			}
		})
	}
}

func TestAnEditSendsAndReadsBackOnlyWithinItsClaim(t *testing.T) {
	h, a := newEditHarness(t)
	fastReadBack(t, 1<<20)
	editReadBack.budget = time.Hour
	saved := editClaimWindow
	editClaimWindow = 50 * time.Millisecond
	t.Cleanup(func() { editClaimWindow = saved })
	h.writer.answerLag = 1 << 20

	start := time.Now()
	_, err := h.edit(t, a.UID, cvent.Answer{QuestionID: dietQ, Values: []string{"None"}})

	require.ErrorIs(t, err, ErrEditUnconfirmed)
	assert.Less(t, time.Since(start), 2*time.Second, "stopped at the end of the window")
	require.False(t, h.writer.updateDeadline.IsZero(), "the update has a deadline")
	assert.False(t, h.writer.updateDeadline.After(start.Add(50*time.Millisecond+time.Second)))

	editClaimWindow = saved
	editReadBack.tries, editReadBack.budget = 3, time.Second
	h.writer.mu.Lock()
	h.writer.answerLag, h.writer.pendingReads, h.writer.updateDeadline = 0, 0, time.Time{}
	h.writer.mu.Unlock()
	start = time.Now()
	_, _ = h.edit(t, a.UID, cvent.Answer{QuestionID: dietQ, Values: []string{"None"}})
	assert.WithinDuration(t, start.Add(attempts.EditLease-10*time.Second), h.writer.updateDeadline, 2*time.Second,
		"well before the claim expires")
}

func TestAnEditSendsTheRegistrationTypeCventHolds(t *testing.T) {
	h, a := newEditHarness(t)
	h.inCvent(func(at *cvent.Attendee) { at.RegistrationTypeID = speakerType })

	_, err := h.edit(t, a.UID, cvent.Answer{QuestionID: dietQ, Values: []string{"None"}})

	require.NoError(t, err)
	require.Len(t, h.writer.answerUpdates, 1)
	assert.Equal(t, speakerType, h.writer.answerUpdates[0].RegistrationTypeID, "a change made in Cvent is kept")
}

func TestAnEditIsNotShownOnAnAttendeeChangedMeanwhile(t *testing.T) {
	for name, change := range map[string]func(*cvent.Attendee){
		"cancelled":   func(at *cvent.Attendee) { at.Status = "Cancelled" },
		"substituted": func(at *cvent.Attendee) { at.ContactID = "c7c7c7c7-0000-4000-8000-000000000007" },
		"moved":       func(at *cvent.Attendee) { at.EventID = "0e0e0e0e-0000-4000-8000-000000000000" },
	} {
		t.Run(name, func(t *testing.T) {
			h, a := newEditHarness(t)
			reads := 0
			h.writer.onAnswerRead = func(f *fakeWriter) {
				reads++
				if reads == 2 {
					at := f.byID[attendee]
					change(&at)
					f.byID[attendee] = at
				}
			}

			_, err := h.edit(t, a.UID, cvent.Answer{QuestionID: dietQ})

			require.ErrorIs(t, err, ErrEditUnconfirmed, "its answers no longer show the person's edit")
		})
	}
}

func TestAnEditCountsItsFormReads(t *testing.T) {
	h, a := newEditHarness(t)

	_, err := h.r.EditForm(context.Background(), lfid, a.UID)
	require.NoError(t, err)
	assert.Equal(t, opEditForm, h.reader.questionsOp.Load())

	_, err = h.edit(t, a.UID, cvent.Answer{QuestionID: dietQ, Values: []string{"None"}})
	require.NoError(t, err)
	assert.Equal(t, opEdit, h.reader.questionsOp.Load())
}

func TestAQuestionNamingASensitiveTopicIsNeverReadBackEvenIfListedAsReusable(t *testing.T) {
	h, a := newEditHarness(t)
	h.r.tickets = newTicketsRequiring(t, true, h.reader,
		`{"required": ["`+companyQ+`"], "reusable": ["`+companyQ+`", "`+dietQ+`"]}`)
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	form, err := h.r.EditForm(context.Background(), lfid, a.UID)

	require.NoError(t, err)
	assert.Equal(t, []cvent.Answer{{QuestionID: companyQ, Values: []string{"Acme"}}}, form.Answers)
	assert.Equal(t, []string{dietQ, topicsQ}, form.Sensitive)
	assert.Contains(t, logs.String(), "question_id="+dietQ)
	assert.NotContains(t, logs.String(), "Vegetarian")
}

func TestLooksSensitive(t *testing.T) {
	for text, want := range map[string]bool{
		"Do you need any accessibility accommodations?":         true,
		"Dietary restrictions":                                  true,
		"Food allergies":                                        true,
		"What are your pronouns?":                               true,
		"Gender identity":                                       true,
		"Race or ethnicity":                                     true,
		"Do you identify as part of an underrepresented group?": true,
		"Company":                           false,
		"Job function":                      false,
		"Areas of interest":                 false,
		"T-shirt size":                      false,
		"Racecar team":                      false,
		"Which races do you identify with?": true,
		"Racist incidents you have faced":   true,
		"Experiences of racism":             true,
		"Sex":                               true,
		"What is your sex?":                 true,
		"Sexes recorded":                    true,
		"Sexual orientation":                true,
		"Faith or belief":                   true,
		"Marital status":                    true,
		"Nationality":                       true,
		"Citizenship":                       true,
		"Do you need a visa letter?":        true,
		"Passport number":                   true,
		"Orientation":                       true,
		"Do you identify as queer?":         true,
		"Caste":                             true,
		"Immigration status":                true,
		"Office in Sussex?":                 false,
		"Special_dietary_needs":             true,
		"Are you from an under-represented group?": true,
		"Under represented in tech?":               true,
		"Do you identify as non-binary?":           true,
		"Do you use sign-language interpretation?": true,
		"Are you neuro-divergent?":                 true,
		"Do you consider yourself a minority?":     true,
	} {
		assert.Equal(t, want, looksSensitive(cvent.Question{Text: text}), text)
	}
	for _, code := range []string{"MEAL_PREF", "Q_ACCESSIBILITY", "attendee_dietary", "evt-allergy-2", "attendeeDiet",
		"Q7Gender", "DIVERSITY2027", "attendeeDietary", "Q_DIETARY", "Q_PRONOUNS", "RACE_ETHNICITY", "QGender", "LFPronouns", "QDIETARY", "SIGN_LANGUAGE", "UNDER_REPRESENTED", "nonBinary", "Q_SEX", "attendeeSex", "MARITAL_STATUS", "VISA_LETTER"} {
		assert.True(t, looksSensitive(cvent.Question{Text: "Question 7", Code: code}), code)
	}
	for _, code := range []string{"Q_COMPANY", "job_function", "areasOfInterest", "T_SHIRT_SIZE", "INDUSTRY"} {
		assert.False(t, looksSensitive(cvent.Question{Text: "Question 7", Code: code}), code)
	}
	assert.True(t, looksSensitive(cvent.Question{Text: "Question 7", Code: "RACECAR"}),
		"a code is matched anywhere in it: a false match only hides an answer")
}
