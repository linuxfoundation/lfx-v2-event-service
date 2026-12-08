// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

// Consent questions, as Cvent's API lists a Consent Question: a MultiChoice
// question whose only choice is the agreement (checked in the sandbox, Dec 8,
// 2026). Cvent spells these IDs in upper case.
var (
	cocQ  = strings.ToUpper("e5555555-5555-4555-8555-555555555555")
	newsQ = strings.ToUpper("f6666666-6666-4666-8666-666666666666")
)

const cocLink = "https://events.example.org/code-of-conduct"

func newConsentFake() *fakeCvent {
	fake := newFormFake()
	fake.questions = append(fake.questions,
		cvent.Question{ID: cocQ, Text: "I agree to the code of conduct", Type: "MultiChoice",
			Choices: []cvent.Choice{{ID: "c-coc", Text: "I agree"}}},
		cvent.Question{ID: newsQ, Text: "Send me news about future LF events", Type: "MultiChoice",
			Choices: []cvent.Choice{{ID: "c-news", Text: "I agree"}}})
	return fake
}

// consentConfig requires the code of conduct, linking it, and leaves the news
// opt-in optional. It names the questions in lower case.
func consentConfig(link string) string {
	return `{"required": ["` + strings.ToLower(cocQ) + `"],
		"links": {"` + strings.ToLower(cocQ) + `": "` + link + `"}}`
}

func TestFormReturnsTheConsentLinkAndMarksTheConsentRequired(t *testing.T) {
	tickets := newTicketsRequiring(t, true, newConsentFake(), consentConfig(cocLink))

	form, err := tickets.Form(context.Background(), eventUID)

	require.NoError(t, err)
	assert.Equal(t, []string{cocQ}, form.Required)
	assert.Equal(t, map[string]string{cocQ: cocLink}, form.Links, "keyed by the ID as Cvent spells it")
}

func TestRequiredConsentMustBeGiven(t *testing.T) {
	tickets := newTicketsRequiring(t, true, newConsentFake(), consentConfig(cocLink))
	sub := validSubmission(t, tickets)

	// Cvent itself registers someone who never agreed, so the service refuses.
	_, _, err := tickets.CheckSubmission(context.Background(), eventUID, sub)
	var invalidErr *InvalidRequestError
	require.ErrorAs(t, err, &invalidErr)
	assert.Contains(t, invalidErr.Message, cocQ)

	sub.Answers = append(sub.Answers, cvent.Answer{QuestionID: cocQ, Values: []string{"Yes"}})
	_, _, err = tickets.CheckSubmission(context.Background(), eventUID, sub)
	require.ErrorAs(t, err, &invalidErr, "only the agreement itself is an answer")

	sub.Answers[len(sub.Answers)-1].Values = []string{"I agree"}
	_, answers, err := tickets.CheckSubmission(context.Background(), eventUID, sub)
	require.NoError(t, err, "the news opt-in is optional")
	assert.Contains(t, answers, cvent.Answer{QuestionID: cocQ, Values: []string{"I agree"}})
}

func TestConsentLinkIsPartOfTheRevision(t *testing.T) {
	questions := newConsentFake().questions
	base := Revision(questions, nil, map[string]string{cocQ: cocLink})

	assert.Equal(t, base, Revision(questions, nil, map[string]string{strings.ToLower(cocQ): cocLink}),
		"the ID's letter case does not matter")
	assert.NotEqual(t, base, Revision(questions, nil, map[string]string{cocQ: cocLink + "-v2"}))
	assert.NotEqual(t, base, Revision(questions, nil, map[string]string{newsQ: cocLink}))
	assert.NotEqual(t, base, Revision(questions, nil, nil))

	// A submission made under the old link is asked to reload.
	fake := newConsentFake()
	sub := validSubmission(t, newTicketsRequiring(t, true, fake, consentConfig(cocLink)))
	sub.Answers = append(sub.Answers, cvent.Answer{QuestionID: cocQ, Values: []string{"I agree"}})
	_, _, err := newTicketsRequiring(t, true, fake, consentConfig(cocLink+"-v2")).
		CheckSubmission(context.Background(), eventUID, sub)
	assert.True(t, errors.Is(err, ErrFormChanged), "got %v", err)
}

func TestLinkToAQuestionNotOnTheFormMakesTheEventUnavailable(t *testing.T) {
	fake := newFormFake()
	tickets := newTicketsRequiring(t, true, fake, `{"links": {"`+strings.ToLower(cocQ)+`": "`+cocLink+`"}}`)

	_, err := tickets.Form(context.Background(), eventUID)
	assert.Equal(t, ReasonFormConfigMismatch, reason(t, err), "the form is not offered")

	_, err = tickets.CheckSelection(context.Background(), eventUID, attendeeType, itemID)
	assert.Equal(t, ReasonFormConfigMismatch, reason(t, err), "nor is a submission taken")
}
