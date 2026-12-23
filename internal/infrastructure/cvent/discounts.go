// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package cvent

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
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
// an overpayment. The fields read here follow Cvent's published OpenAPI
// document (developers.cvent.com, operations listEventDiscounts,
// listDiscountedAgendaItems and getOrderItems); no live response has been
// compared with it. All of it needs scopes the registration app may lack (see
// RequiredDiscountScopes).

// RequiredDiscountScopes are the Cvent app scopes discount codes need, beyond
// those native registration already uses. The sandbox's separate write app
// ("LFX event registration test write") carried them (#6525, Dec 2); the
// production app is assumed not to. The exact strings are to be confirmed
// against the Cvent app's scope list.
var RequiredDiscountScopes = []string{
	"event/event-discounts:read",  // GET /events/{id}/discounts
	"event/orders:read",           // orders and their items
	"event/discounts:write",       // PUT .../items/{itemId}/discounts/{code}
	"event/event-discounts:write", // POST /events/{id}/discounts (company codes)
	"event/transactions:write",    // POST /events/{id}/transactions (refund)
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
	// means every item, unless LimitedToItems is set.
	AdmissionItemIDs []string
	// LimitedToItems says the code is linked to agenda items, or its links
	// could not be read, so it applies to AdmissionItemIDs only, even when
	// there are none.
	LimitedToItems bool
	// EffectiveFrom and EffectiveTo are the first and last day the code works,
	// as YYYY-MM-DD; empty means no limit.
	EffectiveFrom, EffectiveTo string
	// UsedUp says the code's capacity has no use left.
	UsedUp bool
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

// ListDiscounts reads an event's discount codes, with the admission items
// each is limited to. Volume discounts and flat prices are left out. So is an
// entry that cannot be read, with its shape logged: one entry never fails the
// list. A failed read of either list fails the call.
func (c *Client) ListDiscounts(ctx context.Context, eventID string) ([]Discount, error) {
	if !IsID(eventID) {
		return nil, fail(ReasonInvalidInput, 0)
	}
	path := "/events/" + url.PathEscape(eventID) + "/discounts"
	items, err := c.list(ctx, path, nil)
	if err != nil {
		return nil, err
	}
	discounts := make([]Discount, 0, len(items))
	for _, item := range items {
		d, ok, unreadable := parseDiscount(item)
		if unreadable != "" {
			slog.WarnContext(ctx, "cvent discount skipped: not readable", "field", unreadable, "shape", jsonShape(item))
		}
		if ok {
			discounts = append(discounts, d)
		}
	}
	if len(discounts) == 0 {
		return discounts, nil
	}
	links, err := c.list(ctx, path+"/agenda-items", nil)
	if err != nil {
		return nil, err
	}
	limitToItems(ctx, discounts, links)
	return discounts, nil
}

// parseDiscount reads one entry of the discounts list. ok is false for an
// entry to leave out; unreadable then names the field that could not be read,
// and is empty for a kind of discount this service does not handle.
func parseDiscount(item json.RawMessage) (d Discount, ok bool, unreadable string) {
	var raw struct {
		ID        string `json:"id"`
		Code      string `json:"code"`
		Type      string `json:"type"`
		Active    *bool  `json:"active"`
		AutoApply bool   `json:"autoApply"`
		Stackable bool   `json:"stackable"`
		Method    *struct {
			Type  string   `json:"type"`
			Value *float64 `json:"value"`
		} `json:"method"`
		Capacity *struct {
			Total *int `json:"total"`
			Used  *int `json:"used"`
		} `json:"capacity"`
		EffectiveFrom string `json:"effectiveFrom"`
		EffectiveTo   string `json:"effectiveTo"`
	}
	if err := json.Unmarshal(item, &raw); err != nil {
		var wrong *json.UnmarshalTypeError
		if errors.As(err, &wrong) && wrong.Field != "" {
			return d, false, wrong.Field
		}
		return d, false, "entry"
	}
	switch raw.Type {
	case "VOLUME_DISCOUNT":
		return d, false, ""
	case "DISCOUNT_CODE":
	default:
		return d, false, "type"
	}
	if raw.Method == nil {
		return d, false, "method"
	}
	switch raw.Method.Type {
	case "FLAT_PRICE":
		return d, false, ""
	case "BY_PERCENTAGE":
		d.Kind = DiscountPercent
	case "BY_AMOUNT":
		d.Kind = DiscountAmount
	default:
		return d, false, "method.type"
	}
	v := raw.Method.Value
	switch {
	case v == nil || !finite(v) || *v < 0 || (d.Kind == DiscountPercent && *v > 100):
		return d, false, "method.value"
	case raw.ID == "":
		return d, false, "id"
	case strings.TrimSpace(raw.Code) == "":
		return d, false, "code"
	}
	if raw.Capacity != nil && raw.Capacity.Total != nil {
		// -1 is Cvent's unlimited.
		switch total := *raw.Capacity.Total; {
		case total < -1:
			return d, false, "capacity.total"
		case total >= 0:
			// How many uses are left is not known without the count.
			if raw.Capacity.Used == nil {
				return d, false, "capacity.used"
			}
			d.UsedUp = *raw.Capacity.Used >= total
		}
	}
	for _, date := range []string{raw.EffectiveFrom, raw.EffectiveTo} {
		if _, err := time.Parse(time.DateOnly, date); date != "" && err != nil {
			return d, false, "effectiveFrom/effectiveTo"
		}
	}
	d.ID, d.Code, d.Value, d.Active = raw.ID, raw.Code, *v, raw.Active
	d.AutoApply, d.Stackable = raw.AutoApply, raw.Stackable
	d.EffectiveFrom, d.EffectiveTo = raw.EffectiveFrom, raw.EffectiveTo
	return d, true, ""
}

// limitToItems marks each discount that has agenda item links as limited to
// the admission items among them. A link that cannot be read never widens
// what a code applies to: one that names no discount could be any code's, so
// every discount is then limited to the admission items its readable links
// name, or to none.
func limitToItems(ctx context.Context, discounts []Discount, links []json.RawMessage) {
	linked := map[string]bool{}
	admission := map[string][]string{}
	unknown := false
	for _, link := range links {
		var raw struct {
			ID       string `json:"id"`
			Type     string `json:"type"`
			Discount struct {
				ID string `json:"id"`
			} `json:"discount"`
		}
		// A field of the wrong type is left empty and the others are read.
		err := json.Unmarshal(link, &raw)
		if err != nil || raw.ID == "" || raw.Type == "" || raw.Discount.ID == "" {
			slog.WarnContext(ctx, "cvent discount agenda item link not readable", "shape", jsonShape(link))
		}
		if raw.Discount.ID == "" {
			unknown = true
			continue
		}
		id := strings.ToLower(raw.Discount.ID)
		linked[id] = true
		if raw.Type == "AdmissionItem" && raw.ID != "" {
			admission[id] = append(admission[id], raw.ID)
		}
	}
	for i := range discounts {
		id := strings.ToLower(discounts[i].ID)
		discounts[i].AdmissionItemIDs = admission[id]
		discounts[i].LimitedToItems = unknown || linked[id]
	}
}

// ListOrderItems reads the lines of an order, which carry the item id a
// discount is applied to. Cvent lists order items by event, so they are
// filtered by order, and compared again here, so a filter Cvent ignored cannot
// return another order's line. A line that cannot be read fails the read:
// leaving it out could make an order of several lines look like one of one.
// Everything that needs an item id goes through registration's orderItem.
func (c *Client) ListOrderItems(ctx context.Context, eventID, orderID string) ([]OrderItem, error) {
	if !IsID(eventID) || !IsID(orderID) {
		return nil, fail(ReasonInvalidInput, 0)
	}
	items, err := c.list(ctx, "/events/"+url.PathEscape(eventID)+"/orders/items",
		[][2]string{{"filter", "order.id eq " + Quote(orderID)}})
	if err != nil {
		return nil, err
	}
	out := []OrderItem{}
	for _, item := range items {
		// Whose line it is is read first, on its own: another order's line is
		// left out however unreadable the rest of it is.
		var owner struct {
			Order struct {
				ID string `json:"id"`
			} `json:"order"`
		}
		ownerErr := json.Unmarshal(item, &owner)
		if owner.Order.ID != "" && !SameID(owner.Order.ID, orderID) {
			continue
		}
		var raw struct {
			ID            string   `json:"id"`
			AmountOrdered *float64 `json:"amountOrdered"`
		}
		err := json.Unmarshal(item, &raw)
		if ownerErr != nil || err != nil || raw.ID == "" || owner.Order.ID == "" ||
			!finite(raw.AmountOrdered) {
			slog.WarnContext(ctx, "cvent order item not readable", "shape", jsonShape(item))
			return nil, fail(ReasonBadResponse, 0)
		}
		out = append(out, OrderItem{ID: raw.ID, AmountOrdered: *raw.AmountOrdered})
	}
	return out, nil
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
