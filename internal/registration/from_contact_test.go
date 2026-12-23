// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/profile"
)

const fromContactConfig = `{
	"shown": ["b2222222-2222-4222-8222-222222222222"],
	"from_contact": {"f6666666-6666-4666-8666-666666666666": "country_code"}
}`

func TestAQuestionTheContactAnswersIsNotAskedButIsSent(t *testing.T) {
	h := newHarness(t)
	h.reader.questions = newShownFake().questions
	h.r.tickets = newTicketsRequiring(t, true, h.reader, fromContactConfig)

	form, err := h.r.tickets.Form(context.Background(), eventUID)
	require.NoError(t, err)
	assert.Equal(t, []string{dietQ}, questionIDs(form.Questions))

	req := h.request("key-1")
	req.Submission.FormRevision, req.Submission.Answers = form.Revision, nil
	req.Contact = &ContactDetails{FirstName: "Ada", LastName: "Lovelace", CountryCode: "FR"}
	_, err = h.r.Register(context.Background(), Registrant{Principal: lfid, Email: "ada@example.org"}, req)
	require.NoError(t, err)

	require.Len(t, h.writer.attendeeCreates, 1)
	assert.Equal(t, []cvent.Answer{{QuestionID: countryQ, Values: []string{"France"}}}, h.writer.attendeeCreates[0].Answers)
}

func TestAContactAnswerFitsTheQuestion(t *testing.T) {
	choice := cvent.Question{ID: countryQ, Type: "SingleChoice", Choices: []cvent.Choice{{Text: "fr"}}}
	country := contactQuestion{question: choice, field: config.ContactCountry}

	value, ok := contactValue(country, ContactDetails{CountryCode: "FR"})
	assert.True(t, ok)
	assert.Equal(t, "fr", value, "spelled as the choice")

	value, ok = contactValue(country, ContactDetails{CountryCode: "DE"})
	assert.False(t, ok)
	assert.Empty(t, value)

	zip := contactQuestion{question: cvent.Question{Type: "OpenEndedTextOneLine"}, field: config.ContactPostalCode}
	value, ok = contactValue(zip, ContactDetails{PostalCode: "75001"})
	assert.True(t, ok)
	assert.Equal(t, "75001", value)

	upload := contactQuestion{question: cvent.Question{Type: "FileUpload"}, field: config.ContactPostalCode}
	value, ok = contactValue(upload, ContactDetails{PostalCode: "75001"})
	assert.False(t, ok, "an unsupported type is not answered")
	assert.Empty(t, value)

	value, ok = contactValue(zip, ContactDetails{})
	assert.True(t, ok)
	assert.Empty(t, value)
}

func TestAContactQuestionCventNoLongerHasMakesTheFormUnavailable(t *testing.T) {
	fake := newShownFake()
	fake.questions = fake.questions[:4] // without the country question

	_, err := newTicketsRequiring(t, true, fake, fromContactConfig).Form(context.Background(), eventUID)

	assert.Equal(t, ReasonFormConfigMismatch, reason(t, err))
}

func TestContactAnswersUseTheProfileReadForTheNewContact(t *testing.T) {
	h := newHarness(t)
	h.reader.questions = newShownFake().questions
	h.r.tickets = newTicketsRequiring(t, true, h.reader, fromContactConfig)
	profiles := &fakeProfiles{profile: profile.Profile{GivenName: "Ada", FamilyName: "Lovelace", Country: "France"}}
	h.r.profiles = profiles
	form, err := h.r.tickets.Form(context.Background(), eventUID)
	require.NoError(t, err)

	req := h.request("key-1")
	req.Submission.FormRevision, req.Submission.Answers = form.Revision, nil
	_, err = h.r.Register(context.Background(), Registrant{Principal: lfid, Email: "ada@example.org"}, req)
	require.NoError(t, err)

	require.Len(t, h.writer.attendeeCreates, 1)
	assert.Equal(t, []cvent.Answer{{QuestionID: countryQ, Values: []string{"France"}}}, h.writer.attendeeCreates[0].Answers)
	assert.Len(t, profiles.reads, 1)
}
