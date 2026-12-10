// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

func surveyTicket(t *testing.T, s *Survey, typeID string) SurveyTicket {
	t.Helper()
	for _, st := range s.Tickets {
		if st.RegistrationType.ID == typeID {
			return st
		}
	}
	t.Fatalf("no ticket for type %s", typeID)
	return SurveyTicket{}
}

func TestSurveyJudgesEveryTicketAsTheFormDoes(t *testing.T) {
	fake := newFake()
	fake.types[2].OpenForRegistration = false
	const sponsorType = "d72be681-6c46-43f9-92c2-523a71656f46"
	fake.types = append(fake.types, cvent.RegistrationType{ID: sponsorType, Name: "Sponsor", PathID: pathID, OpenForRegistration: true})
	paid := cvent.FeeItem{ID: "f2", Amount: 10, Currency: "USD", ProductID: itemID, Active: ptr(true),
		RegistrationTypeIDs: []string{sponsorType}}
	inactive := cvent.FeeItem{ID: "f3", Amount: 99, Currency: "USD", ProductID: itemID, Active: ptr(false)}
	fake.fees = append(fake.fees, paid, inactive)

	s, err := SurveyEvent(context.Background(), fake, cventEventID)

	require.NoError(t, err)
	assert.Equal(t, cventEventID, s.Event.ID)
	assert.Empty(t, s.Problem)
	require.Len(t, s.Tickets, 4, "every type with every item")
	assert.Equal(t, ReasonUnsupportedTicket, surveyTicket(t, s, cvent.DefaultRegistrationTypeID).Reason)
	attendee := surveyTicket(t, s, attendeeType)
	assert.Empty(t, attendee.Reason)
	assert.Equal(t, Fee{Currency: "USD"}, attendee.Fee)
	assert.Empty(t, attendee.Paid)
	assert.Equal(t, ReasonTicketClosed, surveyTicket(t, s, speakerType).Reason)
	sponsor := surveyTicket(t, s, sponsorType)
	assert.Equal(t, ReasonNotFree, sponsor.Reason)
	assert.Equal(t, []cvent.FeeItem{paid}, sponsor.Paid, "only the active, non-zero fee that applies")
	assert.True(t, sponsor.PriceShown)
	assert.Equal(t, Fee{AmountMinor: 1000, Currency: "USD"}, sponsor.Price, "the price the form would show")
	assert.EqualValues(t, 5, fake.reads.Load(), "one read of each resource")
}

func TestSurveyReportsTheEventWideProblemAndUnsupportedQuestions(t *testing.T) {
	fake := newFake()
	fake.event.Status = "Pending"
	fake.questions = append(fake.questions,
		cvent.Question{ID: "q3", Type: "FileUpload"},
		cvent.Question{ID: "q4", Type: "MultiChoice", ChoicesNotFound: true},
		cvent.Question{ID: "q5", Type: "SingleChoice"})

	s, err := SurveyEvent(context.Background(), fake, cventEventID)

	require.NoError(t, err)
	assert.Equal(t, ReasonEventClosed, s.Problem)
	supported := map[string]bool{}
	for _, q := range s.Questions {
		supported[q.ID] = q.Supported
	}
	assert.Equal(t, map[string]bool{"q1": true, "q2": true, "q3": false, "q4": false, "q5": false}, supported)
}

func TestSurveyFailsWhenCventCannotBeRead(t *testing.T) {
	fake := newFake()
	fake.feesErr = errors.New("boom")

	_, err := SurveyEvent(context.Background(), fake, cventEventID)

	var upstream *UpstreamError
	assert.ErrorAs(t, err, &upstream)
}

func TestPaidFeesFollowTheFeeRule(t *testing.T) {
	const other = "e661b8c1-9503-4067-b1b9-4db003fdfcf9"
	fees := []cvent.FeeItem{
		{ID: "all", Amount: 5, ProductID: itemID, Active: ptr(true)},
		{ID: "mine", Amount: 6, ProductID: itemID, Active: ptr(true), RegistrationTypeIDs: []string{"50221CF5-5496-4C34-9EC0-3B52B1BF1204"}},
		{ID: "theirs", Amount: 7, ProductID: itemID, Active: ptr(true), RegistrationTypeIDs: []string{other}},
		{ID: "free", Amount: 0, ProductID: itemID, Active: ptr(true)},
		{ID: "off", Amount: 8, ProductID: itemID, Active: ptr(false)},
		{ID: "unknown", Amount: 9, ProductID: itemID},
		{ID: "other-item", Amount: 10, ProductID: "b0b0b0b0-0000-4000-8000-000000000000", Active: ptr(true)},
	}
	var ids []string
	for _, f := range paidFees(fees, itemID, attendeeType) {
		ids = append(ids, f.ID)
	}
	assert.Equal(t, []string{"all", "mine"}, ids)
}
