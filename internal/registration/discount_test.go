// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/profile"
)

const (
	orderID    = "0d0d0d0d-0000-4000-8000-000000000001"
	orderItem1 = "17e17e17-0000-4000-8000-000000000001"
	// codeFree is a 100% code, which brings the $10 Sponsor ticket to zero.
	codeFree = "LFXTEST100"
)

// discountSim is Cvent's order for one attendee, as Phase 0 found it
// (lfx-self-serve#6555): the create books the full price, a discount lowers
// the item at once and the order's total a while after, and a refund with no
// amount returns the overpayment.
type discountSim struct {
	items   map[string][]cvent.OrderItem
	applies []cvent.DiscountApplication
	refunds []cvent.Refund
	// itemReads counts order-item reads.
	itemReads int
	// applyErr and refundErr fail the write; applyTakes and refundTakes say
	// whether Cvent applied it anyway, as it may before a lost response.
	applyErr, refundErr, itemsErr error
	applyTakes, refundTakes       bool
	// orderLag keeps the order's total, and what it shows paid, from
	// following the item until settle.
	orderLag bool
	// paid is what the order was paid, whatever the discount.
	paid float64
	// bounded records, for each discount write, whether its context had a
	// deadline.
	bounded []bool
}

func (f *fakeWriter) ListOrderItems(_ context.Context, _, order string) ([]cvent.OrderItem, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.disc.itemReads++
	if f.disc.itemsErr != nil {
		return nil, f.disc.itemsErr
	}
	return append([]cvent.OrderItem(nil), f.disc.items[order]...), nil
}

func (f *fakeWriter) ApplyDiscount(ctx context.Context, a cvent.DiscountApplication) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, hasDeadline := ctx.Deadline()
	f.disc.bounded = append(f.disc.bounded, hasDeadline)
	f.disc.applies = append(f.disc.applies, a)
	if f.disc.applyErr != nil && !f.disc.applyTakes {
		return f.disc.applyErr
	}
	for i := range f.disc.items[a.OrderID] {
		f.disc.items[a.OrderID][i].AmountOrdered = a.AmountOrdered
	}
	if !f.disc.orderLag {
		f.syncOrders()
	}
	return f.disc.applyErr
}

func (f *fakeWriter) RefundOverpayment(ctx context.Context, r cvent.Refund) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, hasDeadline := ctx.Deadline()
	f.disc.bounded = append(f.disc.bounded, hasDeadline)
	f.disc.refunds = append(f.disc.refunds, r)
	if f.disc.refundErr != nil && !f.disc.refundTakes {
		return f.disc.refundErr
	}
	f.disc.paid = f.itemTotal()
	if !f.disc.orderLag {
		f.syncOrders()
	}
	return f.disc.refundErr
}

func (f *fakeWriter) itemTotal() float64 {
	var total float64
	for _, items := range f.disc.items {
		for _, it := range items {
			total += it.AmountOrdered
		}
	}
	return total
}

// syncOrders brings each order to what its items and payments show.
func (f *fakeWriter) syncOrders() {
	for id, orders := range f.orders {
		for i := range orders {
			orders[i].AmountOrdered = f.itemTotal()
			orders[i].AmountPaid = f.disc.paid
			orders[i].AmountDue = orders[i].AmountOrdered - orders[i].AmountPaid
		}
		f.orders[id] = orders
	}
}

// settle lets the orders catch up with their items, as Cvent does about 20
// seconds later.
func (h *harness) settle() {
	h.writer.mu.Lock()
	defer h.writer.mu.Unlock()
	h.writer.syncOrders()
}

// chargedInFull is the attendee as Cvent holds it right after a create of the
// $10 ticket: Accepted, with an order charged and paid in full.
func (h *harness) chargedInFull() {
	h.writer.mu.Lock()
	defer h.writer.mu.Unlock()
	h.writer.byID[attendee] = cvent.Attendee{ID: attendee, EventID: cventEventID, ContactID: contactID, Status: "Accepted",
		RegistrationTypeID: sponsorType, AdmissionItemID: itemID, ConfirmationNumber: confirmation,
		ReferenceID: ReferenceID(h.request("").Attribution)}
	h.writer.disc.items = map[string][]cvent.OrderItem{orderID: {{ID: orderItem1, AmountOrdered: 10}}}
	h.writer.disc.paid = 10
	h.writer.orders[attendee] = []cvent.Order{{ID: orderID, AttendeeID: attendee, AmountOrdered: 10, AmountPaid: 10}}
}

func activeDiscount(code string, kind cvent.DiscountKind, value float64) cvent.Discount {
	return cvent.Discount{ID: "d-" + code, Code: code, Kind: kind, Value: value, Active: ptr(true)}
}

// newDiscountHarness is a harness for the $10 Sponsor ticket with discount
// codes on. Reads back happen within the request, as in production.
func newDiscountHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{reader: paidFake(), writer: newWriter()}
	h.reader.questions = newFormFake().questions
	inactive := activeDiscount("OLDCODE", cvent.DiscountPercent, 100)
	inactive.Active = ptr(false)
	auto := activeDiscount("AUTO50", cvent.DiscountPercent, 50)
	auto.AutoApply = true
	elsewhere := activeDiscount("OTHERITEM", cvent.DiscountPercent, 100)
	elsewhere.AdmissionItemIDs = []string{"b0b0b0b0-0000-4000-8000-00000000000b"}
	h.reader.discounts = []cvent.Discount{
		activeDiscount(codeFree, cvent.DiscountPercent, 100),
		activeDiscount("LFXMEMBER20", cvent.DiscountPercent, 20),
		activeDiscount("THIRD", cvent.DiscountPercent, 33.333),
		activeDiscount("FIVEOFF", cvent.DiscountAmount, 5),
		activeDiscount("TENOFF", cvent.DiscountAmount, 25),
		inactive, auto, elsewhere,
	}
	h.store, h.kv = newStore(t, attempts.WithClock(func() time.Time {
		return time.Now().Add(time.Duration(h.skew.Load()))
	}))
	tickets := paidTickets(t, h.reader, fallback, "", true).WithDiscounts(h.reader)
	h.r = NewRegistrar(tickets, h.writer, h.store,
		WithProfiles(&fakeProfiles{profile: profile.Profile{GivenName: "Jane", FamilyName: "Doe"}}))
	h.r.now = func() time.Time { return time.Now().Add(time.Duration(h.skew.Load())) }
	h.r.confirmDelays = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	h.r.confirmBudget = 5 * time.Second
	h.r.cancelDelays = nil
	h.writer.onCreateAttendee = h.chargedInFull
	return h
}

// oneRead reads the attendee back once within the request, which takes the
// discount's first steps and leaves the rest to later passes.
var oneRead = []time.Duration{time.Millisecond}

// discounted is the request for the Sponsor ticket with a code.
func (h *harness) discounted(key, code string) CreateRequest {
	req := h.request(key)
	req.Submission.RegistrationTypeID = sponsorType
	req.Submission.DiscountCode = code
	return req
}

func (h *harness) registerWith(t *testing.T, key, code string) *attempts.Attempt {
	t.Helper()
	a, err := h.r.Register(context.Background(), who, h.discounted(key, code))
	require.NoError(t, err)
	require.NotNil(t, a)
	return a
}

func TestCodesAreCheckedAgainstTheTicketsPrice(t *testing.T) {
	h := newDiscountHarness(t)
	check := func(code string) *DiscountCheck {
		t.Helper()
		res, err := h.r.CheckDiscount(context.Background(), eventUID, sponsorType, itemID, code)
		require.NoError(t, err)
		return res
	}

	free := check("  " + strings.ToLower(codeFree) + "\t")
	assert.Equal(t, &DiscountCheck{Valid: true, Code: codeFree, Currency: "USD", PriceBeforeMinor: 1000,
		PriceAfterMinor: 0, Native: true, FallbackURL: fallback}, free, "case and whitespace do not matter")

	member := check("lfxmember20")
	assert.True(t, member.Valid)
	assert.Equal(t, int64(800), member.PriceAfterMinor)
	assert.False(t, member.Native, "a price above zero is bought on Cvent")
	assert.Equal(t, fallback, member.FallbackURL)

	assert.Equal(t, int64(667), check("THIRD").PriceAfterMinor, "a percentage rounds to the nearest cent, half up")
	assert.Equal(t, int64(500), check("FIVEOFF").PriceAfterMinor)
	big := check("TENOFF")
	assert.Equal(t, int64(0), big.PriceAfterMinor, "an amount over the price brings it to zero, never below")
	assert.True(t, big.Native)

	for code, why := range map[string]DiscountReason{
		"NOPE": DiscountUnknown, "OLDCODE": DiscountInactive, "AUTO50": DiscountAutoApplied,
		"OTHERITEM": DiscountNotApplicable,
	} {
		res := check(code)
		assert.False(t, res.Valid, code)
		assert.Equal(t, why, res.Reason, code)
		assert.Equal(t, int64(1000), res.PriceAfterMinor, "a code that does not apply leaves the price")
		assert.False(t, res.Native)
	}
}

func TestACodesDatesCapacityAndItemsAreChecked(t *testing.T) {
	h := newDiscountHarness(t)
	// 02:00 UTC on Mar 10 is still Mar 9 in New York.
	h.r.tickets.now = func() time.Time { return time.Date(2027, 3, 10, 2, 0, 0, 0, time.UTC) }
	h.reader.event.Timezone = "America/New_York"
	code := func(name string, change func(*cvent.Discount)) cvent.Discount {
		d := activeDiscount(name, cvent.DiscountPercent, 100)
		change(&d)
		return d
	}
	h.reader.discounts = []cvent.Discount{
		code("FIRSTDAY", func(d *cvent.Discount) { d.EffectiveFrom = "2027-03-09" }),
		code("LASTDAY", func(d *cvent.Discount) { d.EffectiveTo = "2027-03-09" }),
		code("NOTYET", func(d *cvent.Discount) { d.EffectiveFrom = "2027-03-10" }),
		code("EXPIRED", func(d *cvent.Discount) { d.EffectiveTo = "2027-03-08" }),
		code("USEDUP", func(d *cvent.Discount) { d.UsedUp = true }),
		code("THISITEM", func(d *cvent.Discount) { d.LimitedToItems, d.AdmissionItemIDs = true, []string{itemID} }),
		code("NOITEM", func(d *cvent.Discount) { d.LimitedToItems = true }),
	}

	for name, why := range map[string]DiscountReason{
		"FIRSTDAY": "", "LASTDAY": "", "THISITEM": "",
		"NOTYET": DiscountInactive, "EXPIRED": DiscountInactive, "USEDUP": DiscountInactive,
		"NOITEM": DiscountNotApplicable,
	} {
		res, err := h.r.CheckDiscount(context.Background(), eventUID, sponsorType, itemID, name)
		require.NoError(t, err, name)
		assert.Equal(t, why == "", res.Valid, name)
		assert.Equal(t, why, res.Reason, name)
	}
}

func TestTodayFallsBackToUTC(t *testing.T) {
	tickets := &Tickets{now: func() time.Time { return time.Date(2027, 3, 10, 2, 0, 0, 0, time.UTC) }}

	assert.Equal(t, "2027-03-10", tickets.today(""))
	assert.Equal(t, "2027-03-10", tickets.today("Not/AZone"))
	assert.Equal(t, "2027-03-09", tickets.today("America/New_York"))
}

func TestMalformedCodesAreRefusedWithoutReadingCvent(t *testing.T) {
	h := newDiscountHarness(t)
	for _, code := range []string{"", "   ", "TWO WORDS", "TAB\tBED", "A\x00B", strings.Repeat("X", 65)} {
		_, err := h.r.CheckDiscount(context.Background(), eventUID, sponsorType, itemID, code)
		var invalidErr *InvalidRequestError
		require.ErrorAs(t, err, &invalidErr, "%q", code)
		assert.NotContains(t, invalidErr.Message, "TWO", "the message never repeats the code")
	}
	assert.Zero(t, h.reader.discountReads.Load())
}

func TestDiscountsReadOnceAWindowAndOnlyWhenOn(t *testing.T) {
	h := newDiscountHarness(t)
	h.r.tickets.WithFormReuse(nil, time.Minute)
	for range 3 {
		_, err := h.r.CheckDiscount(context.Background(), eventUID, sponsorType, itemID, codeFree)
		require.NoError(t, err)
	}
	assert.Equal(t, int32(1), h.reader.discountReads.Load(), "the codes are kept for the reuse window")

	off := paidTickets(t, paidFake(), fallback, "", true)
	_, err := off.CheckDiscount(context.Background(), eventUID, sponsorType, itemID, codeFree)
	assert.Equal(t, ReasonDiscountsOff, reason(t, err))

	h.reader.discountsErr = &cvent.Error{Reason: cvent.ReasonForbidden, Status: 403}
	h.r.tickets.codes.mu.Lock()
	h.r.tickets.codes.by = nil
	h.r.tickets.codes.mu.Unlock()
	_, err = h.r.CheckDiscount(context.Background(), eventUID, sponsorType, itemID, codeFree)
	var upstream *UpstreamError
	assert.ErrorAs(t, err, &upstream, "a code is never judged on codes that could not be read")
}

func TestAFreeTicketNeedsNoCode(t *testing.T) {
	h := newDiscountHarness(t)
	tickets := paidTickets(t, h.reader, fallback, "", false).WithDiscounts(h.reader)
	res, err := tickets.CheckDiscount(context.Background(), eventUID, attendeeType, itemID, codeFree)
	require.NoError(t, err)
	assert.False(t, res.Valid, "no discount is applied")
	assert.Equal(t, DiscountNotNeeded, res.Reason)
	assert.True(t, res.Native, "a free ticket is registered for here, with or without a code")
}

func TestAPriceThatIsNotCertainIsUnavailableNotZero(t *testing.T) {
	h := newDiscountHarness(t)
	h.reader.fees = append(h.reader.fees, cvent.FeeItem{ID: "f3", Amount: 20, Currency: "USD", ProductID: itemID,
		Active: ptr(true), RegistrationTypeIDs: []string{sponsorType}})

	res, err := h.r.CheckDiscount(context.Background(), eventUID, sponsorType, itemID, codeFree)

	assert.Nil(t, res, "no zero-valued prices are answered")
	assert.Equal(t, ReasonFeeUnknown, reason(t, err))
}

func TestAnEventOfOnlyPaidTicketsHasAFormWhenCodesAreOn(t *testing.T) {
	h := newDiscountHarness(t)

	offer, err := h.r.tickets.Offer(context.Background(), eventUID)
	require.NoError(t, err)
	require.Len(t, offer.Tickets, 1)
	assert.False(t, offer.Tickets[0].Native(), "the ticket is paid: a code may bring it to zero")

	form, err := h.r.tickets.Form(context.Background(), eventUID)
	require.NoError(t, err, "the form carries the questions and the revision a submission needs")
	sub := h.discounted("k", codeFree).Submission
	sub.FormRevision = form.Revision
	_, _, err = h.r.tickets.CheckSubmission(context.Background(), eventUID, sub)
	require.NoError(t, err)

	off := paidTickets(t, h.reader, fallback, "", true)
	_, err = off.Offer(context.Background(), eventUID)
	assert.Equal(t, ReasonNoEligibleTicket, reason(t, err), "without codes an event of only paid tickets is bought on Cvent")
}

func TestSubmissionsWithACodeAreChecked(t *testing.T) {
	h := newDiscountHarness(t)
	sub := h.discounted("k", codeFree).Submission
	sub.FormRevision = Revision(h.reader.questions, nil, nil)
	sub.Answers = h.request("k").Submission.Answers

	sel, _, err := h.r.tickets.CheckSubmission(context.Background(), eventUID, sub)
	require.NoError(t, err)
	assert.Equal(t, codeFree, sel.DiscountCode)

	sub.DiscountCode = "LFXMEMBER20"
	_, _, err = h.r.tickets.CheckSubmission(context.Background(), eventUID, sub)
	assert.Equal(t, ReasonNotFree, reason(t, err), "a price above zero is bought on Cvent")

	sub.DiscountCode = "NOPE"
	_, _, err = h.r.tickets.CheckSubmission(context.Background(), eventUID, sub)
	var invalidErr *InvalidRequestError
	require.ErrorAs(t, err, &invalidErr)
	assert.NotContains(t, invalidErr.Message, "NOPE")

	sub.DiscountCode = ""
	_, _, err = h.r.tickets.CheckSubmission(context.Background(), eventUID, sub)
	assert.Equal(t, ReasonNotFree, reason(t, err), "a paid ticket without a code is still refused")
}

func TestACodeThatLeavesAPriceCreatesNothing(t *testing.T) {
	h := newDiscountHarness(t)

	_, err := h.r.Register(context.Background(), who, h.discounted("k1", "LFXMEMBER20"))

	assert.Equal(t, ReasonNotFree, reason(t, err))
	assert.Empty(t, h.writer.attendeeCreates)
	assert.Empty(t, h.writer.disc.applies)
}

func TestACodeThatBringsThePriceToZeroRegistersNatively(t *testing.T) {
	h := newDiscountHarness(t)

	a := h.registerWith(t, "k1", " "+strings.ToLower(codeFree))

	assert.Equal(t, attempts.StateConfirmed, a.State)
	assert.Equal(t, confirmation, a.ConfirmationNumber)
	require.Len(t, h.writer.attendeeCreates, 1)
	assert.Equal(t, sponsorType, h.writer.attendeeCreates[0].RegistrationTypeID)
	require.Len(t, h.writer.disc.applies, 1, "the code is applied once")
	assert.Equal(t, cvent.DiscountApplication{EventID: cventEventID, OrderID: orderID, ItemID: orderItem1,
		Code: codeFree, AmountOrdered: 0}, h.writer.disc.applies[0])
	require.Len(t, h.writer.disc.refunds, 1, "the overpayment is refunded once")
	assert.Equal(t, attendee, h.writer.disc.refunds[0].AttendeeID)
	assert.Equal(t, attempts.DiscountRefunded, a.Progress.Discount.Step)
	assert.Empty(t, a.DiscountCode, "the code is dropped once the registration is confirmed")
	orders := h.writer.orders[attendee]
	assert.Equal(t, cvent.Order{ID: orderID, AttendeeID: attendee}, orders[0], "ordered, paid and due are all zero")
}

func TestAReplayWithTheSameCodeWritesNothingMore(t *testing.T) {
	h := newDiscountHarness(t)
	first := h.registerWith(t, "k1", codeFree)
	writes := len(h.writer.disc.applies) + len(h.writer.disc.refunds) + len(h.writer.attendeeCreates)

	again := h.registerWith(t, "k1", strings.ToLower(codeFree))

	assert.Equal(t, first.UID, again.UID)
	assert.Equal(t, writes, len(h.writer.disc.applies)+len(h.writer.disc.refunds)+len(h.writer.attendeeCreates))

	_, err := h.r.Register(context.Background(), who, h.discounted("k1", "THIRD"))
	assert.ErrorIs(t, err, attempts.ErrIdempotencyConflict, "a replay with another code is a different submission")
}

// passNow runs one prompted reconciliation pass, outside the schedule and
// without moving the clock, and returns the attempt.
func (h *harness) passNow(t *testing.T, uid string) *attempts.Attempt {
	t.Helper()
	_, err := h.r.reconcileNow(context.Background(), h.attempt(t, uid), opConfirm, nil)
	require.NoError(t, err)
	return h.attempt(t, uid)
}

func TestADiscountRefusedByCventIsNeverShownAsDone(t *testing.T) {
	h := newDiscountHarness(t)
	h.writer.disc.applyErr = &cvent.Error{Reason: cvent.ReasonRejected, Status: 400}

	a := h.registerWith(t, "k1", codeFree)

	assert.Equal(t, attempts.StateFailedNeedsAttention, a.State)
	assert.Equal(t, CodeDiscountRefused, a.ErrorCode)
	assert.Empty(t, h.writer.disc.refunds, "nothing is refunded when the discount was not applied")
	assert.Empty(t, a.ConfirmationNumber)
}

func TestADiscountWhoseOutcomeIsUnknownIsReadBackNotSentAgain(t *testing.T) {
	h := newDiscountHarness(t)
	h.writer.disc.applyErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	h.writer.disc.applyTakes = true
	h.r.confirmDelays = oneRead

	a := h.registerWith(t, "k1", codeFree)
	require.Equal(t, attempts.StateAwaitingConfirmation, a.State, "not confirmed while the discount's outcome is unknown")
	h.writer.disc.applyErr = nil
	for range 3 {
		a = h.passNow(t, a.UID)
	}

	assert.Equal(t, attempts.StateConfirmed, a.State)
	assert.Len(t, h.writer.disc.applies, 1, "the code was never applied twice")
	assert.Len(t, h.writer.disc.refunds, 1)
}

func TestADiscountThatDidNotLandIsSentOnceMoreAfterTheWindowThenEscalated(t *testing.T) {
	h := newDiscountHarness(t)
	h.writer.disc.applyErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	h.r.confirmDelays = oneRead
	a := h.registerWith(t, "k1", codeFree)
	require.Len(t, h.writer.disc.applies, 1)

	a = h.passNow(t, a.UID)
	assert.Len(t, h.writer.disc.applies, 1, "within the window it is waited for")

	h.advance(discountWriteWindow + time.Minute)
	a = h.passNow(t, a.UID)
	assert.Len(t, h.writer.disc.applies, 2, "after the window it is sent once more")

	h.advance(discountWriteWindow + time.Minute)
	a = h.passNow(t, a.UID)
	assert.Len(t, h.writer.disc.applies, 2)
	assert.Equal(t, attempts.StateFailedNeedsAttention, a.State)
	assert.Equal(t, CodeDiscountIncomplete, a.ErrorCode)
	assert.Empty(t, h.writer.disc.refunds)
}

func TestAThrottledDiscountIsSentAgainAtOnce(t *testing.T) {
	h := newDiscountHarness(t)
	h.writer.disc.applyErr = &cvent.Error{Reason: cvent.ReasonRateLimited, Status: 429}
	a := h.stuck(t)

	h.writer.disc.applyErr = nil
	a = h.passNow(t, a.UID)
	a = h.passNow(t, a.UID)

	assert.Equal(t, attempts.StateConfirmed, a.State)
	assert.Len(t, h.writer.disc.applies, 2, "the first was not processed")
}

// stuck registers with a code and no read back within the request, so the
// attempt is left awaiting confirmation.
func (h *harness) stuck(t *testing.T) *attempts.Attempt {
	t.Helper()
	h.r.confirmDelays = oneRead
	a := h.registerWith(t, "k1", codeFree)
	require.Equal(t, attempts.StateAwaitingConfirmation, a.State)
	return a
}

func TestARefundCventRefusedLeavesAnOverpaidOrderForAnOperator(t *testing.T) {
	h := newDiscountHarness(t)
	h.writer.disc.refundErr = &cvent.Error{Reason: cvent.ReasonRejected, Status: 400}

	a := h.registerWith(t, "k1", codeFree)

	assert.Equal(t, attempts.StateFailedNeedsAttention, a.State)
	assert.Equal(t, CodeDiscountRefused, a.ErrorCode)
	assert.Len(t, h.writer.disc.applies, 1)
	assert.Empty(t, a.ConfirmationNumber)
}

func TestAThrottledRefundIsSentAgainNotEscalated(t *testing.T) {
	h := newDiscountHarness(t)
	h.writer.disc.refundErr = &cvent.Error{Reason: cvent.ReasonRateLimited, Status: 429}
	a := h.stuck(t)
	require.Equal(t, attempts.StateAwaitingConfirmation, a.State)
	require.Len(t, h.writer.disc.refunds, 1, "the first was not processed")

	h.writer.disc.refundErr = nil
	a = h.passNow(t, a.UID)
	a = h.passNow(t, a.UID)

	assert.Equal(t, attempts.StateConfirmed, a.State, "a refund Cvent did not process is retried, not escalated")
	assert.Len(t, h.writer.disc.refunds, 2)
	assert.Len(t, h.writer.disc.applies, 1)
}

func TestARefundIsNeverSentTwice(t *testing.T) {
	h := newDiscountHarness(t)
	h.writer.disc.refundErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	h.r.confirmDelays = oneRead
	a := h.registerWith(t, "k1", codeFree)
	require.Len(t, h.writer.disc.refunds, 1)

	for range 3 {
		a = h.passNow(t, a.UID)
	}
	assert.Len(t, h.writer.disc.refunds, 1, "within the window it is waited for")
	assert.Equal(t, attempts.StateAwaitingConfirmation, a.State)

	h.advance(discountWriteWindow + time.Minute)
	a = h.passNow(t, a.UID)
	assert.Len(t, h.writer.disc.refunds, 1, "never sent again, even after the window")
	assert.Equal(t, attempts.StateFailedNeedsAttention, a.State)
	assert.Equal(t, CodeDiscountIncomplete, a.ErrorCode)
}

func TestARefundThatLandedAfterALostAnswerConfirms(t *testing.T) {
	h := newDiscountHarness(t)
	h.writer.disc.refundErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	h.writer.disc.refundTakes = true
	h.r.confirmDelays = oneRead
	a := h.registerWith(t, "k1", codeFree)
	require.Equal(t, attempts.StateAwaitingConfirmation, a.State)

	a = h.passNow(t, a.UID)

	assert.Equal(t, attempts.StateConfirmed, a.State)
	assert.Len(t, h.writer.disc.refunds, 1)
}

func TestACrashAfterTheDiscountWasSentIsFinishedByReconciliation(t *testing.T) {
	h := newDiscountHarness(t)
	h.r.confirmDelays = oneRead
	// The process died after sending the discount and before recording it.
	h.writer.onCreateAttendee = func() {
		h.chargedInFull()
		h.writer.disc.items[orderID][0].AmountOrdered = 0
		h.writer.syncOrders()
		h.writer.disc.paid = 10
		h.writer.orders[attendee][0].AmountPaid = 10
		h.writer.orders[attendee][0].AmountDue = -10
	}
	a := h.registerWith(t, "k1", codeFree)
	require.Equal(t, attempts.StateAwaitingConfirmation, a.State)
	require.Empty(t, h.writer.disc.applies, "the discount is found already applied")

	for range 3 {
		a = h.passNow(t, a.UID)
	}

	assert.Equal(t, attempts.StateConfirmed, a.State)
	assert.Empty(t, h.writer.disc.applies, "never applied twice")
	assert.Len(t, h.writer.disc.refunds, 1)
}

func TestAnOrdersLateTotalDoesNotConfirmOrEscalateEarly(t *testing.T) {
	h := newDiscountHarness(t)
	h.writer.disc.orderLag = true
	h.r.confirmDelays = oneRead
	a := h.registerWith(t, "k1", codeFree)

	for range 3 {
		a = h.passNow(t, a.UID)
		assert.Equal(t, attempts.StateAwaitingConfirmation, a.State, "the order still shows the full price")
	}
	h.settle()
	a = h.passNow(t, a.UID)

	assert.Equal(t, attempts.StateConfirmed, a.State)
	assert.Len(t, h.writer.disc.applies, 1)
	assert.Len(t, h.writer.disc.refunds, 1)
}

func TestAnOrderWithSeveralItemsOrOrdersGoesToAnOperator(t *testing.T) {
	h := newDiscountHarness(t)
	h.writer.onCreateAttendee = func() {
		h.chargedInFull()
		h.writer.disc.items[orderID] = append(h.writer.disc.items[orderID], cvent.OrderItem{ID: "i2", AmountOrdered: 5})
	}
	a := h.registerWith(t, "k1", codeFree)

	assert.Equal(t, attempts.StateFailedNeedsAttention, a.State)
	assert.Equal(t, CodeDiscountIncomplete, a.ErrorCode)
	assert.Empty(t, h.writer.disc.applies, "no code here can tell which line the discount is for")
}

func TestADiscountedRegistrationCanBeCancelled(t *testing.T) {
	h := newDiscountHarness(t)
	a := h.registerWith(t, "k1", codeFree)
	require.Equal(t, attempts.StateConfirmed, a.State)

	_, err := h.cancel(t, a.UID)

	require.NoError(t, err)
	assert.Len(t, h.writer.cancels, 1, "the order is left as the discount left it: nothing owed")
	assert.Equal(t, 0.0, h.writer.orders[attendee][0].AmountDue)
}

func TestTheCodeIsNeverLoggedOrKeptInTheClear(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	h := newDiscountHarness(t)
	h.writer.disc.refundErr = &cvent.Error{Reason: cvent.ReasonRejected, Status: 400}

	a := h.registerWith(t, "k1", codeFree)
	_, _ = h.r.CheckDiscount(context.Background(), eventUID, sponsorType, itemID, codeFree)
	h.r.tickets.codes.mu.Lock()
	h.r.tickets.codes.by = nil
	h.r.tickets.codes.mu.Unlock()
	h.reader.discountsErr = &cvent.Error{Reason: cvent.ReasonServerError}
	_, _ = h.r.CheckDiscount(context.Background(), eventUID, sponsorType, itemID, codeFree)

	require.Equal(t, CodeDiscountRefused, a.ErrorCode)
	assert.NotContains(t, logs.String(), codeFree)
	assert.NotContains(t, strings.ToLower(logs.String()), strings.ToLower(codeFree))

	keys, err := h.kv.Keys(context.Background())
	require.NoError(t, err)
	for _, k := range keys {
		entry, err := h.kv.Get(context.Background(), k)
		require.NoError(t, err)
		assert.NotContains(t, string(entry.Value()), codeFree, "the stored attempt holds the code sealed")
	}
}

func TestCodeHintShowsAtMostTheLastTwoCharacters(t *testing.T) {
	assert.Equal(t, "***00", CodeHint("LFXTEST100"))
	assert.Equal(t, "***", CodeHint("ABCD"))
	assert.Equal(t, "***", CodeHint(""))
}

func TestAnOrderChangedAfterTheDiscountIsNotRefunded(t *testing.T) {
	h := newDiscountHarness(t)
	h.writer.disc.refundErr = &cvent.Error{Reason: cvent.ReasonRateLimited, Status: 429}
	a := h.stuck(t)
	require.Len(t, h.writer.disc.refunds, 1, "the first was not processed")

	// A line is added before the refund is sent again: the refund would
	// return the whole overpayment, for lines the discount was not for.
	h.writer.disc.refundErr = nil
	h.writer.mu.Lock()
	h.writer.disc.items[orderID] = append(h.writer.disc.items[orderID], cvent.OrderItem{ID: "i2", AmountOrdered: 5})
	h.writer.mu.Unlock()
	a = h.passNow(t, a.UID)

	assert.Equal(t, attempts.StateFailedNeedsAttention, a.State)
	assert.Equal(t, CodeDiscountIncomplete, a.ErrorCode)
	assert.Len(t, h.writer.disc.refunds, 1, "no further refund")
}

func TestAWriteThatNeverLeftIsRetriedNotEscalated(t *testing.T) {
	for name, reasonOf := range map[string]cvent.Reason{
		"network (the limiter or the token request)": cvent.ReasonNetwork,
		"a server error from the token endpoint":     cvent.ReasonServerError,
		"a rejected token":                           cvent.ReasonUnauthorized,
	} {
		t.Run(name+", discount", func(t *testing.T) {
			h := newDiscountHarness(t)
			h.writer.disc.applyErr = &cvent.Error{Reason: reasonOf}
			a := h.stuck(t)
			require.Equal(t, attempts.StateAwaitingConfirmation, a.State, "not refused for good")

			h.writer.disc.applyErr = nil
			a = h.passNow(t, a.UID)
			a = h.passNow(t, a.UID)

			assert.Equal(t, attempts.StateConfirmed, a.State)
			assert.Len(t, h.writer.disc.applies, 2)
			assert.Len(t, h.writer.disc.refunds, 1)
		})
		t.Run(name+", refund", func(t *testing.T) {
			h := newDiscountHarness(t)
			h.writer.disc.refundErr = &cvent.Error{Reason: reasonOf}
			a := h.stuck(t)
			require.Equal(t, attempts.StateAwaitingConfirmation, a.State)

			h.writer.disc.refundErr = nil
			a = h.passNow(t, a.UID)
			a = h.passNow(t, a.UID)

			assert.Equal(t, attempts.StateConfirmed, a.State)
			assert.Len(t, h.writer.disc.applies, 1)
			assert.Len(t, h.writer.disc.refunds, 2)
		})
	}
}

func TestDiscountWritesAreBoundedInTime(t *testing.T) {
	h := newDiscountHarness(t)

	a := h.registerWith(t, "k1", codeFree)

	require.Equal(t, attempts.StateConfirmed, a.State)
	require.Len(t, h.writer.disc.bounded, 2, "one discount write and one refund")
	assert.Equal(t, []bool{true, true}, h.writer.disc.bounded, "detached from the caller, not from a deadline")
}

func TestConcurrentChecksOfOneEventShareOneRead(t *testing.T) {
	h := newDiscountHarness(t)
	h.reader.discountBlock = make(chan struct{})
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := h.r.CheckDiscount(context.Background(), eventUID, sponsorType, itemID, codeFree)
			assert.NoError(t, err)
			assert.True(t, res.Valid)
		}()
	}
	require.Eventually(t, func() bool { return h.reader.discountReads.Load() >= 1 }, 2*time.Second, time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	close(h.reader.discountBlock)
	wg.Wait()

	assert.Equal(t, int32(1), h.reader.discountReads.Load(), "five checks at once cost Cvent one read")
}

func TestACancelledCheckStopsWaitingForTheSharedRead(t *testing.T) {
	h := newDiscountHarness(t)
	h.reader.discountBlock = make(chan struct{})
	defer close(h.reader.discountBlock)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := h.r.CheckDiscount(ctx, eventUID, sponsorType, itemID, codeFree)
		done <- err
	}()
	require.Eventually(t, func() bool { return h.reader.discountReads.Load() >= 1 }, 2*time.Second, time.Millisecond)
	cancel()
	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("the check kept waiting for the shared read")
	}
}

func TestZeroTotalsDoNotSettleAnOrderWithAChangedItem(t *testing.T) {
	h := newDiscountHarness(t)
	h.writer.disc.refundErr = &cvent.Error{Reason: cvent.ReasonRateLimited, Status: 429}
	a := h.stuck(t)
	require.Equal(t, attempts.StateAwaitingConfirmation, a.State)

	// The order totals still read zero (they lag), but the line now carries a
	// charge.
	h.writer.mu.Lock()
	h.writer.disc.items[orderID][0].AmountOrdered = 5
	h.writer.disc.refundErr = nil
	for id, orders := range h.writer.orders {
		for i := range orders {
			orders[i].AmountOrdered, orders[i].AmountPaid, orders[i].AmountDue = 0, 0, 0
		}
		h.writer.orders[id] = orders
	}
	h.writer.mu.Unlock()
	a = h.passNow(t, a.UID)

	assert.Equal(t, attempts.StateFailedNeedsAttention, a.State)
	assert.Equal(t, CodeDiscountIncomplete, a.ErrorCode)
}

func TestAReplacementItemIsNotTakenForTheDiscountedOne(t *testing.T) {
	for name, amount := range map[string]float64{"charged": 5, "free": 0} {
		t.Run(name, func(t *testing.T) {
			h := newDiscountHarness(t)
			h.writer.disc.applyErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
			h.writer.disc.applyTakes = false
			a := h.stuck(t)
			require.Equal(t, attempts.StateAwaitingConfirmation, a.State)
			sent := len(h.writer.disc.applies)

			// The line the code was sent for is replaced by another one.
			h.writer.mu.Lock()
			h.writer.disc.items[orderID] = []cvent.OrderItem{{ID: "replacement", AmountOrdered: amount}}
			h.writer.mu.Unlock()
			h.writer.disc.applyErr = nil
			a = h.passNow(t, a.UID)

			assert.Equal(t, attempts.StateFailedNeedsAttention, a.State)
			assert.Equal(t, CodeDiscountIncomplete, a.ErrorCode)
			assert.Len(t, h.writer.disc.applies, sent, "the code is not sent against the replacement")
			assert.Empty(t, h.writer.disc.refunds)
		})
	}
}

func TestAnUnsettledDiscountedRegistrationIsNotReadAsMadeHere(t *testing.T) {
	h := newDiscountHarness(t)
	h.writer.disc.refundErr = &cvent.Error{Reason: cvent.ReasonRateLimited, Status: 429}
	a := h.stuck(t)
	require.Equal(t, attempts.StateAwaitingConfirmation, a.State)
	require.NotEmpty(t, a.AttendeeID)

	got, err := h.r.MadeHere(context.Background(), a.Principal, a.EventUID, a.AttendeeID)
	assert.ErrorIs(t, err, ErrDiscountUnsettled)
	assert.Nil(t, got)

	h.writer.disc.refundErr = nil
	a = h.passNow(t, a.UID)
	a = h.passNow(t, a.UID)
	require.Equal(t, attempts.StateConfirmed, a.State)
	got, err = h.r.MadeHere(context.Background(), a.Principal, a.EventUID, a.AttendeeID)
	require.NoError(t, err, "found once the discount is settled")
	assert.Equal(t, a.UID, got.UID)
}

func TestACodeIsNotAppliedToAnItemBookedAtAnotherPrice(t *testing.T) {
	h := newDiscountHarness(t)
	// Cvent books the ticket at $20 now; the code was validated against $10.
	h.writer.onCreateAttendee = func() {
		h.chargedInFull()
		h.writer.mu.Lock()
		h.writer.disc.items[orderID][0].AmountOrdered = 20
		h.writer.mu.Unlock()
	}

	a := h.registerWith(t, "k1", codeFree)

	assert.Equal(t, attempts.StateFailedNeedsAttention, a.State)
	assert.Equal(t, CodeDiscountIncomplete, a.ErrorCode)
	assert.Empty(t, h.writer.disc.applies, "zero is not sent for a price it was not validated against")
	assert.Empty(t, h.writer.disc.refunds)
}

func TestAnOrderPaidLessThanTheItemsPriceIsNotRefunded(t *testing.T) {
	h := newDiscountHarness(t)
	h.writer.disc.refundErr = &cvent.Error{Reason: cvent.ReasonRateLimited, Status: 429}
	a := h.stuck(t)
	require.Len(t, h.writer.disc.refunds, 1)

	// Less is now shown paid than the item's price before the discount.
	h.writer.disc.refundErr = nil
	h.writer.mu.Lock()
	for id, orders := range h.writer.orders {
		for i := range orders {
			orders[i].AmountPaid = 5
		}
		h.writer.orders[id] = orders
	}
	h.writer.mu.Unlock()
	a = h.passNow(t, a.UID)

	assert.Equal(t, attempts.StateFailedNeedsAttention, a.State)
	assert.Equal(t, CodeDiscountIncomplete, a.ErrorCode)
	assert.Len(t, h.writer.disc.refunds, 1, "no further refund")
}

func TestATaxedOrderIsRefundedWhatWasPaid(t *testing.T) {
	h := newDiscountHarness(t)
	h.writer.disc.refundErr = &cvent.Error{Reason: cvent.ReasonRateLimited, Status: 429}
	a := h.stuck(t)
	require.Len(t, h.writer.disc.refunds, 1)

	// The order was paid $11 for the $10 item: $1 of tax or a fee.
	h.writer.disc.refundErr = nil
	h.writer.mu.Lock()
	for id, orders := range h.writer.orders {
		for i := range orders {
			orders[i].AmountPaid = 11
		}
		h.writer.orders[id] = orders
	}
	h.writer.mu.Unlock()
	a = h.passNow(t, a.UID)

	assert.NotEqual(t, CodeDiscountIncomplete, a.ErrorCode, "paid more than the item is not an escalation")
	assert.Len(t, h.writer.disc.refunds, 2, "the refund is sent")
}

func TestRecoveryOnlyModeStillWithholdsAnUnsettledDiscount(t *testing.T) {
	h := newDiscountHarness(t)
	h.writer.disc.refundErr = &cvent.Error{Reason: cvent.ReasonRateLimited, Status: 429}
	a := h.stuck(t)
	require.Equal(t, attempts.StateAwaitingConfirmation, a.State)
	m := h.r.UnsettledOnly()

	_, err := m.MadeHere(context.Background(), a.Principal, a.EventUID, a.AttendeeID)
	assert.ErrorIs(t, err, ErrDiscountUnsettled)

	h.writer.disc.refundErr = nil
	a = h.passNow(t, a.UID)
	a = h.passNow(t, a.UID)
	require.Equal(t, attempts.StateConfirmed, a.State)
	got, err := m.MadeHere(context.Background(), a.Principal, a.EventUID, a.AttendeeID)
	assert.ErrorIs(t, err, ErrNotMadeHere, "no UID is given in this mode once settled")
	assert.Nil(t, got)
}

func TestAnAttemptWithoutAKeptPriceIsNotCheckedAgainstOne(t *testing.T) {
	h := newDiscountHarness(t)
	h.writer.disc.refundErr = &cvent.Error{Reason: cvent.ReasonRateLimited, Status: 429}
	a := h.stuck(t)
	require.Len(t, h.writer.disc.refunds, 1)

	// An attempt recorded before the price was kept: it has none.
	ctx := context.Background()
	ptr, err := h.kv.Get(ctx, "registrations."+a.UID)
	require.NoError(t, err)
	rec, err := h.kv.Get(ctx, string(ptr.Value()))
	require.NoError(t, err)
	body := string(rec.Value())
	require.Contains(t, body, `"price_minor":1000`, "the price was kept")
	body = regexp.MustCompile(`,"(price_minor|currency)":("[A-Z]+"|\d+)`).ReplaceAllString(body, "")
	require.NotContains(t, body, "price_minor")
	require.NotContains(t, body, `"currency"`)
	_, err = h.kv.Update(ctx, string(ptr.Value()), []byte(body), rec.Revision())
	require.NoError(t, err)

	// Cvent now shows less paid than the old price (a kept price would refuse to
	// refund that): with none kept, the refund is sent as before, not escalated.
	h.writer.disc.refundErr = nil
	h.writer.mu.Lock()
	for id, orders := range h.writer.orders {
		for i := range orders {
			orders[i].AmountPaid = 5
		}
		h.writer.orders[id] = orders
	}
	h.writer.mu.Unlock()
	a = h.passNow(t, a.UID)

	assert.NotEqual(t, CodeDiscountIncomplete, a.ErrorCode, "no kept price, no escalation")
	assert.Len(t, h.writer.disc.refunds, 2, "the refund is sent again after the cleared send")
}

func TestRecoveryOnlyModePassesOnAStateFailure(t *testing.T) {
	h := newDiscountHarness(t)
	h.writer.disc.refundErr = &cvent.Error{Reason: cvent.ReasonRateLimited, Status: 429}
	a := h.stuck(t)
	// A store that cannot be read: the reader logs it, as in the other mode.
	h.r.store = failingByAttendee{h.r.store}

	_, err := h.r.UnsettledOnly().MadeHere(context.Background(), a.Principal, a.EventUID, a.AttendeeID)

	var stateErr *StateError
	assert.ErrorAs(t, err, &stateErr)
}

type failingByAttendee struct{ Attempts }

func (failingByAttendee) ByAttendee(context.Context, string) (*attempts.Attempt, error) {
	return nil, errors.New("kv down")
}

func TestOnlyTheSubmissionThatTakesACodeIsReportedRedeemed(t *testing.T) {
	h := newDiscountHarness(t)
	var redeemed []string
	req := h.discounted("k1", codeFree)
	req.Redeemed = func(_ context.Context, a *attempts.Attempt, code string) {
		redeemed = append(redeemed, a.UID+" "+code)
	}

	a, err := h.r.Register(context.Background(), who, req)
	require.NoError(t, err)
	require.Equal(t, []string{a.UID + " " + codeFree}, redeemed)

	// A replay, and another submission meeting the same reservation, take nothing.
	_, err = h.r.Register(context.Background(), who, req)
	require.NoError(t, err)
	req.IdempotencyKey = "k2"
	req.Submission.DiscountCode = "THIRD"
	_, _ = h.r.Register(context.Background(), who, req)
	assert.Len(t, redeemed, 1)
}
