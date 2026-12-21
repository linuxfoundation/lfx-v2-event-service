// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package cvent

import (
	"context"
	"encoding/json"
	"io"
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

func TestListDiscountsReadsTheCodes(t *testing.T) {
	c, fake, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{
			map[string]any{"id": "d1", "code": "LFXTEST100", "type": "Percent", "amount": 100, "active": true,
				"autoApply": false, "stackable": false},
			map[string]any{"id": "d2", "code": "FIVEOFF", "type": "Amount", "amount": 5.5,
				"admissionItems": []any{map[string]any{"id": itemID}}},
		}})
	})

	got, err := c.ListDiscounts(context.Background(), eventID)

	require.NoError(t, err)
	assert.Equal(t, []string{"GET /ea/events/" + eventID + "/discounts"}, fake.calls)
	require.Len(t, got, 2)
	assert.Equal(t, Discount{ID: "d1", Code: "LFXTEST100", Kind: DiscountPercent, Value: 100, Active: ptrBool(true)}, got[0])
	assert.Nil(t, got[1].Active, "an active flag Cvent did not send is never taken as active")
	assert.Equal(t, DiscountAmount, got[1].Kind)
	assert.Equal(t, []string{itemID}, got[1].AdmissionItemIDs)
}

func ptrBool(b bool) *bool { return &b }

func TestListDiscountsFailsOnACodeItCannotRead(t *testing.T) {
	for name, item := range map[string]map[string]any{
		"no code":      {"id": "d", "type": "Percent", "amount": 10},
		"no amount":    {"id": "d", "code": "A", "type": "Percent"},
		"unknown type": {"id": "d", "code": "A", "type": "Cash", "amount": 10},
		"over 100%":    {"id": "d", "code": "A", "type": "Percent", "amount": 101},
		"negative":     {"id": "d", "code": "A", "type": "Amount", "amount": -1},
		"no id":        {"code": "A", "type": "Percent", "amount": 10},
	} {
		t.Run(name, func(t *testing.T) {
			c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeJSON(w, http.StatusOK, map[string]any{"data": []any{item}})
			})

			_, err := c.ListDiscounts(context.Background(), eventID)

			assert.Equal(t, ReasonBadResponse, reason(t, err), "a code is never taken to apply to more than it does")
		})
	}
	c, fake, _ := newTestClient(t, func(http.ResponseWriter, *http.Request, int) {})
	_, err := c.ListDiscounts(context.Background(), "not-an-id")
	assert.Equal(t, ReasonInvalidInput, reason(t, err))
	assert.Zero(t, fake.callCount())
}

func TestListOrderItemsReadsTheLines(t *testing.T) {
	c, fake, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{map[string]any{"id": orderItem, "amountOrdered": 100}}})
	})

	got, err := c.ListOrderItems(context.Background(), eventID, orderID)

	require.NoError(t, err)
	assert.Equal(t, []string{"GET /ea/events/" + eventID + "/orders/" + orderID + "/items"}, fake.calls)
	assert.Equal(t, []OrderItem{{ID: orderItem, AmountOrdered: 100}}, got)

	c, _, _ = newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{map[string]any{"id": orderItem}}})
	})
	_, err = c.ListOrderItems(context.Background(), eventID, orderID)
	assert.Equal(t, ReasonBadResponse, reason(t, err), "an item without an amount is not a zero one")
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
	assert.Equal(t, []string{"event/discounts:write", "event/transactions:write"},
		MissingScopes(scopes, RequiredDiscountScopes))

	c, fake, _ = newTestClient(t, func(http.ResponseWriter, *http.Request, int) {})
	fake.tokenBody = func(w http.ResponseWriter) {
		writeJSON(w, http.StatusOK, map[string]any{"access_token": "t", "expires_in": 3600})
	}
	_, known, err = c.GrantedScopes(context.Background())
	require.NoError(t, err)
	assert.False(t, known, "a token response with no scopes cannot be checked")
}
