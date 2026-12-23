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
	method := map[DiscountKind]string{DiscountPercent: "BY_PERCENTAGE", DiscountAmount: "BY_AMOUNT"}[d.Kind]
	if _, err := time.Parse(time.DateOnly, d.EffectiveTo); err != nil ||
		!IsID(d.EventID) || method == "" || !finite(&d.Value) || d.Value <= 0 ||
		d.Capacity < 1 || d.Capacity > MaxDiscountCapacity ||
		!within(d.Code, MaxDiscountCode) || !within(d.Name, MaxDiscountName) ||
		utf8.RuneCountInString(d.Note) > MaxDiscountNote {
		return "", fail(ReasonInvalidInput, 0)
	}
	type valueMethod struct {
		Type  string  `json:"type"`
		Value float64 `json:"value"`
	}
	type capacity struct {
		Total int `json:"total"`
	}
	body := struct {
		Type   string      `json:"type"`
		Name   string      `json:"name"`
		Code   string      `json:"code"`
		Note   string      `json:"note,omitempty"`
		Method valueMethod `json:"method"`
		// Guests' uses count toward the capacity, as their lines are counted.
		Capacity                     capacity `json:"capacity"`
		IncludeGuestsTowardsCapacity bool     `json:"includeGuestsTowardsCapacity"`
		EffectiveTo                  string   `json:"effectiveTo"`
		Active                       bool     `json:"active"`
		Stackable                    bool     `json:"stackable"`
		AutoApply                    bool     `json:"autoApply"`
		ApplyToAllAgendaItems        bool     `json:"applyToAllAgendaItems"`
	}{
		Type: "DISCOUNT_CODE", Name: d.Name, Code: d.Code, Note: d.Note,
		Method:   valueMethod{method, d.Value},
		Capacity: capacity{d.Capacity}, IncludeGuestsTowardsCapacity: true,
		EffectiveTo: d.EffectiveTo, Active: true, Stackable: false, AutoApply: false,
		ApplyToAllAgendaItems: d.ForAgendaItems,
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

// within reports whether s is set, has no control character and is at most
// limit characters.
func within(s string, limit int) bool {
	return strings.TrimSpace(s) != "" && !hasControlCharacter(s) && utf8.RuneCountInString(s) <= limit
}
