// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

const (
	eventUID     = "lfx-event"
	cventEventID = "6b0e14bf-42c2-4621-a35c-9d0b3eeb8042"
	attendeeType = "50221cf5-5496-4c34-9ec0-3b52b1bf1204"
	speakerType  = "7d3c9a51-0000-4000-8000-000000000001"
	pathID       = "896e8b55-7fee-49ee-9e75-5c50cf250074"
	itemID       = "b293b391-7fa0-46b9-bd66-01d3e0b2814d"
)

// fakeCvent serves one event's data and counts reads.
type fakeCvent struct {
	event     cvent.Event
	types     []cvent.RegistrationType
	items     []cvent.AdmissionItem
	fees      []cvent.FeeItem
	questions []cvent.Question
	feesErr   error
	// eventErr fails the event read.
	eventErr error
	// questionsErr fails the question read, as a failed page or choices
	// list does in the Cvent client.
	questionsErr error
	// questionsOp is the operation the last question read was counted in.
	questionsOp atomic.Value
	// block, when set, holds the question read until it is closed or the
	// read's context ends, which cancelled counts.
	block     chan struct{}
	cancelled atomic.Int32
	reads     atomic.Int32
	// discounts are the event's discount codes; discountsErr fails the read.
	discounts     []cvent.Discount
	discountsErr  error
	discountReads atomic.Int32
	// discountBlock, when set, holds the discount read until it is closed.
	discountBlock chan struct{}
}

func (f *fakeCvent) ListDiscounts(context.Context, string) ([]cvent.Discount, error) {
	f.discountReads.Add(1)
	if f.discountBlock != nil {
		<-f.discountBlock
	}
	return f.discounts, f.discountsErr
}

func (f *fakeCvent) GetEvent(context.Context, string) (*cvent.Event, error) {
	f.reads.Add(1)
	if f.eventErr != nil {
		return nil, f.eventErr
	}
	e := f.event
	return &e, nil
}

func (f *fakeCvent) ListRegistrationTypes(context.Context, string) ([]cvent.RegistrationType, error) {
	f.reads.Add(1)
	return f.types, nil
}

func (f *fakeCvent) ListAdmissionItems(context.Context, string) ([]cvent.AdmissionItem, error) {
	f.reads.Add(1)
	return f.items, nil
}

func (f *fakeCvent) ListFeeItems(context.Context, string) ([]cvent.FeeItem, error) {
	f.reads.Add(1)
	return f.fees, f.feesErr
}

func (f *fakeCvent) ListQuestions(ctx context.Context, _ string) ([]cvent.Question, error) {
	f.reads.Add(1)
	f.questionsOp.Store(cvent.OperationOf(ctx))
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			f.cancelled.Add(1)
			return nil, ctx.Err()
		}
	}
	return f.questions, f.questionsErr
}

func ptr[T any](v T) *T { return &v }

func freeFeeItem() cvent.FeeItem {
	return cvent.FeeItem{ID: "f1", Name: "LFX test fee", Amount: 0, Currency: "USD", ProductID: itemID, Active: ptr(true), IsDefault: true}
}

// newFake returns the test event as recorded in linuxfoundation/lfx-self-serve#6524 F11:
// an open Attendee type with a path and one admission item with a $0 fee.
func newFake() *fakeCvent {
	return &fakeCvent{
		event: cvent.Event{ID: cventEventID, Name: "Test", Status: "Active"},
		types: []cvent.RegistrationType{
			{ID: cvent.DefaultRegistrationTypeID, OpenForRegistration: true},
			{ID: attendeeType, Name: "Attendee", PathID: pathID, OpenForRegistration: true},
			{ID: speakerType, Name: "Speaker", PathID: pathID, OpenForRegistration: true},
		},
		items: []cvent.AdmissionItem{{ID: itemID, Name: "Event Registration"}},
		fees:  []cvent.FeeItem{freeFeeItem()},
		questions: []cvent.Question{
			{ID: "q1", Text: "Company", Type: "OpenEndedTextOneLine"},
			{ID: "q2", Text: "Size", Type: "SingleChoice", Choices: []cvent.Choice{{ID: "c1", Text: "M"}}},
		},
	}
}

func newTickets(t *testing.T, enabled bool, fake *fakeCvent) *Tickets {
	t.Helper()
	return newTicketsRequiring(t, enabled, fake, `{}`)
}

// newTicketsRequiring is newTickets with the given questions configuration.
func newTicketsRequiring(t *testing.T, enabled bool, fake *fakeCvent, questions string) *Tickets {
	t.Helper()
	regs, err := config.ParseRegistrations(enabled, `{"`+eventUID+`": {
		"questions": `+questions+`,
		"enabled": true,
		"cvent_event_id": "`+cventEventID+`",
		"tickets": [
			{"registration_type_id": "`+attendeeType+`", "admission_item_id": "`+itemID+`", "eligibility": "public"},
			{"registration_type_id": "`+speakerType+`", "admission_item_id": "`+itemID+`", "eligibility": "entitled"}
		]}}`)
	require.NoError(t, err)
	return NewTickets(regs, fake)
}

func reason(t *testing.T, err error) Reason {
	t.Helper()
	r, ok := UnavailableReason(err)
	require.True(t, ok, "want an UnavailableError, got %v", err)
	return r
}

func TestOfferReturnsOnlyApprovedPublicFreeTickets(t *testing.T) {
	fake := newFake()

	offer, err := newTickets(t, true, fake).Offer(context.Background(), eventUID)

	require.NoError(t, err)
	assert.Equal(t, cventEventID, offer.CventEventID)
	assert.Equal(t, []Ticket{{
		RegistrationTypeID: attendeeType,
		RegistrationPathID: pathID,
		AdmissionItemID:    itemID,
		Name:               "Attendee",
		Fee:                Fee{AmountMinor: 0, Currency: "USD"},
	}}, offer.Tickets, "the entitled Speaker ticket is free and open but never offered")
	assert.Equal(t, fake.questions, offer.Questions, "the form is built from the same read")
}

func TestTicketDenials(t *testing.T) {
	tests := []struct {
		name   string
		change func(f *fakeCvent)
		want   Reason
	}{
		{"paid fee", func(f *fakeCvent) { f.fees[0].Amount = 100 }, ReasonNotFree},
		{"fraction of a cent", func(f *fakeCvent) { f.fees[0].Amount = 0.001 }, ReasonNotFree},
		{"paid non-default tier beside a $0 default", func(f *fakeCvent) {
			tier := freeFeeItem()
			tier.ID, tier.Amount, tier.IsDefault = "f2", 250, false
			f.fees = append(f.fees, tier)
		}, ReasonNotFree},
		{"paid fee for this registration type", func(f *fakeCvent) {
			paid := freeFeeItem()
			paid.ID, paid.Amount, paid.RegistrationTypeIDs = "f2", 10, []string{speakerType, strings.ToUpper(attendeeType)}
			f.fees = append(f.fees, paid)
		}, ReasonNotFree},
		{"only fee is for another registration type", func(f *fakeCvent) {
			f.fees[0].RegistrationTypeIDs = []string{speakerType}
		}, ReasonFeeUnknown},
		{"no fee item", func(f *fakeCvent) { f.fees = nil }, ReasonFeeUnknown},
		{"fee only for another product", func(f *fakeCvent) { f.fees[0].ProductID = "other-item" }, ReasonFeeUnknown},
		{"only inactive fees", func(f *fakeCvent) { f.fees[0].Active = ptr(false) }, ReasonFeeUnknown},
		{"unknown active flag", func(f *fakeCvent) { f.fees[0].Active = nil }, ReasonFeeUnknown},
		{"missing currency", func(f *fakeCvent) { f.fees[0].Currency = "" }, ReasonFeeUnknown},
		{"malformed currency", func(f *fakeCvent) { f.fees[0].Currency = "usd" }, ReasonFeeUnknown},
		{"unassigned currency", func(f *fakeCvent) { f.fees[0].Currency = "ZZZ" }, ReasonFeeUnknown},
		{"no-currency code", func(f *fakeCvent) { f.fees[0].Currency = "XXX" }, ReasonFeeUnknown},
		{"testing code", func(f *fakeCvent) { f.fees[0].Currency = "XTS" }, ReasonFeeUnknown},
		{"precious metal", func(f *fakeCvent) { f.fees[0].Currency = "XAU" }, ReasonFeeUnknown},
		{"historical currency", func(f *fakeCvent) { f.fees[0].Currency = "DEM" }, ReasonFeeUnknown},
		{"mixed currencies", func(f *fakeCvent) {
			eur := freeFeeItem()
			eur.ID, eur.Currency = "f2", "EUR"
			f.fees = append(f.fees, eur)
		}, ReasonFeeUnknown},
		{"type closed", func(f *fakeCvent) { f.types[1].OpenForRegistration = false }, ReasonTicketClosed},
		{"type without a path", func(f *fakeCvent) { f.types[1].PathID = "" }, ReasonUnsupportedTicket},
		{"type missing from Cvent", func(f *fakeCvent) { f.types = f.types[:1] }, ReasonTicketNotFound},
		{"admission item missing from Cvent", func(f *fakeCvent) { f.items = nil }, ReasonTicketNotFound},
		{"event not active", func(f *fakeCvent) { f.event.Status = "Completed" }, ReasonEventClosed},
		{"event status missing", func(f *fakeCvent) { f.event.Status = "" }, ReasonEventClosed},
		{"file upload question", func(f *fakeCvent) {
			f.questions = append(f.questions, cvent.Question{ID: "q3", Type: "FileUpload"})
		}, ReasonUnsupportedQuestion},
		{"matrix question", func(f *fakeCvent) {
			f.questions = append(f.questions, cvent.Question{ID: "q3", Type: "Matrix"})
		}, ReasonUnsupportedQuestion},
		{"choice question without readable choices", func(f *fakeCvent) {
			f.questions[1].Choices, f.questions[1].ChoicesNotFound = nil, true
		}, ReasonUnsupportedQuestion},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := newFake()
			tt.change(fake)
			tickets := newTickets(t, true, fake)

			_, err := tickets.CheckSelection(context.Background(), eventUID, attendeeType, itemID)
			assert.Equal(t, tt.want, reason(t, err), "submission")

			_, err = tickets.Offer(context.Background(), eventUID)
			r := reason(t, err)
			if tt.want == ReasonEventClosed || tt.want == ReasonUnsupportedQuestion {
				assert.Equal(t, tt.want, r, "form")
			} else {
				assert.Equal(t, ReasonNoEligibleTicket, r, "form")
			}
		})
	}
}

func TestRealCurrenciesStartingWithXAreAccepted(t *testing.T) {
	fake := newFake()
	fake.fees[0].Currency = "XOF"

	sel, err := newTickets(t, true, fake).CheckSelection(context.Background(), eventUID, attendeeType, itemID)

	require.NoError(t, err)
	assert.Equal(t, Fee{AmountMinor: 0, Currency: "XOF"}, sel.Ticket.Fee)
}

func TestDefaultTypeIsNeverOffered(t *testing.T) {
	fake := newFake()
	fake.types[0].PathID = pathID
	regs, err := config.ParseRegistrations(true, `{"`+eventUID+`": {"enabled": true, "cvent_event_id": "`+cventEventID+`",
		"tickets": [{"registration_type_id": "`+cvent.DefaultRegistrationTypeID+`", "admission_item_id": "`+itemID+`", "eligibility": "public"}], "questions": {}}}`)
	require.NoError(t, err)

	_, err = NewTickets(regs, fake).CheckSelection(context.Background(), eventUID, cvent.DefaultRegistrationTypeID, itemID)

	assert.Equal(t, ReasonUnsupportedTicket, reason(t, err))
}

func TestSubmissionRevalidatesAgainstFreshData(t *testing.T) {
	fake := newFake()
	tickets := newTickets(t, true, fake)
	_, err := tickets.Offer(context.Background(), eventUID)
	require.NoError(t, err)

	fake.fees[0].Amount = 100 // the price changed after the form was opened

	_, err = tickets.CheckSelection(context.Background(), eventUID, attendeeType, itemID)
	assert.Equal(t, ReasonNotFree, reason(t, err))
	assert.EqualValues(t, 10, fake.reads.Load(), "every call reads all five resources again")
}

func TestSelectionMatchesIDsCaseInsensitively(t *testing.T) {
	fake := newFake()

	sel, err := newTickets(t, true, fake).CheckSelection(context.Background(), eventUID,
		"50221CF5-5496-4C34-9EC0-3B52B1BF1204", "B293B391-7FA0-46B9-BD66-01D3E0B2814D")

	require.NoError(t, err)
	assert.Equal(t, attendeeType, sel.Ticket.RegistrationTypeID, "Cvent's ids are returned")
	assert.Equal(t, fake.questions, sel.Questions)
}

func TestTicketsNotOfferedAreRefusedWithoutReadingCvent(t *testing.T) {
	tests := map[string][2]string{
		"unapproved type":           {"9e2a0000-0000-4000-8000-000000000000", itemID},
		"unapproved item":           {attendeeType, "9e2a0000-0000-4000-8000-000000000000"},
		"entitled without verifier": {speakerType, itemID},
	}
	for name, ids := range tests {
		t.Run(name, func(t *testing.T) {
			fake := newFake()

			_, err := newTickets(t, true, fake).CheckSelection(context.Background(), eventUID, ids[0], ids[1])

			assert.ErrorIs(t, err, ErrTicketNotOffered)
			assert.Zero(t, fake.reads.Load())
		})
	}
}

func TestEventGatesApplyBeforeReadingCvent(t *testing.T) {
	fake := newFake()

	_, err := newTickets(t, false, fake).Offer(context.Background(), eventUID)
	assert.ErrorIs(t, err, config.ErrRegistrationDisabled)

	_, err = newTickets(t, true, fake).Offer(context.Background(), "unknown-event")
	assert.ErrorIs(t, err, config.ErrEventNotConfigured)

	assert.Zero(t, fake.reads.Load())
}

func TestCventFailureOffersNothing(t *testing.T) {
	fake := newFake()
	fake.feesErr = &cvent.Error{Reason: cvent.ReasonRateLimited, Status: 429}
	tickets := newTickets(t, true, fake)

	for name, call := range map[string]func() error{
		"form": func() error { _, err := tickets.Offer(context.Background(), eventUID); return err },
		"submission": func() error {
			_, err := tickets.CheckSelection(context.Background(), eventUID, attendeeType, itemID)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := call()

			var upstream *UpstreamError
			require.True(t, errors.As(err, &upstream))
			assert.True(t, cvent.IsReason(err, cvent.ReasonRateLimited), "the Cvent reason is kept for the caller")
		})
	}
}

// The LF test event: a $0 fee for everyone and a $10 fee for Sponsors only,
// both on the one admission item. The Attendee ticket is free.
func TestAPaidFeeForAnotherRegistrationTypeDoesNotApply(t *testing.T) {
	fake := newFake()
	sponsor := freeFeeItem()
	sponsor.ID, sponsor.Amount, sponsor.IsDefault = "f2", 10, false
	sponsor.RegistrationTypeIDs = []string{"d72be681-6c46-43f9-92c2-523a71656f46"}
	fake.fees = append(fake.fees, sponsor)
	tickets := newTickets(t, true, fake)

	offer, err := tickets.Offer(context.Background(), eventUID)
	require.NoError(t, err)
	require.Len(t, offer.Tickets, 1)
	assert.Equal(t, Fee{AmountMinor: 0, Currency: "USD"}, offer.Tickets[0].Fee)

	_, err = tickets.CheckSelection(context.Background(), eventUID, attendeeType, itemID)
	assert.NoError(t, err, "the submission check agrees with the form")
}
