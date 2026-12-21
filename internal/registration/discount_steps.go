// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// A native registration with a discount code is Phase 0's scenario C
// (lfx-self-serve#6555): Cvent books the full price when the attendee is
// created, so the code is applied to the order item and the overpayment
// refunded. The attempt stays awaiting_confirmation through all of it, with
// its step recorded (attempts.DiscountStep); only a read of the order showing
// nothing owed, ordered or paid, confirms it. Every pass reads before it
// writes, each write is recorded before it is sent and is sent at most once
// per window, and a refund is never sent twice.

// Safe error codes of discount recovery.
const (
	// CodeDiscountPending means the order does not show the discount's end
	// state yet: a write is in flight or Cvent's order total lags. It is
	// looked at again, and escalates like any attempt not settled.
	CodeDiscountPending = "discount_pending"
	// CodeDiscountIncomplete means a discount write was sent and the order
	// still does not show it after the window, or the order cannot be read
	// as one item. The reservation is kept for an operator, who may find the
	// order overpaid.
	CodeDiscountIncomplete = "discount_incomplete"
	// CodeDiscountRefused means Cvent refused a discount write, so the order
	// stays at full price. An operator decides.
	CodeDiscountRefused = "discount_refused"
)

// discountWriteWindow is how long a sent discount write is waited for before
// it is taken as not applied. It outlasts Cvent's order total lag (about 20 s)
// many times over.
var discountWriteWindow = 10 * time.Minute

// maxApplySends bounds the sends of the discount itself: setting the same
// amount again is the one write that is safe to send twice. A refund is sent
// once.
const maxApplySends = 2

// discountOutcome is what a discount pass found.
type discountOutcome int

const (
	// discountDone: the discount is applied and the order is at its end
	// state; the usual checks go on.
	discountDone discountOutcome = iota
	// discountWait: not settled yet; the attempt is looked at again.
	discountWait
	// discountStop: the pass escalated the attempt.
	discountStop
)

// orderItem returns the one line of the order a discount is applied to, or
// nil when the order has several or none, which no code here can tell apart.
//
// TODO(#6555): UNVERIFIED. This is the only place that reads an order's item
// id: ListOrderItems is a candidate endpoint that has not been tried on the
// Cvent test event. Verify it there before turning discounts on.
func (r *Registrar) orderItem(ctx context.Context, eventID, orderID string) (*cvent.OrderItem, error) {
	items, err := r.cvent.ListOrderItems(ctx, eventID, orderID)
	if err != nil {
		return nil, err
	}
	if len(items) != 1 {
		return nil, nil
	}
	return &items[0], nil
}

// discountPass takes an attempt with a discount code one step further, from
// what Cvent shows. orders are the attendee's orders as just read.
func (r *Registrar) discountPass(ctx context.Context, logger *slog.Logger, eventID string, p *attempts.Pass,
	at *cvent.Attendee, orders []cvent.Order) (discountOutcome, string, error) {
	var live []cvent.Order
	for _, o := range orders {
		if !o.Cancelled {
			live = append(live, o)
		}
	}
	switch len(live) {
	case 0:
		return discountWait, CodeBalanceUnknown, nil
	case 1:
	default:
		_, _, err := r.escalate(ctx, logger, p, CodeDiscountIncomplete)
		return discountStop, "", err
	}
	o := live[0]
	d := p.Attempt.Progress.Discount
	if d.Step.AtLeast(attempts.DiscountApplied) && o.AmountOrdered == 0 && o.AmountPaid == 0 && o.AmountDue == 0 {
		// The totals may lag an item changed after the refund: settle only
		// when the one line is still the discounted one, at zero.
		item, err := r.orderItem(ctx, eventID, o.ID)
		switch {
		case badResponse(err):
			return discountWait, CodeDiscountPending, nil
		case err != nil:
			return discountWait, "", err
		case item == nil || (d.ItemID != "" && !cvent.SameID(item.ID, d.ItemID)) || item.AmountOrdered != 0:
			logger.ErrorContext(ctx, "the order changed after the discount was applied; not settling it")
			_, _, err := r.escalate(ctx, logger, p, CodeDiscountIncomplete)
			return discountStop, "", err
		}
		return discountDone, "", nil
	}
	now := r.now()
	if !d.Step.AtLeast(attempts.DiscountApplied) {
		return r.applyDiscount(ctx, logger, eventID, p, at, o, now)
	}
	return r.refundDiscount(ctx, logger, eventID, p, at, o, now)
}

// applyDiscount is the discount's own write, for an attempt that has not seen
// it applied.
func (r *Registrar) applyDiscount(ctx context.Context, logger *slog.Logger, eventID string, p *attempts.Pass,
	at *cvent.Attendee, o cvent.Order, now time.Time) (discountOutcome, string, error) {
	item, err := r.orderItem(ctx, eventID, o.ID)
	switch {
	case badResponse(err):
		return discountWait, CodeDiscountPending, nil
	case err != nil:
		return discountWait, "", err
	case item == nil:
		_, _, err := r.escalate(ctx, logger, p, CodeDiscountIncomplete)
		return discountStop, "", err
	}
	d := p.Attempt.Progress.Discount
	if d.ItemID != "" && !cvent.SameID(item.ID, d.ItemID) {
		// A line other than the one the discount was sent for: never judge,
		// record or send the code against it.
		logger.ErrorContext(ctx, "the order item is not the one the discount was sent for")
		_, _, err := r.escalate(ctx, logger, p, CodeDiscountIncomplete)
		return discountStop, "", err
	}
	charged := o.AmountOrdered != 0 || o.AmountPaid != 0 || o.AmountDue != 0
	if item.AmountOrdered == 0 && (charged || d.Step == attempts.DiscountApplying) {
		// The item shows the discounted amount: applied, whoever sent it.
		if _, err := p.RecordDiscount(ctx, attempts.DiscountApplied, item.ID, false); err != nil {
			return discountWait, "", err
		}
		logger.InfoContext(ctx, "discount found applied", "code_hint", CodeHint(p.Attempt.DiscountCode))
		return r.refundDiscount(ctx, logger, eventID, p, at, o, now)
	}
	if item.AmountOrdered == 0 {
		// Nothing charged yet: Cvent books the price after the create.
		return discountWait, CodeDiscountPending, nil
	}
	if d.Step == attempts.DiscountApplying && now.Before(d.SentAt.Add(discountWriteWindow)) {
		return discountWait, CodeDiscountPending, nil
	}
	if d.Step == attempts.DiscountApplying && d.Tries >= maxApplySends {
		logger.ErrorContext(ctx, "discount sent but the order item is still at full price")
		_, _, err := r.escalate(ctx, logger, p, CodeDiscountIncomplete)
		return discountStop, "", err
	}
	if d.Currency != "" {
		// Zero is the price after the code only for the price it was validated
		// against: a $10 code on a ticket now booked at $20 leaves $10.
		if live, ok := minorUnits(item.AmountOrdered, d.Currency); !ok || live != d.PriceMinor {
			logger.ErrorContext(ctx, "the order item's price is not the one the discount was validated against; not applying it")
			_, _, err := r.escalate(ctx, logger, p, CodeDiscountIncomplete)
			return discountStop, "", err
		}
	}
	code := p.Attempt.DiscountCode
	if code == "" {
		// Sealed code lost: nothing to apply, and nothing safe to do.
		_, _, err := r.escalate(ctx, logger, p, CodeDiscountIncomplete)
		return discountStop, "", err
	}
	// Recorded before the write is sent, so a send whose outcome is never
	// recorded is still known to have happened.
	if _, err := p.RecordDiscount(ctx, attempts.DiscountApplying, item.ID, true); err != nil {
		return discountWait, "", err
	}
	wctx, cancel := writeCtx(ctx)
	err = r.cvent.ApplyDiscount(wctx, cvent.DiscountApplication{EventID: eventID, OrderID: o.ID, ItemID: item.ID,
		Code: code, AmountOrdered: 0})
	cancel()
	switch {
	case err == nil:
		logger.InfoContext(ctx, "discount applied", "code_hint", CodeHint(code))
		if _, err := p.RecordDiscount(ctx, attempts.DiscountApplied, "", false); err != nil {
			return discountWait, "", err
		}
		return r.refundDiscount(ctx, logger, eventID, p, at, o, now)
	case notSent(err):
		// Not sent, or not processed, and safe to send again.
		if _, cerr := p.ClearDiscountSend(ctx); cerr != nil {
			return discountWait, "", cerr
		}
		// The error itself, so an outage is not counted as a settlement miss.
		return discountWait, "", err
	case writeNotProcessed(err):
		logger.ErrorContext(ctx, "cvent refused the discount; the order stays at full price",
			"code_hint", CodeHint(code), log.ErrKey, err)
		_, _, err := r.escalate(ctx, logger, p, CodeDiscountRefused)
		return discountStop, "", err
	}
	// Unknown outcome: read the item next pass.
	logger.WarnContext(ctx, "cvent discount outcome unknown; reading the order item back", log.ErrKey, err)
	return discountWait, CodeDiscountPending, nil
}

// refundDiscount is the refund of the overpayment, for an attempt whose item
// shows the discount. It is sent at most once.
func (r *Registrar) refundDiscount(ctx context.Context, logger *slog.Logger, eventID string, p *attempts.Pass,
	at *cvent.Attendee, o cvent.Order, now time.Time) (discountOutcome, string, error) {
	d := p.Attempt.Progress.Discount
	if o.AmountPaid <= 0 {
		// Nothing left to refund: the order total may still be catching up.
		return discountWait, CodeDiscountPending, nil
	}
	if d.Step.AtLeast(attempts.DiscountRefunding) && !d.SentAt.IsZero() {
		// A refund was sent (a send Cvent did not process is cleared, and sent
		// again): never send it again. Wait for the order to show
		// it, and after the window hand it to an operator.
		if now.Before(d.SentAt.Add(discountWriteWindow)) {
			return discountWait, CodeDiscountPending, nil
		}
		logger.ErrorContext(ctx, "discount refund sent but the order still shows an overpayment")
		_, _, err := r.escalate(ctx, logger, p, CodeDiscountIncomplete)
		return discountStop, "", err
	}
	// The order may have changed since the discount was applied, or since an
	// earlier pass: the refund returns the whole overpayment, so it is sent
	// only for the one line the discount was applied to, still at zero.
	item, err := r.orderItem(ctx, eventID, o.ID)
	switch {
	case badResponse(err):
		return discountWait, CodeDiscountPending, nil
	case err != nil:
		return discountWait, "", err
	case item == nil || (d.ItemID != "" && !cvent.SameID(item.ID, d.ItemID)) || item.AmountOrdered != 0:
		logger.ErrorContext(ctx, "the order changed after the discount was applied; not refunding it")
		_, _, err := r.escalate(ctx, logger, p, CodeDiscountIncomplete)
		return discountStop, "", err
	}
	if d.Currency != "" {
		// The refund returns the overpayment, so the order must have been paid
		// at least the item's price from before the discount: the price the
		// apply step required the live item to show (PriceMinor). Tax or a
		// fee on the order makes it more, which is refunded with it, not an
		// escalation; less than the price is a payment this code does not
		// account for.
		if paid, ok := minorUnits(o.AmountPaid, d.Currency); !ok || paid < d.PriceMinor {
			logger.ErrorContext(ctx, "the order was paid less than the item's price before the discount; not refunding it")
			_, _, err := r.escalate(ctx, logger, p, CodeDiscountIncomplete)
			return discountStop, "", err
		}
	}
	if _, err := p.RecordDiscount(ctx, attempts.DiscountRefunding, "", true); err != nil {
		return discountWait, "", err
	}
	wctx, cancel := writeCtx(ctx)
	err = r.cvent.RefundOverpayment(wctx, cvent.Refund{EventID: eventID, AttendeeID: at.ID, Date: now,
		Note: "LFX discount code"})
	cancel()
	switch {
	case err == nil:
		logger.InfoContext(ctx, "discount overpayment refunded")
		if _, err := p.RecordDiscount(ctx, attempts.DiscountRefunded, "", false); err != nil {
			return discountWait, "", err
		}
		return discountWait, CodeDiscountPending, nil
	case notSent(err):
		// Not sent, or not processed, and safe to send again.
		if _, cerr := p.ClearDiscountSend(ctx); cerr != nil {
			return discountWait, "", cerr
		}
		// The error itself, so an outage is not counted as a settlement miss.
		return discountWait, "", err
	case writeNotProcessed(err):
		logger.ErrorContext(ctx, "cvent refused the discount refund; the order is overpaid", log.ErrKey, err)
		_, _, err := r.escalate(ctx, logger, p, CodeDiscountRefused)
		return discountStop, "", err
	}
	logger.WarnContext(ctx, "cvent discount refund outcome unknown; reading the order back", log.ErrKey, err)
	return discountWait, CodeDiscountPending, nil
}

// notSent reports whether a write failed before Cvent could judge it, or only
// because of its rate or quota, which says nothing against the write: the rate
// limiter or the token request failed (network, a server error from the token
// endpoint), Cvent answered 429, or it rejected a token the client
// has since dropped (401, so the next send uses a fresh one). A write that reached Cvent and failed is
// an outcome unknown, never one of these.
func notSent(err error) bool {
	var e *cvent.Error
	if !errors.As(err, &e) {
		return false
	}
	switch e.Reason {
	case cvent.ReasonRateLimited, cvent.ReasonQuotaExhausted, cvent.ReasonNetwork, cvent.ReasonServerError,
		cvent.ReasonUnauthorized:
		return true
	}
	return false
}

// discountWriteTimeout bounds one discount write, the wait for Cvent's rate
// limiter included, so a slow limiter or Cvent never holds a pass past its
// lease (attempts.PassLease) or a request past its budget by much.
const discountWriteTimeout = 30 * time.Second

// writeCtx lets a discount write finish even if the caller goes away, as an
// attendee write does, but only within discountWriteTimeout.
func writeCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), discountWriteTimeout)
}
