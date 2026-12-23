// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"cmp"
	"context"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sync/singleflight"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

// Discount codes (lfx-self-serve#6555), first slice: a person-entered code
// that brings a paid ticket to $0 is registered natively; anything above $0
// goes to Cvent. No code is ever logged in full, sent to analytics or used
// as a metric label.

// maxCodeLength bounds a discount code, in characters.
const maxCodeLength = 64

// DiscountReader reads an event's discount codes. A Tickets without one has
// discount codes off.
type DiscountReader interface {
	ListDiscounts(ctx context.Context, eventID string) ([]cvent.Discount, error)
}

// WithDiscounts turns discount codes on, reading the codes from r. They are
// kept in memory for the form reuse window, like the form read.
func (t *Tickets) WithDiscounts(r DiscountReader) *Tickets {
	t.discounts = r
	return t
}

// DiscountsOn reports whether discount codes are on.
func (t *Tickets) DiscountsOn() bool { return t != nil && t.discounts != nil }

// discountList is an event's discount codes as last read.
type discountList struct {
	items  []cvent.Discount
	readAt time.Time
}

// discountCache holds the discount codes read, by Cvent event ID, and shares
// a read in flight between the callers that need it.
type discountCache struct {
	mu     sync.Mutex
	by     map[string]discountList
	flight singleflight.Group
}

// NormalizeCode returns the code as compared and recorded: trimmed and in
// upper case. It fails with an *InvalidRequestError for a code with inner
// whitespace, a control character or an excessive length. An empty code
// stays empty.
func NormalizeCode(raw string) (string, error) {
	code := strings.TrimSpace(raw)
	if code == "" {
		return "", nil
	}
	if !utf8.ValidString(code) || utf8.RuneCountInString(code) > maxCodeLength ||
		strings.IndexFunc(code, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return "", invalid("discount_code is not a valid code")
	}
	return strings.ToUpper(code), nil
}

// CodeHint is what a log may say about a code: its last two characters.
func CodeHint(code string) string {
	r := []rune(code)
	if len(r) <= 4 {
		return "***"
	}
	return "***" + string(r[len(r)-2:])
}

// DiscountReason says why a code does not apply. Reasons are safe to return.
type DiscountReason string

// Reasons a discount code does not apply.
const (
	// DiscountUnknown means the event has no such code.
	DiscountUnknown DiscountReason = "unknown_code"
	// DiscountInactive means the code exists but cannot be used: it is not
	// active, it is outside its dates, or it has no use left.
	DiscountInactive DiscountReason = "inactive"
	// DiscountNotApplicable means the code does not apply to the ticket.
	DiscountNotApplicable DiscountReason = "not_applicable"
	// DiscountAutoApplied means Cvent applies the code by itself, so a person
	// does not enter it.
	DiscountAutoApplied DiscountReason = "auto_applied"
	// DiscountNotNeeded means the ticket is free.
	DiscountNotNeeded DiscountReason = "not_needed"
	// DiscountPriceUnknown means the ticket's price is not certain, so no
	// price after the code can be shown.
	DiscountPriceUnknown DiscountReason = "price_unknown"
)

// DiscountCheck is what a code does to a ticket's price.
type DiscountCheck struct {
	// Valid says the code applies. When false, Reason says why.
	Valid  bool
	Reason DiscountReason
	// Code is the code as the event spells it; never log it in full.
	Code     string
	Currency string
	// PriceBeforeMinor and PriceAfterMinor are in the currency's minor units.
	PriceBeforeMinor int64
	PriceAfterMinor  int64
	// Native says the person registers here: the price after the code is zero,
	// or the ticket is free and needs no code. Otherwise they register on
	// Cvent, at FallbackURL.
	Native      bool
	FallbackURL string
}

// CheckDiscount says what the code does to the ticket's price, from a read of
// the event's form (the kept read, or a new one) and its discount codes. It
// fails with the config errors of Native, ErrTicketNotOffered, an
// *UnavailableError, an *UpstreamError, or an *InvalidRequestError for a
// malformed code. A code that simply does not apply is a result, not an
// error. It writes nothing.
func (t *Tickets) CheckDiscount(ctx context.Context, eventUID, registrationTypeID, admissionItemID, rawCode string) (*DiscountCheck, error) {
	if !t.DiscountsOn() {
		return nil, &UnavailableError{Reason: ReasonDiscountsOff}
	}
	code, err := NormalizeCode(rawCode)
	if err != nil {
		return nil, err
	}
	if code == "" {
		return nil, invalid("discount_code is required")
	}
	event, approved, err := t.approvedTicket(eventUID, registrationTypeID, admissionItemID)
	if err != nil {
		return nil, err
	}
	data, err := t.formData(ctx, event.CventEventID)
	if err != nil {
		return nil, err
	}
	form, err := data.configOnForm(event)
	if err != nil {
		logUnavailable(ctx, eventUID, err)
		return nil, err
	}
	if err := data.check(form.questions); err != nil {
		logUnavailable(ctx, eventUID, err)
		return nil, err
	}
	return t.checkCode(ctx, eventUID, event, *approved, data, code)
}

// checkCode applies code to the approved ticket's price.
func (t *Tickets) checkCode(ctx context.Context, eventUID string, event config.EventRegistration, approved config.Ticket,
	data *cventData, code string) (*DiscountCheck, error) {
	ticket, reason := data.evaluate(approved)
	if reason == "" {
		// Free already: the person registers here, and the code is not applied.
		return &DiscountCheck{Reason: DiscountNotNeeded, Currency: ticket.Fee.Currency, Native: true}, nil
	}
	if reason != ReasonNotFree {
		return nil, &UnavailableError{Reason: reason}
	}
	fallback := cmp.Or(approved.RegistrationURL, event.FallbackURL)
	paid, reason := data.paidTicket(approved, fallback)
	if reason != "" {
		// Without a certain price there is nothing to show before or after.
		return nil, &UnavailableError{Reason: reason}
	}
	discounts, err := t.discountList(ctx, event.CventEventID)
	if err != nil {
		return nil, err
	}
	res := &DiscountCheck{Currency: paid.Fee.Currency, PriceBeforeMinor: paid.Fee.AmountMinor,
		PriceAfterMinor: paid.Fee.AmountMinor, FallbackURL: fallback}
	d, why := findDiscount(discounts, code, paid.AdmissionItemID, t.today(data.event.Timezone))
	if why != "" {
		res.Reason = why
		return res, nil
	}
	after, ok := priceAfter(paid.Fee, d)
	if !ok {
		res.Reason = DiscountPriceUnknown
		return res, nil
	}
	res.Valid, res.Code, res.PriceAfterMinor, res.Native = true, d.Code, after, after == 0
	slog.InfoContext(ctx, "discount code checked", "event_uid", eventUID, "code_hint", CodeHint(code),
		"native", res.Native)
	return res, nil
}

// today is the date now in the event's time zone, or in UTC when it has none
// Go knows, as YYYY-MM-DD.
func (t *Tickets) today(timezone string) string {
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		loc = time.UTC
	}
	return t.now().In(loc).Format(time.DateOnly)
}

// findDiscount finds the code among an event's discounts and checks it
// applies to the admission item: active, within its dates (both days
// included) on today, with a use left, not applied by Cvent itself, and for
// this item. One code only, never combined with another.
func findDiscount(discounts []cvent.Discount, code, admissionItemID, today string) (cvent.Discount, DiscountReason) {
	i := slices.IndexFunc(discounts, func(d cvent.Discount) bool { return strings.EqualFold(strings.TrimSpace(d.Code), code) })
	if i < 0 {
		return cvent.Discount{}, DiscountUnknown
	}
	d := discounts[i]
	switch {
	case d.Active == nil || !*d.Active, d.UsedUp,
		d.EffectiveFrom != "" && today < d.EffectiveFrom, d.EffectiveTo != "" && today > d.EffectiveTo:
		return cvent.Discount{}, DiscountInactive
	case d.AutoApply:
		return cvent.Discount{}, DiscountAutoApplied
	case (d.LimitedToItems || len(d.AdmissionItemIDs) > 0) && !slices.ContainsFunc(d.AdmissionItemIDs,
		func(id string) bool { return strings.EqualFold(id, admissionItemID) }):
		return cvent.Discount{}, DiscountNotApplicable
	}
	return d, ""
}

// priceAfter returns the ticket's price after the discount, in minor units,
// never below zero. A percentage is rounded to the nearest minor unit, half
// up. An amount in a currency not listed is refused.
func priceAfter(price Fee, d cvent.Discount) (int64, bool) {
	switch d.Kind {
	case cvent.DiscountPercent:
		if d.Value < 0 || d.Value > 100 || math.IsNaN(d.Value) {
			return 0, false
		}
		// price * (100 - p) / 100, rounded half up, in float: prices are far
		// below 2^53 minor units.
		return int64(math.Floor(float64(price.AmountMinor)*(100-d.Value)/100 + 0.5)), true
	case cvent.DiscountAmount:
		off, ok := minorUnits(d.Value, price.Currency)
		if !ok {
			return 0, false
		}
		return max(0, price.AmountMinor-off), true
	}
	return 0, false
}

// approvedTicket finds the approved public ticket of the event.
func (t *Tickets) approvedTicket(eventUID, registrationTypeID, admissionItemID string) (config.EventRegistration, *config.Ticket, error) {
	event, err := t.events.Native(eventUID)
	if err != nil {
		return config.EventRegistration{}, nil, err
	}
	for i, ticket := range event.Tickets {
		if strings.EqualFold(ticket.RegistrationTypeID, registrationTypeID) &&
			strings.EqualFold(ticket.AdmissionItemID, admissionItemID) {
			if ticket.Eligibility != config.EligibilityPublic {
				break
			}
			return event, &event.Tickets[i], nil
		}
	}
	return config.EventRegistration{}, nil, ErrTicketNotOffered
}

// formData returns the event's form read: the kept one, or a new one, kept.
func (t *Tickets) formData(ctx context.Context, cventEventID string) (*cventData, error) {
	if data := t.recent(ctx, cventEventID); data != nil {
		return data, nil
	}
	readAt := t.now()
	data, err := t.read(ctx, cventEventID)
	if err != nil {
		return nil, err
	}
	t.remember(ctx, cventEventID, data, readAt)
	return data, nil
}

// discountList returns the event's discount codes, as read less than the
// reuse window ago, or read now. A failed read is an *UpstreamError: a code
// is never judged on codes that could not be read.
func (t *Tickets) discountList(ctx context.Context, cventEventID string) ([]cvent.Discount, error) {
	t.codes.mu.Lock()
	cached, ok := t.codes.by[cventEventID]
	t.codes.mu.Unlock()
	if ok && t.reuse > 0 && t.now().Sub(cached.readAt) < t.reuse {
		return cached.items, nil
	}
	// Concurrent checks of one event, whoever makes them, share one read, so
	// they cannot multiply Cvent's paginated calls.
	ch := t.codes.flight.DoChan(cventEventID, func() (any, error) {
		readAt := t.now()
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), formReadTimeout)
		defer cancel()
		items, err := t.discounts.ListDiscounts(readCtx, cventEventID)
		if err != nil {
			return nil, err
		}
		t.codes.mu.Lock()
		if t.codes.by == nil {
			t.codes.by = map[string]discountList{}
		}
		t.codes.by[cventEventID] = discountList{items: items, readAt: readAt}
		t.codes.mu.Unlock()
		return items, nil
	})
	// Each caller stops waiting when it goes away, without cancelling the
	// read the others share.
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, &UpstreamError{Err: res.Err}
		}
		return res.Val.([]cvent.Discount), nil
	}
}
