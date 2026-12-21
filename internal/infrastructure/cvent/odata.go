// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package cvent

import (
	"net/url"
	"regexp"
	"strings"
)

// Cvent ids are UUIDs. Anything else never reaches a URL or a filter.
var idPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// uuidSegment matches a Cvent id inside a path, for log templates.
var uuidSegment = regexp.MustCompile(`/[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}(/|$)`)

// IsID reports whether v is a Cvent id.
func IsID(v string) bool {
	return idPattern.MatchString(v)
}

// SameID compares two Cvent ids. Cvent returns ids in a different letter case
// than it was sent, so ids are always compared case-insensitively.
func SameID(a, b string) bool {
	return a != "" && strings.EqualFold(a, b)
}

// Quote makes a value safe as an OData string literal: single quotes are
// doubled, so an apostrophe in a value cannot end the literal.
func Quote(v string) string {
	return "'" + strings.ReplaceAll(v, "'", "''") + "'"
}

// hasControlCharacter reports whether v contains characters that never belong
// in a filter value, an email or a referenceId.
func hasControlCharacter(v string) bool {
	for _, r := range v {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// encodeQuery encodes query values with %20 for spaces, the encoding the live
// runs against Cvent used.
func encodeQuery(params [][2]string) string {
	parts := make([]string, 0, len(params))
	for _, p := range params {
		parts = append(parts, escape(p[0])+"="+escape(p[1]))
	}
	return strings.Join(parts, "&")
}

func escape(v string) string {
	return strings.ReplaceAll(url.QueryEscape(v), "+", "%20")
}

// pathTemplate is the path without its query and with ids replaced by {id},
// so it can be logged.
func pathTemplate(path string) string {
	if i := strings.IndexByte(path, '?'); i >= 0 {
		path = path[:i]
	}
	// Run twice: adjacent ids share the separating slash, so one pass misses
	// every second id.
	for range 2 {
		path = uuidSegment.ReplaceAllString(path, "/{id}$1")
	}
	// A discount code is a secret of sorts: never in a log or a metric label.
	return discountSegment.ReplaceAllString(path, "/discounts/{code}")
}

// discountSegment matches the code in an order item's discount path.
var discountSegment = regexp.MustCompile(`/discounts/[^/]+$`)
