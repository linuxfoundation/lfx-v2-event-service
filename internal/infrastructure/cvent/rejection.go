// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package cvent

import (
	"encoding/json"
	"log/slog"
	"regexp"
	"slices"
)

// rejection is the error Cvent gives for a refused write: the data of a
// rejected multi-status item, or the body of a 4xx answer to a write.
//
// The messages repeat the submitted values, sometimes unquoted ("The value
// ZZZ is not a known countryCode"), so no message is ever logged, even
// redacted. What is logged is Cvent's codes and targets, when they are short
// identifiers, and which of the field names below the messages mention: the
// log can only ever hold words from that fixed list.
type rejection struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Target  string `json:"target"`
	Details []struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Target  string `json:"target"`
	} `json:"details"`
}

// rejectionFields are the fields the service writes, under the names it sends
// and the names Cvent uses in its messages ("field 'emailAddress'").
var rejectionFields = []string{
	"email", "emailAddress", "firstName", "lastName", "sourceId", "company", "title",
	"workAddress", "address1", "address2", "city", "regionCode", "postalCode", "countryCode",
	"event", "contact", "admissionItem", "registrationType", "registrationPath",
	"answers", "question", "sendEmail", "referenceId", "status", "contactType",
}

var (
	// rejectionWord splits a message into words: a field name counts only as
	// a whole word, so "email" is not found inside "emailAddress".
	rejectionWord = regexp.MustCompile(`[A-Za-z0-9_]+`)
	// rejectionIdentifier is what a code or target must look like to be logged.
	rejectionIdentifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 _.-]{0,39}$`)
)

// rejectionAttrs reads a rejection and returns the log attributes it allows.
// It returns none when raw is not a rejection.
func rejectionAttrs(raw []byte) []any {
	var r rejection
	if len(raw) == 0 || json.Unmarshal(raw, &r) != nil {
		return nil
	}
	var codes, targets, fields []string
	add := func(list *[]string, s string) {
		if rejectionIdentifier.MatchString(s) && !slices.Contains(*list, s) {
			*list = append(*list, s)
		}
	}
	mentioned := func(message string) {
		for _, w := range rejectionWord.FindAllString(message, -1) {
			if slices.Contains(rejectionFields, w) && !slices.Contains(fields, w) {
				fields = append(fields, w)
			}
		}
	}
	add(&codes, r.Code)
	add(&targets, r.Target)
	mentioned(r.Message)
	for _, d := range r.Details {
		add(&codes, d.Code)
		add(&targets, d.Target)
		mentioned(d.Message)
	}
	var attrs []any
	if len(codes) > 0 {
		attrs = append(attrs, slog.Any("cvent_codes", codes))
	}
	if len(targets) > 0 {
		attrs = append(attrs, slog.Any("cvent_targets", targets))
	}
	if len(fields) > 0 {
		attrs = append(attrs, slog.Any("cvent_fields", fields))
	}
	return attrs
}
