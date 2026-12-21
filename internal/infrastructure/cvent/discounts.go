// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package cvent

import (
	"context"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

// Discount codes (lfx-self-serve#6555). What is proven on the Cvent test
// event (#6555, Dec 3): GET /events/{id}/discounts lists the codes; PUT
// /events/{id}/orders/{orderId}/items/{itemId}/discounts/{code} applies one;
// POST /events/{id}/transactions with an Offline Refund and no amount refunds
// an overpayment. The field names of the discounts list and the order-item
// read are NOT yet verified against Cvent: see the TODOs. All of it needs
// scopes the registration app may lack (see RequiredDiscountScopes).

// RequiredDiscountScopes are the Cvent app scopes discount codes need, beyond
// those native registration already uses. The sandbox's separate write app
// ("LFX event registration test write") carried them (#6525, Dec 2); the
// production app is assumed not to. The exact strings are to be confirmed
// against the Cvent app's scope list.
var RequiredDiscountScopes = []string{
	"event/event-discounts:read", // GET /events/{id}/discounts
	"event/orders:read",          // orders and their items
	"event/discounts:write",      // PUT .../items/{itemId}/discounts/{code}
	"event/transactions:write",   // POST /events/{id}/transactions (refund)
}

// DiscountKind is how a discount takes its value off a price.
type DiscountKind string

// Discount kinds.
const (
	DiscountPercent DiscountKind = "percent"
	DiscountAmount  DiscountKind = "amount"
)

// Discount is a code an event offers.
type Discount struct {
	ID   string
	Code string
	Kind DiscountKind
	// Value is a percentage (0-100) for DiscountPercent, an amount in major
	// units for DiscountAmount.
	Value float64
	// Active is nil when Cvent did not say: it is never taken as active.
	Active    *bool
	AutoApply bool
	Stackable bool
	// AdmissionItemIDs are the admission items the code applies to; empty
	// means every item.
	AdmissionItemIDs []string
}

// OrderItem is one line of an order.
type OrderItem struct {
	ID            string
	AmountOrdered float64
}

// DiscountApplication applies a code to an order item.
type DiscountApplication struct {
	EventID, OrderID, ItemID string
	// Code is sent in the path and never logged.
	Code string
	// AmountOrdered is the item's amount after the discount.
	AmountOrdered float64
}

// Refund refunds whatever an attendee's order is overpaid by.
type Refund struct {
	EventID, AttendeeID string
	Date                time.Time
	Note                string
}

// ListDiscounts reads an event's discount codes. A code that cannot be read
// fails the read, so a code is never taken to apply to more than it does.
//
// TODO(#6555): verify the field names (type, amount, active, autoApply,
// stackable, admissionItems) on the test event; the shape below is the
// provisional reading of #6555's "percent/amount, active, autoApply,
// stackable".
func (c *Client) ListDiscounts(ctx context.Context, eventID string) ([]Discount, error) {
	if !IsID(eventID) {
		return nil, fail(ReasonInvalidInput, 0)
	}
	items, err := c.list(ctx, "/events/"+url.PathEscape(eventID)+"/discounts", nil)
	if err != nil {
		return nil, err
	}
	return mapAll(items, func(raw struct {
		ID             string   `json:"id"`
		Code           string   `json:"code"`
		Type           string   `json:"type"`
		Amount         *float64 `json:"amount"`
		Active         *bool    `json:"active"`
		AutoApply      bool     `json:"autoApply"`
		Stackable      bool     `json:"stackable"`
		AdmissionItems []struct {
			ID string `json:"id"`
		} `json:"admissionItems"`
	}) (Discount, bool) {
		var kind DiscountKind
		switch strings.ToLower(raw.Type) {
		case "percent", "percentage":
			kind = DiscountPercent
		case "amount", "fixed":
			kind = DiscountAmount
		}
		if raw.ID == "" || strings.TrimSpace(raw.Code) == "" || kind == "" || raw.Amount == nil || !finite(raw.Amount) ||
			*raw.Amount < 0 || (kind == DiscountPercent && *raw.Amount > 100) {
			return Discount{}, false
		}
		d := Discount{ID: raw.ID, Code: raw.Code, Kind: kind, Value: *raw.Amount, Active: raw.Active,
			AutoApply: raw.AutoApply, Stackable: raw.Stackable}
		for _, it := range raw.AdmissionItems {
			if it.ID == "" {
				return Discount{}, false
			}
			d.AdmissionItemIDs = append(d.AdmissionItemIDs, it.ID)
		}
		return d, true
	})
}

// ListOrderItems reads the lines of an order, which carry the item id a
// discount is applied to.
//
// TODO(#6555): UNVERIFIED. No evidence yet of how Cvent exposes an order's
// items to the registration app; GET /events/{id}/orders/{orderId}/items is a
// candidate only. Verify it on the test event before turning the flag on
// (first item of the PR's manual check). Everything that needs an item id
// goes through registration's orderItem, the one place to change.
func (c *Client) ListOrderItems(ctx context.Context, eventID, orderID string) ([]OrderItem, error) {
	if !IsID(eventID) || !IsID(orderID) {
		return nil, fail(ReasonInvalidInput, 0)
	}
	items, err := c.list(ctx, "/events/"+url.PathEscape(eventID)+"/orders/"+url.PathEscape(orderID)+"/items", nil)
	if err != nil {
		return nil, err
	}
	return mapAll(items, func(raw struct {
		ID            string   `json:"id"`
		AmountOrdered *float64 `json:"amountOrdered"`
	}) (OrderItem, bool) {
		if raw.ID == "" || !finite(raw.AmountOrdered) {
			return OrderItem{}, false
		}
		return OrderItem{ID: raw.ID, AmountOrdered: *raw.AmountOrdered}, true
	})
}

// ApplyDiscount sets a code on an order item: a PUT of the item's amount
// after the discount. The write is sent once; on ReasonOutcomeUnknown callers
// read the item back and never rely on sending it again.
func (c *Client) ApplyDiscount(ctx context.Context, a DiscountApplication) error {
	if !IsID(a.EventID) || !IsID(a.OrderID) || !IsID(a.ItemID) || strings.TrimSpace(a.Code) == "" ||
		utf8.RuneCountInString(a.Code) > 64 || hasControlCharacter(a.Code) || a.AmountOrdered < 0 || math.IsNaN(a.AmountOrdered) ||
		math.IsInf(a.AmountOrdered, 0) {
		return fail(ReasonInvalidInput, 0)
	}
	type ref struct {
		ID string `json:"id"`
	}
	body := struct {
		Event         ref     `json:"event"`
		Order         ref     `json:"order"`
		Item          ref     `json:"item"`
		AmountOrdered float64 `json:"amountOrdered"`
	}{ref{a.EventID}, ref{a.OrderID}, ref{a.ItemID}, a.AmountOrdered}
	path := "/events/" + url.PathEscape(a.EventID) + "/orders/" + url.PathEscape(a.OrderID) +
		"/items/" + url.PathEscape(a.ItemID) + "/discounts/" + url.PathEscape(a.Code)
	return c.write(ctx, http.MethodPut, path, body, nil)
}

// RefundOverpayment posts an Offline Refund with no amount, which Cvent
// settles as exactly the order's overpayment (#6555, Dec 3). Sending an
// amount is refused. The write is sent once and never replayed: on
// ReasonOutcomeUnknown callers read the order back.
//
// TODO(#6555): the request body is object-shaped as proven on the test event;
// confirm the response needs no reading.
func (c *Client) RefundOverpayment(ctx context.Context, r Refund) error {
	if !IsID(r.EventID) || !IsID(r.AttendeeID) || r.Date.IsZero() || hasControlCharacter(r.Note) {
		return fail(ReasonInvalidInput, 0)
	}
	type ref struct {
		ID string `json:"id"`
	}
	body := struct {
		Event          ref    `json:"event"`
		Attendee       ref    `json:"attendee"`
		PaymentType    string `json:"paymentType"`
		PaymentMethod  string `json:"paymentMethod"`
		PartialPayment bool   `json:"partialPayment"`
		Date           string `json:"date"`
		PaymentNote    string `json:"paymentNote,omitempty"`
	}{ref{r.EventID}, ref{r.AttendeeID}, "Offline Refund", "Other", true,
		r.Date.UTC().Format("2006-01-02T15:04:05Z"), r.Note}
	return c.write(ctx, http.MethodPost, "/events/"+url.PathEscape(r.EventID)+"/transactions", body, nil)
}

// GrantedScopes returns the scopes Cvent granted the app's token, fetching a
// token if none is cached. known is false when Cvent's token response names
// none, so the caller cannot tell.
func (c *Client) GrantedScopes(ctx context.Context) (scopes []string, known bool, err error) {
	t, err := c.token(ctx)
	if err != nil {
		return nil, false, err
	}
	if strings.TrimSpace(t.Scope) == "" {
		return nil, false, nil
	}
	return strings.Fields(t.Scope), true, nil
}

// MissingScopes returns the required scopes that are not granted.
func MissingScopes(granted, required []string) []string {
	have := map[string]bool{}
	for _, s := range granted {
		have[s] = true
	}
	var missing []string
	for _, s := range required {
		if !have[s] {
			missing = append(missing, s)
		}
	}
	return missing
}
