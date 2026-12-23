// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

const (
	cancelReasonQ = "d4444444-4444-4444-8444-444444444444"
	otherTypeQ    = "e5555555-5555-4555-8555-555555555555"
	countryQ      = "f6666666-6666-4666-8666-666666666666"
)

// shownConfig lists the registration form's questions, out of Cvent's order
// and in another letter case, with the diet question required.
const shownConfig = `{
	"shown": ["C3333333-3333-4333-8333-333333333333", "b2222222-2222-4222-8222-222222222222"],
	"required": ["b2222222-2222-4222-8222-222222222222"]
}`

// newShownFake is an event that also has a cancellation question, another
// registration type's question and one the contact already answers.
func newShownFake() *fakeCvent {
	fake := newFormFake()
	q := fake.questions
	fake.questions = []cvent.Question{
		{ID: cancelReasonQ, Text: "Reason for cancellation", Type: "OpenEndedTextOneLine"},
		q[1],
		{ID: otherTypeQ, Text: "Speaker phone number", Type: "OpenEndedTextOneLine"},
		q[2],
		{ID: countryQ, Text: "Country", Type: "OpenEndedTextOneLine"},
	}
	return fake
}

func questionIDs(questions []cvent.Question) []string {
	out := make([]string, 0, len(questions))
	for _, q := range questions {
		out = append(out, q.ID)
	}
	return out
}

func TestFormAsksOnlyTheShownQuestionsInCventsOrder(t *testing.T) {
	fake := newShownFake()

	form, err := newTicketsRequiring(t, true, fake, shownConfig).Form(context.Background(), eventUID)

	require.NoError(t, err)
	assert.Equal(t, []string{dietQ, topicsQ}, questionIDs(form.Questions))
	assert.Equal(t, []string{dietQ}, form.Required, "a required question stays required")
	assert.Len(t, fake.questions, 5, "the shared read is not modified")
}

func TestWithoutAShownListEveryQuestionIsAsked(t *testing.T) {
	fake := newShownFake()

	form, err := newTickets(t, true, fake).Form(context.Background(), eventUID)

	require.NoError(t, err)
	assert.Equal(t, fake.questions, form.Questions)
}

func TestAnEmptyShownListAsksNoQuestion(t *testing.T) {
	form, err := newTicketsRequiring(t, true, newShownFake(), `{"shown": []}`).Form(context.Background(), eventUID)

	require.NoError(t, err)
	assert.Empty(t, form.Questions)
}

func TestAnUnsupportedQuestionNotShownDoesNotBlockTheForm(t *testing.T) {
	fake := newShownFake()
	fake.questions[0].Type = "FileUpload"

	_, err := newTicketsRequiring(t, true, fake, shownConfig).Form(context.Background(), eventUID)

	require.NoError(t, err)
}

func TestAShownQuestionCventNoLongerHasMakesTheFormUnavailable(t *testing.T) {
	fake := newShownFake()
	fake.questions = fake.questions[:2] // without the topics question

	_, err := newTicketsRequiring(t, true, fake, shownConfig).Form(context.Background(), eventUID)

	assert.Equal(t, ReasonFormConfigMismatch, reason(t, err))
}

func TestASubmissionIsCheckedAgainstTheShownQuestions(t *testing.T) {
	tickets := newTicketsRequiring(t, true, newShownFake(), shownConfig)
	form, err := tickets.Form(context.Background(), eventUID)
	require.NoError(t, err)
	sub := Submission{
		RegistrationTypeID: attendeeType, AdmissionItemID: itemID, FormRevision: form.Revision,
		Answers: []cvent.Answer{{QuestionID: dietQ, Values: []string{"None"}}},
	}

	selection, _, err := tickets.CheckSubmission(context.Background(), eventUID, sub)
	require.NoError(t, err)
	assert.Equal(t, []string{dietQ, topicsQ}, questionIDs(selection.Questions),
		"so a re-acceptance clears no question the person was not asked")

	sub.Answers = append(sub.Answers, cvent.Answer{QuestionID: countryQ, Values: []string{"FR"}})
	_, _, err = tickets.CheckSubmission(context.Background(), eventUID, sub)
	assert.ErrorContains(t, err, "is not on this event's form")
}

func TestRevisionChangesWithTheShownQuestions(t *testing.T) {
	fake := newShownFake()
	revision := func(config string) string {
		form, err := newTicketsRequiring(t, true, fake, config).Form(context.Background(), eventUID)
		require.NoError(t, err)
		return form.Revision
	}

	assert.NotEqual(t, revision(`{}`), revision(shownConfig))
	assert.NotEqual(t, revision(shownConfig), revision(`{
		"shown": ["b2222222-2222-4222-8222-222222222222"],
		"required": ["b2222222-2222-4222-8222-222222222222"]
	}`))
}

func TestTheEditFormAsksOnlyTheShownQuestions(t *testing.T) {
	h, a := newEditHarness(t)
	h.r.tickets = newTicketsRequiring(t, true, h.reader,
		`{"shown": ["`+companyQ+`", "`+dietQ+`"], "required": ["`+companyQ+`"], "reusable": ["`+companyQ+`"]}`)

	form, err := h.r.EditForm(context.Background(), lfid, a.UID)

	require.NoError(t, err)
	assert.Equal(t, []string{companyQ, dietQ}, questionIDs(form.Questions))
	assert.Equal(t, []string{dietQ}, form.Sensitive, "a question not asked is not listed as hidden")
	assert.NotEqual(t, h.revision(), form.Revision)

	_, err = h.r.Edit(context.Background(), lfid, a.UID,
		Edit{FormRevision: form.Revision, Answers: []cvent.Answer{{QuestionID: topicsQ, Values: []string{"AI"}}}})
	assert.ErrorContains(t, err, "is not on this event's form")
	assert.Empty(t, h.writer.answerUpdates)
}
