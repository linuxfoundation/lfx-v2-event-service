// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package cvent

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

// Company codes (#145): creating a discount code and counting its uses. The
// fields follow Cvent's published OpenAPI document (operations
// createEventDiscount, linkAgendaItemToDiscount, listEventDiscounts and
// getOrderItems); no live response has been compared with it.

// Cvent's limits on a new discount code, from the same document.
const (
	MaxDiscountName     = 50
	MaxDiscountCode     = 30
	MaxDiscountNote     = 300
	MaxDiscountCapacity = 32767
)

// NewDiscount is a discount code to create on an event. It is never stackable
// and never applied automatically.
type NewDiscount struct {
	EventID string
	// Name, Code and Note are limited to MaxDiscountName, MaxDiscountCode and
	// MaxDiscountNote characters. Code is never logged.
	Name, Code, Note string
	Kind             DiscountKind
	Value            float64
	// Capacity is how many uses the code has.
	Capacity int
	// EffectiveTo is the last day the code works, as YYYY-MM-DD.
	EffectiveTo string
	// ForAgendaItems limits the code to the agenda items linked to it with
	// LinkDiscountItem.
	ForAgendaItems bool
}

// DiscountState is what Cvent says of one discount code now.
type DiscountState struct {
	ID, Code string
	// Active is nil when Cvent did not say.
	Active *bool
	// Used is capacity.used, nil when Cvent did not say.
	Used *int
}

// maxOrderLinePages bounds reading all of an event's order lines: 200,000 at
// 200 a page, past what other lists are allowed.
const maxOrderLinePages = 1000

// DiscountedItem is an order line that carries discounts.
type DiscountedItem struct {
	Active, Deleted bool
	Discounts       []ItemDiscount
}

// ItemDiscount names a discount on an order line.
type ItemDiscount struct {
	ID, Code string
}

// CreateDiscount creates a discount code and returns its id. It is sent once:
// Cvent takes no idempotency key, so on ReasonOutcomeUnknown the caller looks
// the code up with ListDiscountStates and never sends it again blindly.
func (c *Client) CreateDiscount(ctx context.Context, d NewDiscount) (string, error) {
	body, ok := discountBody(d)
	if !ok {
		return "", fail(ReasonInvalidInput, 0)
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := c.write(ctx, http.MethodPost, "/events/"+url.PathEscape(d.EventID)+"/discounts", body, &created); err != nil {
		return "", err
	}
	if !IsID(created.ID) {
		return "", fail(ReasonOutcomeUnknown, 0)
	}
	return created.ID, nil
}

// LinkDiscountItem limits a discount to an admission item. Linking is a PUT of
// one link, so it is safe to send again.
func (c *Client) LinkDiscountItem(ctx context.Context, eventID, discountID, admissionItemID string) error {
	if !IsID(eventID) || !IsID(discountID) || !IsID(admissionItemID) {
		return fail(ReasonInvalidInput, 0)
	}
	return c.write(ctx, http.MethodPut, "/events/"+url.PathEscape(eventID)+"/discounts/"+
		url.PathEscape(discountID)+"/agenda-items/"+url.PathEscape(admissionItemID), nil, nil)
}

// ListDiscountStates reads every discount code of an event with its use count.
// Cvent cannot filter the list by code, so callers match on their side. A
// volume discount is left out; any other entry that cannot be read, or lacks
// an id or code, fails the call, since it could be the code being looked for.
func (c *Client) ListDiscountStates(ctx context.Context, eventID string) ([]DiscountState, error) {
	if !IsID(eventID) {
		return nil, fail(ReasonInvalidInput, 0)
	}
	items, err := c.list(ctx, "/events/"+url.PathEscape(eventID)+"/discounts", nil)
	if err != nil {
		return nil, err
	}
	out := make([]DiscountState, 0, len(items))
	for _, item := range items {
		var raw struct {
			ID       string `json:"id"`
			Code     string `json:"code"`
			Type     string `json:"type"`
			Active   *bool  `json:"active"`
			Capacity *struct {
				Used *int `json:"used"`
			} `json:"capacity"`
		}
		err := json.Unmarshal(item, &raw)
		if err == nil && raw.Type == "VOLUME_DISCOUNT" {
			continue
		}
		if err != nil || raw.ID == "" || strings.TrimSpace(raw.Code) == "" {
			slog.WarnContext(ctx, "cvent discount not readable", "shape", jsonShape(item))
			return nil, fail(ReasonBadResponse, 0)
		}
		s := DiscountState{ID: raw.ID, Code: raw.Code, Active: raw.Active}
		if raw.Capacity != nil {
			s.Used = raw.Capacity.Used
		}
		out = append(out, s)
	}
	return out, nil
}

// ListDiscountedItems reads an event's order lines and returns those that
// carry a discount. Cvent cannot filter them by discount. A line that cannot
// be read fails the call: leaving it out would undercount.
func (c *Client) ListDiscountedItems(ctx context.Context, eventID string) ([]DiscountedItem, error) {
	if !IsID(eventID) {
		return nil, fail(ReasonInvalidInput, 0)
	}
	items, err := c.listUpTo(ctx, maxOrderLinePages, "/events/"+url.PathEscape(eventID)+"/orders/items",
		[][2]string{{"limit", "200"}})
	if err != nil {
		return nil, err
	}
	out := []DiscountedItem{}
	for _, item := range items {
		// A pointer, so a line that is null does not read as an empty one.
		var raw *struct {
			Active    *bool `json:"active"`
			Deleted   bool  `json:"deleted"`
			Discounts []struct {
				ID   string `json:"id"`
				Code string `json:"code"`
			} `json:"discounts"`
		}
		err := json.Unmarshal(item, &raw)
		if err != nil || raw == nil || (len(raw.Discounts) > 0 && raw.Active == nil) {
			slog.WarnContext(ctx, "cvent order item not readable", "shape", jsonShape(item))
			return nil, fail(ReasonBadResponse, 0)
		}
		if len(raw.Discounts) == 0 {
			continue
		}
		line := DiscountedItem{Active: *raw.Active, Deleted: raw.Deleted}
		for _, d := range raw.Discounts {
			// One that names no discount could be any code's.
			if d.ID == "" && d.Code == "" {
				slog.WarnContext(ctx, "cvent order item not readable", "shape", jsonShape(item))
				return nil, fail(ReasonBadResponse, 0)
			}
			line.Discounts = append(line.Discounts, ItemDiscount{ID: d.ID, Code: d.Code})
		}
		out = append(out, line)
	}
	return out, nil
}

// discountBody is what the service writes for a discount, and false when d
// cannot be one.
func discountBody(d NewDiscount) (map[string]any, bool) {
	method := map[DiscountKind]string{DiscountPercent: "BY_PERCENTAGE", DiscountAmount: "BY_AMOUNT"}[d.Kind]
	if _, err := time.Parse(time.DateOnly, d.EffectiveTo); err != nil ||
		!IsID(d.EventID) || method == "" || !finite(&d.Value) || d.Value <= 0 ||
		d.Capacity < 1 || d.Capacity > MaxDiscountCapacity ||
		!within(d.Code, MaxDiscountCode) || !within(d.Name, MaxDiscountName) ||
		utf8.RuneCountInString(d.Note) > MaxDiscountNote {
		return nil, false
	}
	body := map[string]any{
		"type": "DISCOUNT_CODE", "name": d.Name, "code": d.Code,
		"method":   map[string]any{"type": method, "value": d.Value},
		"capacity": map[string]any{"total": d.Capacity},
		// Guests' uses count toward the capacity, as their lines are counted.
		"includeGuestsTowardsCapacity": true,
		"effectiveTo":                  d.EffectiveTo, "active": true, "stackable": false, "autoApply": false,
		"applyToAllAgendaItems": d.ForAgendaItems,
	}
	if d.Note != "" {
		body["note"] = d.Note
	}
	return body, true
}

// writableDiscountFields are the fields of a discount code an update takes,
// from Cvent's published OpenAPI document (operation updateEventDiscount).
// capacity is set apart.
var writableDiscountFields = []string{"type", "code", "name", "note", "method", "active", "stackable",
	"autoApply", "applyToAllAgendaItems", "includeGuestsTowardsCapacity", "audienceType", "effectiveFrom",
	"effectiveTo"}

// RaiseDiscountCapacity raises a discount code's capacity to d.Capacity. It
// never lowers it: a capacity already at or above that, or unlimited, is left.
//
// Cvent's update replaces the discount, and a field it is not sent reverts to
// its default. So it is sent what the service creates the code with, d, under
// everything Cvent says of the discount now, which keeps what was changed
// there. The update is sent once; on ReasonOutcomeUnknown the caller calls
// again, which reads what Cvent has before writing.
func (c *Client) RaiseDiscountCapacity(ctx context.Context, discountID string, d NewDiscount) error {
	_, err := c.updateDiscount(ctx, discountID, d, func(current map[string]json.RawMessage, body map[string]any) (bool, bool) {
		total, ok := capacityTotal(current)
		if !ok {
			return false, false
		}
		// -1 is Cvent's unlimited.
		return total >= 0 && total < d.Capacity, true
	}, func(body map[string]any) { body["capacity"] = map[string]any{"total": d.Capacity} })
	return err
}

// ExtendDiscountExpiry moves a discount code's last day to d.EffectiveTo. It
// never moves it earlier: a code that already works that long, or has no last
// day, is left. Only the date changes: the capacity and every other field are
// sent as Cvent has them. It reports whether Cvent says the code is active,
// nil when it does not say.
//
// As RaiseDiscountCapacity, the update is sent once; on ReasonOutcomeUnknown
// the caller calls again, which reads what Cvent has before writing.
func (c *Client) ExtendDiscountExpiry(ctx context.Context, discountID string, d NewDiscount) (*bool, error) {
	var total int
	return c.updateDiscount(ctx, discountID, d, func(current map[string]json.RawMessage, _ map[string]any) (bool, bool) {
		var ok bool
		if total, ok = capacityTotal(current); !ok {
			return false, false
		}
		raw, listed := current["effectiveTo"]
		if !listed || string(raw) == "null" {
			return false, true
		}
		var to string
		if json.Unmarshal(raw, &to) != nil {
			return false, false
		}
		if _, err := time.Parse(time.DateOnly, to); err != nil {
			return false, false
		}
		return to < d.EffectiveTo, true
	}, func(body map[string]any) {
		body["capacity"], body["effectiveTo"] = map[string]any{"total": total}, d.EffectiveTo
	})
}

// capacityTotal reads a listed discount's capacity.
func capacityTotal(current map[string]json.RawMessage) (int, bool) {
	var capacity struct {
		Total *int `json:"total"`
	}
	if json.Unmarshal(current["capacity"], &capacity) != nil || capacity.Total == nil {
		return 0, false
	}
	return *capacity.Total, true
}

// updateDiscount replaces a discount code with what Cvent says of it now over
// what the service creates it with, d. check says whether to write, and false
// second when the entry cannot be read; apply sets what changes. It returns
// the active flag Cvent listed.
func (c *Client) updateDiscount(ctx context.Context, discountID string, d NewDiscount,
	check func(current map[string]json.RawMessage, body map[string]any) (write, readable bool),
	apply func(body map[string]any),
) (*bool, error) {
	body, ok := discountBody(d)
	if !ok || !IsID(discountID) {
		return nil, fail(ReasonInvalidInput, 0)
	}
	path := "/events/" + url.PathEscape(d.EventID) + "/discounts"
	items, err := c.list(ctx, path, nil)
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		var current map[string]json.RawMessage
		var id string
		if json.Unmarshal(item, &current) != nil || json.Unmarshal(current["id"], &id) != nil || !SameID(id, discountID) {
			continue
		}
		var kind string
		write, readable := false, false
		if json.Unmarshal(current["type"], &kind) == nil && kind == "DISCOUNT_CODE" {
			write, readable = check(current, body)
		}
		if !readable {
			slog.WarnContext(ctx, "cvent discount not readable", "shape", jsonShape(item))
			return nil, fail(ReasonBadResponse, 0)
		}
		var active *bool
		if raw, listed := current["active"]; listed {
			_ = json.Unmarshal(raw, &active)
		}
		if !write {
			return active, nil
		}
		for _, field := range writableDiscountFields {
			switch value, ok := current[field]; {
			case !ok:
			// Cleared in Cvent: not restored from what the code was created with.
			case string(value) == "null":
				delete(body, field)
			default:
				body[field] = value
			}
		}
		apply(body)
		return active, c.write(ctx, http.MethodPut, path+"/"+url.PathEscape(discountID), body, nil)
	}
	return nil, fail(ReasonNotFound, 0)
}

// within reports whether s is set, has no control character and is at most
// limit characters.
func within(s string, limit int) bool {
	return strings.TrimSpace(s) != "" && !hasControlCharacter(s) && utf8.RuneCountInString(s) <= limit
}
