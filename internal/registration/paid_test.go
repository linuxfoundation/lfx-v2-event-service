// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

const (
	sponsorType = "d72be681-6c46-43f9-92c2-523a71656f46"
	fallback    = "https://cvent.example.com/event/register"
)

// paidFake adds an open Sponsor type with a $10 fee of its own to the test
// event.
func paidFake() *fakeCvent {
	fake := newFake()
	fake.types = append(fake.types, cvent.RegistrationType{ID: sponsorType, Name: "Sponsor", PathID: pathID, OpenForRegistration: true})
	fake.fees = append(fake.fees, cvent.FeeItem{ID: "f2", Amount: 10, Currency: "USD", ProductID: itemID,
		Active: ptr(true), RegistrationTypeIDs: []string{sponsorType}})
	return fake
}

// paidTickets configures the free Attendee ticket, unless onlyPaid, and the
// Sponsor ticket with its own registration URL, if any.
func paidTickets(t *testing.T, fake *fakeCvent, fallbackURL, sponsorURL string, onlyPaid bool) *Tickets {
	t.Helper()
	tickets := []config.Ticket{{RegistrationTypeID: sponsorType, AdmissionItemID: itemID,
		Eligibility: config.EligibilityPublic, RegistrationURL: sponsorURL}}
	if !onlyPaid {
		tickets = append([]config.Ticket{{RegistrationTypeID: attendeeType, AdmissionItemID: itemID,
			Eligibility: config.EligibilityPublic}}, tickets...)
	}
	raw := mustJSON(t, map[string]config.EventRegistration{eventUID: {Enabled: true, CventEventID: cventEventID,
		Tickets: tickets, FallbackURL: fallbackURL, Questions: &config.Questions{}}})
	regs, err := config.ParseRegistrations(true, raw)
	require.NoError(t, err)
	return NewTickets(regs, fake)
}

func TestAPaidTicketIsShownWithItsPriceAndTheEventsCventPage(t *testing.T) {
	offer, err := paidTickets(t, paidFake(), fallback, "", false).Offer(context.Background(), eventUID)

	require.NoError(t, err)
	require.Len(t, offer.Tickets, 2)
	assert.True(t, offer.Tickets[0].Native())
	sponsor := offer.Tickets[1]
	assert.False(t, sponsor.Native())
	assert.Equal(t, Ticket{RegistrationTypeID: sponsorType, RegistrationPathID: pathID, AdmissionItemID: itemID,
		Name: "Sponsor", Fee: Fee{AmountMinor: 1000, Currency: "USD"}, RegistrationURL: fallback}, sponsor)
}

func TestAPaidTicketsOwnPageOverridesTheEvents(t *testing.T) {
	const own = "https://cvent.example.com/event/sponsors"
	for _, fb := range []string{fallback, ""} {
		offer, err := paidTickets(t, paidFake(), fb, own, false).Offer(context.Background(), eventUID)
		require.NoError(t, err)
		require.Len(t, offer.Tickets, 2)
		assert.Equal(t, own, offer.Tickets[1].RegistrationURL)
	}
}

func TestAPaidTicketWithoutACventPageIsNotShown(t *testing.T) {
	offer, err := paidTickets(t, paidFake(), "", "", false).Offer(context.Background(), eventUID)

	require.NoError(t, err)
	require.Len(t, offer.Tickets, 1)
	assert.Equal(t, attendeeType, offer.Tickets[0].RegistrationTypeID)
}

func TestAnEventWithOnlyPaidTicketsHasNoForm(t *testing.T) {
	_, err := paidTickets(t, paidFake(), fallback, "", true).Offer(context.Background(), eventUID)

	assert.Equal(t, ReasonNoEligibleTicket, reason(t, err), "the person is sent to Cvent")
}

func TestAPaidTicketIsNeverRegisteredForHere(t *testing.T) {
	_, err := paidTickets(t, paidFake(), fallback, "", false).CheckSelection(context.Background(), eventUID, sponsorType, itemID)

	assert.Equal(t, ReasonNotFree, reason(t, err))
}

func TestAPaidTicketWhosePriceIsUncertainIsNotShown(t *testing.T) {
	cases := map[string]func(f *fakeCvent){
		"two prices": func(f *fakeCvent) {
			f.fees = append(f.fees, cvent.FeeItem{ID: "f3", Amount: 20, Currency: "USD", ProductID: itemID,
				Active: ptr(true), RegistrationTypeIDs: []string{sponsorType}})
		},
		"two currencies": func(f *fakeCvent) {
			f.fees = append(f.fees, cvent.FeeItem{ID: "f3", Amount: 10, Currency: "EUR", ProductID: itemID,
				Active: ptr(true), RegistrationTypeIDs: []string{sponsorType}})
		},
		"active unknown": func(f *fakeCvent) {
			f.fees = append(f.fees, cvent.FeeItem{ID: "f3", Amount: 10, Currency: "USD", ProductID: itemID,
				RegistrationTypeIDs: []string{sponsorType}})
		},
		"not a currency":       func(f *fakeCvent) { f.fees[1].Currency = "XXX" },
		"a fraction of a cent": func(f *fakeCvent) { f.fees[1].Amount = 10.005 },
		"closed type":          func(f *fakeCvent) { f.types[3].OpenForRegistration = false },
		"no registration path": func(f *fakeCvent) { f.types[3].PathID = "" },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			fake := paidFake()
			change(fake)
			offer, err := paidTickets(t, fake, fallback, "", false).Offer(context.Background(), eventUID)
			require.NoError(t, err)
			require.Len(t, offer.Tickets, 1)
			assert.True(t, offer.Tickets[0].Native())
		})
	}
}

func TestAPaidPriceIsTheTypesOwnFeeOverTheDefault(t *testing.T) {
	// LF's test event: a $0 default fee for every type and a $10 Sponsor fee.
	fake := paidFake()
	require.Empty(t, fake.fees[0].RegistrationTypeIDs)
	require.Zero(t, fake.fees[0].Amount)

	offer, err := paidTickets(t, fake, fallback, "", false).Offer(context.Background(), eventUID)

	require.NoError(t, err)
	require.Len(t, offer.Tickets, 2)
	assert.Equal(t, Fee{AmountMinor: 1000, Currency: "USD"}, offer.Tickets[1].Fee)
	assert.Equal(t, Fee{Currency: "USD"}, offer.Tickets[0].Fee, "the Attendee ticket stays free")
}

func TestAPaidPriceWithoutAFeeOfItsOwnIsTheFeeForEveryType(t *testing.T) {
	fake := paidFake()
	fake.fees = []cvent.FeeItem{
		{ID: "attendee", Amount: 0, Currency: "USD", ProductID: itemID, Active: ptr(true), RegistrationTypeIDs: []string{attendeeType}},
		{ID: "all", Amount: 25, Currency: "USD", ProductID: itemID, Active: ptr(true)},
	}

	price, ok := paidPrice(fake.fees, itemID, sponsorType)

	assert.True(t, ok)
	assert.Equal(t, Fee{AmountMinor: 2500, Currency: "USD"}, price)
	_, ok = paidPrice(fake.fees, itemID, attendeeType)
	assert.False(t, ok, "a $0 own fee is not a price")
}

func TestAPaidPriceIgnoresInactiveFeesAndOtherTypesFees(t *testing.T) {
	fake := paidFake()
	fake.fees = append(fake.fees,
		cvent.FeeItem{ID: "old", Amount: 5, Currency: "USD", ProductID: itemID, Active: ptr(false)},
		cvent.FeeItem{ID: "old-own", Amount: 7, Currency: "USD", ProductID: itemID, Active: ptr(false),
			RegistrationTypeIDs: []string{sponsorType}},
		cvent.FeeItem{ID: "same", Amount: 10, Currency: "USD", ProductID: itemID, Active: ptr(true),
			RegistrationTypeIDs: []string{sponsorType}},
		cvent.FeeItem{ID: "other", Amount: 50, Currency: "USD", ProductID: "b0b0b0b0-0000-4000-8000-000000000000", Active: ptr(true)})

	offer, err := paidTickets(t, fake, fallback, "", false).Offer(context.Background(), eventUID)

	require.NoError(t, err)
	require.Len(t, offer.Tickets, 2)
	assert.Equal(t, Fee{AmountMinor: 1000, Currency: "USD"}, offer.Tickets[1].Fee)
}

func TestAPaidPriceIsUncertainWhenTheTypesOwnFeesAreAllInactive(t *testing.T) {
	fees := []cvent.FeeItem{
		{ID: "all", Amount: 10, Currency: "USD", ProductID: itemID, Active: ptr(true)},
		{ID: "own", Amount: 20, Currency: "USD", ProductID: itemID, Active: ptr(false), RegistrationTypeIDs: []string{sponsorType}},
	}

	_, ok := paidPrice(fees, itemID, sponsorType)

	assert.False(t, ok)
}

func TestMinorUnitsFollowTheCurrency(t *testing.T) {
	cases := []struct {
		amount float64
		code   string
		want   int64
		ok     bool
	}{
		{10, "USD", 1000, true},
		{10.5, "USD", 1050, true},
		{19.99, "EUR", 1999, true},
		{1500, "JPY", 1500, true},
		{0.1 + 0.2, "USD", 30, true},
		{1500, "KRW", 1500, true},
		{1.234, "KWD", 0, false}, // not in the table
		{15000, "IDR", 0, false}, // CLDR says 0 digits, ISO 4217 says 2
		{15000, "COP", 0, false},
		{10.005, "USD", 0, false},
		{1.5, "JPY", 0, false},
		{10, "usd", 0, false},
		{10, "XTS", 0, false},
		{1e13, "USD", 0, false},
	}
	for _, tc := range cases {
		got, ok := minorUnits(tc.amount, tc.code)
		assert.Equal(t, tc.ok, ok, "%v %s", tc.amount, tc.code)
		assert.Equal(t, tc.want, got, "%v %s", tc.amount, tc.code)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}

func TestAFeeIsWrittenInMajorUnits(t *testing.T) {
	assert.Equal(t, "10.00 USD", Fee{AmountMinor: 1000, Currency: "USD"}.Decimal())
	assert.Equal(t, "19.99 EUR", Fee{AmountMinor: 1999, Currency: "EUR"}.Decimal())
	assert.Equal(t, "1500 JPY", Fee{AmountMinor: 1500, Currency: "JPY"}.Decimal())
}

// TestTheSameFeesInAnyOrderGiveTheSameForm puts a fee of unknown state for
// every type beside the Sponsor's own $10 fee, in both orders.
func TestTheSameFeesInAnyOrderGiveTheSameForm(t *testing.T) {
	unknown := cvent.FeeItem{ID: "unknown", Amount: 0, Currency: "USD", ProductID: itemID}
	own := cvent.FeeItem{ID: "own", Amount: 10, Currency: "USD", ProductID: itemID, Active: ptr(true),
		RegistrationTypeIDs: []string{sponsorType}}
	for _, fees := range [][]cvent.FeeItem{{unknown, own}, {own, unknown}} {
		_, r := freeFee(fees, itemID, sponsorType)
		assert.Equal(t, ReasonNotFree, r)
		price, ok := paidPrice(fees, itemID, sponsorType)
		assert.True(t, ok)
		assert.Equal(t, Fee{AmountMinor: 1000, Currency: "USD"}, price)
	}
	_, r := freeFee([]cvent.FeeItem{unknown}, itemID, attendeeType)
	assert.Equal(t, ReasonFeeUnknown, r, "an unknown fee alone is still unknown")
}
