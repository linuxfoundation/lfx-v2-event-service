// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package cvent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const newCodeValue = "LFX-CANARY234567"

func newDiscount() NewDiscount {
	return NewDiscount{EventID: eventID, Name: "LFX Example 4567", Code: newCodeValue, Note: "note",
		Kind: DiscountPercent, Value: 100, Capacity: 5, EffectiveTo: "2027-03-31"}
}

func TestCreateDiscountSendsTheCodeOnceWithTheLimits(t *testing.T) {
	for name, tc := range map[string]struct {
		kind  DiscountKind
		value float64
		items bool
		want  string
	}{
		"percent of any ticket": {DiscountPercent, 100, false, "BY_PERCENTAGE"},
		"amount off items":      {DiscountAmount, 25.5, true, "BY_AMOUNT"},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			var got map[string]any
			c, fake, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, _ int) {
				body, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(body, &got)
				writeJSON(w, http.StatusCreated, map[string]any{"id": itemID})
			})
			d := newDiscount()
			d.Kind, d.Value, d.ForAgendaItems = tc.kind, tc.value, tc.items

			id, err := c.CreateDiscount(context.Background(), d)

			require.NoError(t, err)
			assert.Equal(t, itemID, id)
			assert.Equal(t, []string{"POST /ea/events/" + eventID + "/discounts"}, fake.calls)
			assert.Equal(t, map[string]any{
				"type": "DISCOUNT_CODE", "name": "LFX Example 4567", "code": newCodeValue, "note": "note",
				"method":   map[string]any{"type": tc.want, "value": tc.value},
				"capacity": map[string]any{"total": float64(5)}, "includeGuestsTowardsCapacity": true,
				"effectiveTo": "2027-03-31", "active": true, "stackable": false, "autoApply": false,
				"applyToAllAgendaItems": tc.items,
			}, got)
			assert.NotContains(t, logs.String(), "CANARY")
		})
	}
}

func TestCreateDiscountOutcomes(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   map[string]any
		want   Reason
	}{
		"server error":  {http.StatusInternalServerError, nil, ReasonOutcomeUnknown},
		"no id":         {http.StatusCreated, map[string]any{}, ReasonOutcomeUnknown},
		"refused":       {http.StatusBadRequest, map[string]any{"message": newCodeValue}, ReasonRejected},
		"missing scope": {http.StatusForbidden, nil, ReasonForbidden},
	} {
		logs := captureLogs(t)
		c, fake, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
			writeJSON(w, tc.status, tc.body)
		})
		_, err := c.CreateDiscount(context.Background(), newDiscount())
		assert.Equal(t, tc.want, reason(t, err), name)
		assert.Equal(t, 1, fake.callCount(), "%s: a create is never sent again", name)
		assert.NotContains(t, logs.String(), "CANARY", name)
		assert.NotContains(t, err.Error(), "CANARY", name)
	}
}

func TestLinkDiscountItemSendsNoBody(t *testing.T) {
	var body []byte
	c, fake, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		body, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusNoContent)
	})

	require.NoError(t, c.LinkDiscountItem(context.Background(), eventID, itemID, orderItem))

	assert.Equal(t, []string{"PUT /ea/events/" + eventID + "/discounts/" + itemID + "/agenda-items/" + orderItem}, fake.calls)
	assert.Empty(t, body)
}

func TestListDiscountStatesAndDiscountedItems(t *testing.T) {
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, n int) {
		if n == 1 {
			writeJSON(w, http.StatusOK, map[string]any{"data": []any{
				map[string]any{"id": itemID, "code": "A", "active": true, "capacity": map[string]any{"used": 2}},
				map[string]any{"id": orderID, "type": "VOLUME_DISCOUNT"},
			}})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{
			map[string]any{"id": "1", "active": true, "discounts": []any{map[string]any{"id": itemID, "code": "A"}}},
			map[string]any{"id": "2", "active": false, "deleted": true, "discounts": []any{map[string]any{"code": "A"}}},
			map[string]any{"id": "3", "active": true},
		}})
	})

	states, err := c.ListDiscountStates(context.Background(), eventID)
	require.NoError(t, err)
	two, active := 2, true
	assert.Equal(t, []DiscountState{{ID: itemID, Code: "A", Active: &active, Used: &two}}, states)

	lines, err := c.ListDiscountedItems(context.Background(), eventID)
	require.NoError(t, err)
	assert.Equal(t, []DiscountedItem{
		{Active: true, Discounts: []ItemDiscount{{ID: itemID, Code: "A"}}},
		{Deleted: true, Discounts: []ItemDiscount{{Code: "A"}}},
	}, lines)
}

func TestAnUnreadableDiscountedItemFailsTheCount(t *testing.T) {
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{
			map[string]any{"id": "1", "discounts": []any{map[string]any{"code": "A"}}},
		}})
	})
	_, err := c.ListDiscountedItems(context.Background(), eventID)
	assert.Equal(t, ReasonBadResponse, reason(t, err), "leaving it out would undercount")
}

func TestAnEntryThatNamesNoDiscountFailsTheRead(t *testing.T) {
	for _, entry := range []any{nil, map[string]any{}, map[string]any{"id": nil, "code": nil}} {
		c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, n int) {
			if n == 1 {
				writeJSON(w, http.StatusOK, map[string]any{"data": []any{entry}})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"data": []any{
				map[string]any{"id": "1", "active": true, "discounts": []any{entry}},
			}})
		})
		_, err := c.ListDiscountStates(context.Background(), eventID)
		assert.Equal(t, ReasonBadResponse, reason(t, err), "discount %v", entry)
		_, err = c.ListDiscountedItems(context.Background(), eventID)
		assert.Equal(t, ReasonBadResponse, reason(t, err), "order line %v", entry)
	}
}

func TestANullOrderLineFailsTheCount(t *testing.T) {
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{nil}})
	})
	_, err := c.ListDiscountedItems(context.Background(), eventID)
	assert.Equal(t, ReasonBadResponse, reason(t, err))
}

func TestOrderLinesAreReadPastTheUsualPageBound(t *testing.T) {
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, n int) {
		page := map[string]any{"data": []any{}}
		if n <= maxPages {
			page["paging"] = map[string]any{"nextToken": strconv.Itoa(n)}
		}
		writeJSON(w, http.StatusOK, page)
	})
	_, err := c.ListDiscountedItems(context.Background(), eventID)
	require.NoError(t, err)
}

func existingDiscount(total int) map[string]any {
	return map[string]any{
		"id": itemID, "type": "DISCOUNT_CODE", "code": newCodeValue, "name": "Renamed in Cvent", "active": false,
		"method":   map[string]any{"type": "BY_PERCENTAGE", "value": 100},
		"capacity": map[string]any{"total": total, "used": 3}, "audienceType": "PRIMARY",
		"effectiveFrom": "2027-01-01", "level": "EVENT", "created": "2026-12-01T00:00:00Z",
	}
}

func TestRaiseDiscountCapacityKeepsWhatCventHas(t *testing.T) {
	logs := captureLogs(t)
	var got map[string]any
	c, fake, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		if r.Method == http.MethodGet {
			writeJSON(w, http.StatusOK, map[string]any{"data": []any{
				map[string]any{"id": orderID, "type": "VOLUME_DISCOUNT"}, existingDiscount(5),
			}})
			return
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &got)
		writeJSON(w, http.StatusOK, existingDiscount(9))
	})
	d := newDiscount()
	d.Capacity = 9

	require.NoError(t, c.RaiseDiscountCapacity(context.Background(), itemID, d))

	assert.Equal(t, []string{"GET /ea/events/" + eventID + "/discounts",
		"PUT /ea/events/" + eventID + "/discounts/" + itemID}, fake.calls)
	assert.Equal(t, map[string]any{
		"type": "DISCOUNT_CODE", "code": newCodeValue, "name": "Renamed in Cvent", "note": "note", "active": false,
		"method":   map[string]any{"type": "BY_PERCENTAGE", "value": float64(100)},
		"capacity": map[string]any{"total": float64(9)}, "audienceType": "PRIMARY", "effectiveFrom": "2027-01-01",
		"effectiveTo": "2027-03-31", "stackable": false, "autoApply": false, "applyToAllAgendaItems": false,
		"includeGuestsTowardsCapacity": true,
	}, got)
	assert.NotContains(t, logs.String(), "CANARY")
}

func TestRaiseDiscountCapacityNeverLowers(t *testing.T) {
	for name, total := range map[string]int{"already there": 9, "above": 20, "unlimited": -1} {
		c, fake, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
			writeJSON(w, http.StatusOK, map[string]any{"data": []any{existingDiscount(total)}})
		})
		d := newDiscount()
		d.Capacity = 9
		require.NoError(t, c.RaiseDiscountCapacity(context.Background(), itemID, d), name)
		assert.Equal(t, 1, fake.callCount(), "%s: nothing is written", name)
	}
}

func TestRaiseDiscountCapacityFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		listed []any
		status int
		want   Reason
		calls  int
	}{
		"not listed":    {[]any{}, 0, ReasonNotFound, 1},
		"no capacity":   {[]any{map[string]any{"id": itemID, "type": "DISCOUNT_CODE"}}, 0, ReasonBadResponse, 1},
		"refused":       {[]any{existingDiscount(1)}, http.StatusBadRequest, ReasonRejected, 2},
		"missing scope": {[]any{existingDiscount(1)}, http.StatusForbidden, ReasonForbidden, 2},
		"server error":  {[]any{existingDiscount(1)}, http.StatusInternalServerError, ReasonOutcomeUnknown, 2},
	} {
		logs := captureLogs(t)
		c, fake, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, _ int) {
			if r.Method == http.MethodGet {
				writeJSON(w, http.StatusOK, map[string]any{"data": tc.listed})
				return
			}
			writeJSON(w, tc.status, map[string]any{"message": newCodeValue})
		})
		err := c.RaiseDiscountCapacity(context.Background(), itemID, newDiscount())
		assert.Equal(t, tc.want, reason(t, err), name)
		assert.Equal(t, tc.calls, fake.callCount(), name)
		assert.NotContains(t, logs.String(), "CANARY", name)
	}
}

func TestRaiseDiscountCapacityDoesNotRestoreWhatCventCleared(t *testing.T) {
	var got map[string]any
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		if r.Method == http.MethodGet {
			current := existingDiscount(5)
			current["note"], current["effectiveTo"] = nil, nil
			writeJSON(w, http.StatusOK, map[string]any{"data": []any{current}})
			return
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &got)
		writeJSON(w, http.StatusOK, existingDiscount(9))
	})
	d := newDiscount()
	d.Capacity, d.Note = 9, "note at create"

	require.NoError(t, c.RaiseDiscountCapacity(context.Background(), itemID, d))

	assert.NotContains(t, got, "note")
	assert.NotContains(t, got, "effectiveTo")
}

func TestExtendDiscountExpiryChangesOnlyTheLastDay(t *testing.T) {
	logs := captureLogs(t)
	var got map[string]any
	current := existingDiscount(5)
	current["effectiveTo"] = "2027-03-31"
	c, fake, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		if r.Method == http.MethodGet {
			writeJSON(w, http.StatusOK, map[string]any{"data": []any{current}})
			return
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &got)
		writeJSON(w, http.StatusOK, current)
	})
	d := newDiscount()
	d.Capacity, d.EffectiveTo = 2, "2027-06-30"

	active, err := c.ExtendDiscountExpiry(context.Background(), itemID, d)

	require.NoError(t, err)
	require.NotNil(t, active)
	assert.False(t, *active)
	assert.Equal(t, []string{"GET /ea/events/" + eventID + "/discounts",
		"PUT /ea/events/" + eventID + "/discounts/" + itemID}, fake.calls)
	assert.Equal(t, map[string]any{
		"type": "DISCOUNT_CODE", "code": newCodeValue, "name": "Renamed in Cvent", "note": "note", "active": false,
		"method":   map[string]any{"type": "BY_PERCENTAGE", "value": float64(100)},
		"capacity": map[string]any{"total": float64(5)}, "audienceType": "PRIMARY", "effectiveFrom": "2027-01-01",
		"effectiveTo": "2027-06-30", "stackable": false, "autoApply": false, "applyToAllAgendaItems": false,
		"includeGuestsTowardsCapacity": true,
	}, got)
	assert.NotContains(t, logs.String(), "CANARY")
}

func TestExtendDiscountExpiryNeverShortens(t *testing.T) {
	for name, to := range map[string]any{"already there": "2027-03-31", "later": "2027-12-31", "no last day": nil} {
		c, fake, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
			current := existingDiscount(5)
			current["effectiveTo"] = to
			writeJSON(w, http.StatusOK, map[string]any{"data": []any{current}})
		})
		_, err := c.ExtendDiscountExpiry(context.Background(), itemID, newDiscount())
		require.NoError(t, err, name)
		assert.Equal(t, 1, fake.callCount(), "%s: nothing is written", name)
	}
}

func TestExtendDiscountExpiryFailures(t *testing.T) {
	unreadable := existingDiscount(5)
	unreadable["effectiveTo"] = "soon"
	older := existingDiscount(5)
	older["effectiveTo"] = "2027-01-31"
	for name, tc := range map[string]struct {
		listed []any
		status int
		want   Reason
	}{
		"not listed":   {[]any{}, 0, ReasonNotFound},
		"unreadable":   {[]any{unreadable}, 0, ReasonBadResponse},
		"refused":      {[]any{older}, http.StatusBadRequest, ReasonRejected},
		"server error": {[]any{older}, http.StatusInternalServerError, ReasonOutcomeUnknown},
	} {
		c, _, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, _ int) {
			if r.Method == http.MethodGet {
				writeJSON(w, http.StatusOK, map[string]any{"data": tc.listed})
				return
			}
			writeJSON(w, tc.status, map[string]any{})
		})
		_, err := c.ExtendDiscountExpiry(context.Background(), itemID, newDiscount())
		assert.Equal(t, tc.want, reason(t, err), name)
	}
}
