// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package cvent

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
)

// fieldNames are the keys a shape may show: those of Cvent's published
// schemas for these reads, and likely other spellings of them. Any other key
// is shown as "?", since a key could itself be a code, an email or an id.
var fieldNames = func() map[string]bool {
	m := map[string]bool{}
	for _, name := range strings.Fields(`
		_links href next prev self data paging limit token nextToken currentToken previousToken totalCount
		items discounts discount results value values total used count remaining unlimited
		id code name type level kind status note active stackable autoApply method methodType capacity
		audienceType includeGuestsTowardsCapacity applyToAllAgendaItems applyToAllEvents
		effectiveFrom effectiveTo startDate endDate expirationDate created createdBy lastModified lastModifiedBy
		amount amountOrdered amountPaid amountDue percent percentage price fee quantity currency
		discountCode discountType discountValue discountMethod discountAmount
		thresholdType thresholdLimit interval includePrimaryRegistrant
		agendaItem agendaItems admissionItem admissionItems productId product event order orderItem attendee
		guest guestDetail deleted tiered productPriceTierAmount generalLedgerItems`) {
		m[name] = true
	}
	return m
}()

const (
	shapeDepth = 3
	shapeKeys  = 40
)

// jsonShape describes a JSON value for a log, by its key names and the types
// of its values, never the values themselves: {id:string,method:{type:string}}.
func jsonShape(raw json.RawMessage) string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return "not json"
	}
	var b strings.Builder
	writeShape(&b, v, shapeDepth)
	return b.String()
}

func writeShape(b *strings.Builder, v any, depth int) {
	switch v := v.(type) {
	case map[string]any:
		if depth == 0 {
			b.WriteString("object")
			return
		}
		b.WriteByte('{')
		for i, k := range slices.Sorted(maps.Keys(v)) {
			if i > 0 {
				b.WriteByte(',')
			}
			if i == shapeKeys {
				b.WriteString("...")
				break
			}
			name := k
			if !fieldNames[k] {
				name = "?"
			}
			b.WriteString(name + ":")
			writeShape(b, v[k], depth-1)
		}
		b.WriteByte('}')
	case []any:
		if depth == 0 || len(v) == 0 {
			b.WriteString("array")
			return
		}
		b.WriteByte('[')
		writeShape(b, v[0], depth-1)
		b.WriteByte(']')
	case string:
		b.WriteString("string")
	case float64:
		b.WriteString("number")
	case bool:
		b.WriteString("bool")
	default:
		b.WriteString("null")
	}
}
