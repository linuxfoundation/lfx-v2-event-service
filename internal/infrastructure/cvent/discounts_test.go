// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package cvent

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	orderID   = "0d0d0d0d-0000-4000-8000-000000000001"
	orderItem = "17e17e17-0000-4000-8000-000000000001"
	secret    = "LFXSECRET100"
)

// specCode is one DISCOUNT_CODE entry in the shape of Cvent's published
// listEventDiscounts response, with made-up values; with replaces fields.
func specCode(id, method string, value float64, with map[string]any) map[string]any {
	entry := map[string]any{"id": id, "code": "TEST-" + id, "name": "Made up " + id, "type": "DISCOUNT_CODE",
		"level": "EVENT", "active": true, "autoApply": false, "stackable": false,
		"method":   map[string]any{"type": method, "value": value},
		"capacity": map[string]any{"total": -1, "used": 3}}
	maps.Copy(entry, with)
	return entry
}

// specLink is one entry of listDiscountedAgendaItems.
func specLink(discountID, kind, agendaItemID string) map[string]any {
	return map[string]any{"id": agendaItemID, "type": kind, "discount": map[string]any{"id": discountID}}
}

// listDiscounts reads the codes from a Cvent that answers with these entries
// and links.
func listDiscounts(t *testing.T, entries, links []any) ([]Discount, []string, error) {
	t.Helper()
	c, fake, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		data := entries
		if strings.HasSuffix(r.URL.Path, "/agenda-items") {
			data = links
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": data, "paging": map[string]any{"_links": map[string]any{}}})
	})
	got, err := c.ListDiscounts(context.Background(), eventID)
	return got, fake.calls, err
}

func TestListDiscountsReadsTheCodes(t *testing.T) {
	got, calls, err := listDiscounts(t, []any{
		specCode("percent", "BY_PERCENTAGE", 100, nil),
		specCode("amount", "BY_AMOUNT", 5.5, map[string]any{"autoApply": true, "stackable": true,
			"effectiveFrom": "2026-01-01", "effectiveTo": "2026-02-01", "capacity": map[string]any{"total": 10, "used": 9}}),
		specCode("usedup", "BY_AMOUNT", 1, map[string]any{"capacity": map[string]any{"total": 10, "used": 10}}),
		specCode("flat", "FLAT_PRICE", 2, nil),
		map[string]any{"id": "volume", "name": "Made up volume", "type": "VOLUME_DISCOUNT", "active": true,
			"method": map[string]any{"type": "BY_PERCENTAGE", "value": 10}, "thresholdLimit": 3, "thresholdType": "ALL"},
	}, []any{})

	require.NoError(t, err)
	assert.Equal(t, []string{"GET /ea/events/" + eventID + "/discounts",
		"GET /ea/events/" + eventID + "/discounts/agenda-items"}, calls)
	assert.Equal(t, []Discount{
		{ID: "percent", Code: "TEST-percent", Kind: DiscountPercent, Value: 100, Active: ptrBool(true)},
		{ID: "amount", Code: "TEST-amount", Kind: DiscountAmount, Value: 5.5, Active: ptrBool(true), AutoApply: true,
			Stackable: true, EffectiveFrom: "2026-01-01", EffectiveTo: "2026-02-01"},
		{ID: "usedup", Code: "TEST-usedup", Kind: DiscountAmount, Value: 1, Active: ptrBool(true), UsedUp: true},
	}, got, "flat prices and volume discounts are left out")
}

func ptrBool(b bool) *bool { return &b }

func TestListDiscountsSkipsAnEntryItCannotRead(t *testing.T) {
	for name, bad := range map[string]map[string]any{
		"no code":        specCode("bad", "BY_AMOUNT", 1, map[string]any{"code": ""}),
		"no id":          specCode("bad", "BY_AMOUNT", 1, map[string]any{"id": ""}),
		"unknown type":   specCode("bad", "BY_AMOUNT", 1, map[string]any{"type": "SECRETTYPE"}),
		"unknown method": specCode("bad", "SECRETMETHOD", 1, nil),
		"no method":      specCode("bad", "BY_AMOUNT", 1, map[string]any{"method": nil}),
		"no value":       specCode("bad", "BY_AMOUNT", 1, map[string]any{"method": map[string]any{"type": "BY_AMOUNT"}}),
		"over 100%":      specCode("bad", "BY_PERCENTAGE", 101, nil),
		"negative":       specCode("bad", "BY_AMOUNT", -1, nil),
		"wrong type":     specCode("bad", "BY_AMOUNT", 1, map[string]any{"active": "SECRETYES"}),
		"bad date":       specCode("bad", "BY_AMOUNT", 1, map[string]any{"effectiveTo": "SECRETDATE"}),
		"bad capacity":   specCode("bad", "BY_AMOUNT", 1, map[string]any{"capacity": map[string]any{"total": -2}}),
		"no used count":  specCode("bad", "BY_AMOUNT", 1, map[string]any{"capacity": map[string]any{"total": 1}}),
		"null used": specCode("bad", "BY_AMOUNT", 1,
			map[string]any{"capacity": map[string]any{"total": 1, "used": nil}}),
		"keyed by code": {"SECRET100": true},
		"keyed by word": {"SECRETWORD": true, "secretword": 1},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)

			got, _, err := listDiscounts(t, []any{bad, specCode("good", "BY_AMOUNT", 1, nil)}, []any{})

			require.NoError(t, err)
			require.Len(t, got, 1)
			assert.Equal(t, "good", got[0].ID)
			assert.Contains(t, logs.String(), "cvent discount skipped")
			for _, value := range []string{"TEST-bad", "Made up", "SECRET", "secret"} {
				assert.NotContains(t, logs.String(), value)
			}
		})
	}
}

func TestListDiscountsLogsOnlyTheShapeOfASkippedEntry(t *testing.T) {
	logs := captureLogs(t)

	_, _, err := listDiscounts(t, []any{specCode("x", "Percent", 10, nil)}, []any{})

	require.NoError(t, err)
	assert.Contains(t, logs.String(), "field=method.type")
	assert.Contains(t, logs.String(), "method:{type:string,value:number}")
	assert.NotContains(t, logs.String(), "TEST-x")
}

func TestListDiscountsReadsTheAdmissionItemLinks(t *testing.T) {
	codes := []any{specCode("ticket", "BY_AMOUNT", 1, nil), specCode("session", "BY_AMOUNT", 1, nil),
		specCode("anything", "BY_AMOUNT", 1, nil), specCode("broken", "BY_AMOUNT", 1, nil)}

	got, _, err := listDiscounts(t, codes, []any{
		specLink("TICKET", "AdmissionItem", itemID),
		specLink("session", "Session", orderItem),
		specLink("broken", "AdmissionItem", ""),
		map[string]any{"id": itemID, "type": "AdmissionItem"},
	})

	require.NoError(t, err)
	require.Len(t, got, 4)
	assert.True(t, got[0].LimitedToItems)
	assert.Equal(t, []string{itemID}, got[0].AdmissionItemIDs)
	for _, d := range got[1:2] {
		assert.True(t, d.LimitedToItems, "a session-only code applies to no ticket")
		assert.Empty(t, d.AdmissionItemIDs)
	}
	assert.True(t, got[2].LimitedToItems, "the link naming no discount could be this code's")
	assert.Empty(t, got[2].AdmissionItemIDs)
	assert.True(t, got[3].LimitedToItems, "a link that cannot be read never widens a code")
	assert.Empty(t, got[3].AdmissionItemIDs)
}

func TestListDiscountsAppliesACodeWithNoLinkToAnyItem(t *testing.T) {
	got, _, err := listDiscounts(t, []any{specCode("a", "BY_AMOUNT", 1, nil), specCode("b", "BY_AMOUNT", 1, nil)},
		[]any{specLink("a", "AdmissionItem", itemID)})

	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.False(t, got[1].LimitedToItems)
}

func TestListDiscountsLimitsEveryCodeWhenNoLinkCanBeRead(t *testing.T) {
	got, _, err := listDiscounts(t, []any{specCode("a", "BY_AMOUNT", 1, nil)},
		[]any{map[string]any{"agendaItem": map[string]any{"id": itemID}}})

	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.True(t, got[0].LimitedToItems)
}

func TestListDiscountsFailsOnABodyItCannotRead(t *testing.T) {
	for name, body := range map[string]string{
		"not json": "<html>TEST-CODE</html>",
		"no data":  `{"discounts":[{"code":"TEST-CODE"}]}`,
		"not list": `{"data":{"code":"TEST-CODE"}}`,
		"array":    `[{"code":"TEST-CODE"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
				_, _ = io.WriteString(w, body)
			})

			_, err := c.ListDiscounts(context.Background(), eventID)

			assert.Equal(t, ReasonBadResponse, reason(t, err))
			assert.NotContains(t, logs.String(), "TEST-CODE")
			if name == "no data" {
				assert.Contains(t, logs.String(), "discounts:[{code:string}]")
			}
		})
	}
	c, fake, _ := newTestClient(t, func(http.ResponseWriter, *http.Request, int) {})
	_, err := c.ListDiscounts(context.Background(), "not-an-id")
	assert.Equal(t, ReasonInvalidInput, reason(t, err))
	assert.Zero(t, fake.callCount())
}

func TestListDiscountsFailsWhenTheLinksCannotBeRead(t *testing.T) {
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		if strings.HasSuffix(r.URL.Path, "/agenda-items") {
			writeJSON(w, http.StatusForbidden, map[string]any{})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{specCode("a", "BY_AMOUNT", 1, nil)}})
	})

	_, err := c.ListDiscounts(context.Background(), eventID)

	assert.Equal(t, ReasonForbidden, reason(t, err), "a code is never taken to apply to more than it does")
}

func TestListOrderItemsReadsTheLines(t *testing.T) {
	line := func(id, order string, amount any) map[string]any {
		return map[string]any{"id": id, "order": map[string]any{"id": order}, "amountOrdered": amount}
	}
	var query string
	c, fake, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		query = r.URL.Query().Get("filter")
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{line(orderItem, strings.ToUpper(orderID), 100),
			line(itemID, eventID, 5), line(itemID, eventID, "unreadable")}})
	})

	got, err := c.ListOrderItems(context.Background(), eventID, orderID)

	require.NoError(t, err)
	assert.Equal(t, []string{"GET /ea/events/" + eventID + "/orders/items?filter=order.id%20eq%20%27" + orderID + "%27"},
		fake.calls)
	assert.Equal(t, "order.id eq '"+orderID+"'", query)
	assert.Equal(t, []OrderItem{{ID: orderItem, AmountOrdered: 100}}, got, "another order's line is never returned")

	for name, bad := range map[string]map[string]any{
		"no amount":  {"id": orderItem, "order": map[string]any{"id": orderID}},
		"no order":   {"id": orderItem, "amountOrdered": 100},
		"no id":      line("", orderID, 100),
		"bad order":  {"id": orderItem, "order": "x", "amountOrdered": 100},
		"bad amount": line(orderItem, orderID, "x"),
	} {
		c, _, _ = newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
			writeJSON(w, http.StatusOK, map[string]any{"data": []any{bad}})
		})
		_, err = c.ListOrderItems(context.Background(), eventID, orderID)
		assert.Equal(t, ReasonBadResponse, reason(t, err), name)
	}
}

func TestApplyDiscountSendsTheProvenShapeAndNeverLogsTheCode(t *testing.T) {
	logs := captureLogs(t)
	var got map[string]any
	c, fake, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &got)
		writeJSON(w, http.StatusCreated, map[string]any{})
	})

	err := c.ApplyDiscount(context.Background(), DiscountApplication{EventID: eventID, OrderID: orderID, ItemID: orderItem,
		Code: "lfx member/20", AmountOrdered: 80})

	require.NoError(t, err)
	assert.Equal(t, []string{"PUT /ea/events/" + eventID + "/orders/" + orderID + "/items/" + orderItem +
		"/discounts/lfx%20member%2F20"}, fake.calls, "the code is one path segment")
	assert.Equal(t, map[string]any{"event": map[string]any{"id": eventID}, "order": map[string]any{"id": orderID},
		"item": map[string]any{"id": orderItem}, "amountOrdered": float64(80)}, got)
	assert.NotContains(t, logs.String(), "member")
}

func TestApplyDiscountStatuses(t *testing.T) {
	for status, want := range map[int]Reason{
		http.StatusBadRequest:          ReasonRejected,
		http.StatusForbidden:           ReasonForbidden,
		http.StatusNotFound:            ReasonNotFound,
		http.StatusConflict:            ReasonRejected,
		http.StatusInternalServerError: ReasonOutcomeUnknown,
	} {
		logs := captureLogs(t)
		c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
			writeJSON(w, status, map[string]any{"message": "code " + secret + " is bad"})
		})

		err := c.ApplyDiscount(context.Background(), DiscountApplication{EventID: eventID, OrderID: orderID, ItemID: orderItem,
			Code: secret})

		assert.Equal(t, want, reason(t, err), "status %d", status)
		assert.NotContains(t, logs.String(), secret, "status %d", status)
	}
}

func TestACodeIsLimitedInCharactersNotBytes(t *testing.T) {
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, http.StatusCreated, map[string]any{})
	})
	apply := func(code string) error {
		return c.ApplyDiscount(context.Background(), DiscountApplication{EventID: eventID, OrderID: orderID,
			ItemID: orderItem, Code: code})
	}

	assert.NoError(t, apply(strings.Repeat("é", 64)), "64 characters is within the limit the API and NormalizeCode allow")
	assert.Equal(t, ReasonInvalidInput, reason(t, apply(strings.Repeat("é", 65))))
}

func TestApplyDiscountRefusesWhatCannotBeSent(t *testing.T) {
	good := DiscountApplication{EventID: eventID, OrderID: orderID, ItemID: orderItem, Code: "A"}
	for name, change := range map[string]func(*DiscountApplication){
		"event":     func(a *DiscountApplication) { a.EventID = "x/../y" },
		"order":     func(a *DiscountApplication) { a.OrderID = "" },
		"item":      func(a *DiscountApplication) { a.ItemID = "" },
		"no code":   func(a *DiscountApplication) { a.Code = " " },
		"long code": func(a *DiscountApplication) { a.Code = string(make([]byte, 65)) },
		"control":   func(a *DiscountApplication) { a.Code = "A\nB" },
		"negative":  func(a *DiscountApplication) { a.AmountOrdered = -1 },
	} {
		t.Run(name, func(t *testing.T) {
			c, fake, _ := newTestClient(t, func(http.ResponseWriter, *http.Request, int) {})
			a := good
			change(&a)

			assert.Equal(t, ReasonInvalidInput, reason(t, c.ApplyDiscount(context.Background(), a)))
			assert.Zero(t, fake.callCount())
		})
	}
}

func TestRefundOverpaymentSendsNoAmount(t *testing.T) {
	var got map[string]any
	c, fake, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &got)
		writeJSON(w, http.StatusCreated, map[string]any{})
	})

	err := c.RefundOverpayment(context.Background(), Refund{EventID: eventID, AttendeeID: attendeeID,
		Date: time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC), Note: "LFX discount code"})

	require.NoError(t, err)
	assert.Equal(t, []string{"POST /ea/events/" + eventID + "/transactions"}, fake.calls)
	assert.Equal(t, map[string]any{"event": map[string]any{"id": eventID}, "attendee": map[string]any{"id": attendeeID},
		"paymentType": "Offline Refund", "paymentMethod": "Other", "partialPayment": true,
		"date": "2026-12-21T10:00:00Z", "paymentNote": "LFX discount code"}, got, "no amount: Cvent refuses one")
	assert.NotContains(t, got, "amount")
}

func TestRefundOverpaymentStatuses(t *testing.T) {
	for status, want := range map[int]Reason{
		http.StatusBadRequest:          ReasonRejected,
		http.StatusForbidden:           ReasonForbidden,
		http.StatusTooManyRequests:     ReasonRateLimited,
		http.StatusInternalServerError: ReasonOutcomeUnknown,
	} {
		c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
			writeJSON(w, status, map[string]any{})
		})

		err := c.RefundOverpayment(context.Background(), Refund{EventID: eventID, AttendeeID: attendeeID, Date: time.Now()})

		assert.Equal(t, want, reason(t, err), "status %d", status)
	}
	c, fake, _ := newTestClient(t, func(http.ResponseWriter, *http.Request, int) {})
	assert.Equal(t, ReasonInvalidInput, reason(t, c.RefundOverpayment(context.Background(), Refund{EventID: eventID})))
	assert.Zero(t, fake.callCount())
}

func TestADiscountCodeIsTemplatedOutOfPathsInLogsAndMetrics(t *testing.T) {
	assert.Equal(t, "/events/{id}/orders/{id}/items/{id}/discounts/{code}",
		pathTemplate("/events/"+eventID+"/orders/"+orderID+"/items/"+orderItem+"/discounts/LFXTEST100"))
	assert.Equal(t, "/events/{id}/discounts", pathTemplate("/events/"+eventID+"/discounts"))
}

func TestGrantedScopesComeFromTheTokenResponse(t *testing.T) {
	c, fake, _ := newTestClient(t, func(http.ResponseWriter, *http.Request, int) {})
	fake.tokenBody = func(w http.ResponseWriter) {
		writeJSON(w, http.StatusOK, map[string]any{"access_token": "t", "expires_in": 3600,
			"scope": "event/event-discounts:read event/orders:read"})
	}

	scopes, known, err := c.GrantedScopes(context.Background())

	require.NoError(t, err)
	assert.True(t, known)
	assert.Equal(t, []string{"event/discounts:write", "event/event-discounts:write", "event/transactions:write"},
		MissingScopes(scopes, RequiredDiscountScopes))

	c, fake, _ = newTestClient(t, func(http.ResponseWriter, *http.Request, int) {})
	fake.tokenBody = func(w http.ResponseWriter) {
		writeJSON(w, http.StatusOK, map[string]any{"access_token": "t", "expires_in": 3600})
	}
	_, known, err = c.GrantedScopes(context.Background())
	require.NoError(t, err)
	assert.False(t, known, "a token response with no scopes cannot be checked")
}
