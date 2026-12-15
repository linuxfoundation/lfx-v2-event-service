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
// redacted. Codes and targets may hold values too. So the log gets only words
// from fixed lists: the codes and targets below, any other as "other", and
// which of the field names below the messages mention.
type rejection struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Target  string `json:"target"`
	Details []struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Target  string `json:"target"`
	} `json:"details"`
	// Data holds the rejection when it is wrapped as a multi-status item is.
	Data json.RawMessage `json:"data"`
}

// rejectionFields are the fields the service writes, under the names it sends
// and the names Cvent uses in its messages ("field 'emailAddress'").
var rejectionFields = []string{
	"email", "emailAddress", "firstName", "lastName", "sourceId", "company", "title",
	"workAddress", "address1", "address2", "city", "regionCode", "postalCode", "countryCode",
	"event", "contact", "admissionItem", "registrationType", "registrationPath",
	"answers", "question", "sendEmail", "referenceId", "status", "contactType",
}

// rejectionCodes and rejectionTargets are the codes and targets logged as they
// are. A code of three digits is logged too: Cvent gives HTTP statuses there.
var (
	rejectionCodes = []string{
		"Bad Argument", "Bad Request", "Validation Failure", "Invalid Argument",
		"Not Found", "Conflict", "Duplicate", "Forbidden", "Unauthorized", "ServerError",
	}
	rejectionTargets = []string{
		"Contact", "Attendee", "Event", "Answer", "Question",
		"AdmissionItem", "RegistrationType", "RegistrationPath",
	}
	rejectionStatus = regexp.MustCompile(`^[0-9]{3}$`)
	// rejectionWord splits a message into words: a field name counts only as
	// a whole word, so "email" is not found inside "emailAddress".
	rejectionWord = regexp.MustCompile(`[A-Za-z0-9_]+`)
)

// rejectionAttrs reads a rejection and returns the log attributes it allows.
// cvent_rejection_shape tells how the body was read, so a body not understood
// ("unparsed") is told apart from a rejection naming nothing.
func rejectionAttrs(raw []byte) []any {
	rejections, shape := parseRejection(raw)
	var codes, targets, fields []string
	add := func(list *[]string, s string, known func(string) bool) {
		if s == "" {
			return
		}
		if !known(s) {
			s = "other"
		}
		if !slices.Contains(*list, s) {
			*list = append(*list, s)
		}
	}
	knownCode := func(s string) bool { return slices.Contains(rejectionCodes, s) || rejectionStatus.MatchString(s) }
	knownTarget := func(s string) bool {
		return slices.Contains(rejectionTargets, s) || slices.Contains(rejectionFields, s)
	}
	mentioned := func(message string) {
		for _, w := range rejectionWord.FindAllString(message, -1) {
			if slices.Contains(rejectionFields, w) && !slices.Contains(fields, w) {
				fields = append(fields, w)
			}
		}
	}
	for _, r := range rejections {
		add(&codes, r.Code, knownCode)
		add(&targets, r.Target, knownTarget)
		mentioned(r.Message)
		for _, d := range r.Details {
			add(&codes, d.Code, knownCode)
			add(&targets, d.Target, knownTarget)
			mentioned(d.Message)
		}
	}
	attrs := []any{slog.String("cvent_rejection_shape", shape)}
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

// parseRejection reads a rejection as an object, as an object wrapping it in
// data (a multi-status item), or as an array of such items, of which the
// first is read. It returns the levels read, outermost first, and the shape.
func parseRejection(raw []byte) ([]rejection, string) {
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) == nil {
		if len(items) == 0 {
			return nil, "unparsed"
		}
		rejections, shape := parseRejection(items[0])
		if shape == "unparsed" {
			return nil, shape
		}
		return rejections, "array"
	}
	var r rejection
	if json.Unmarshal(raw, &r) != nil {
		return nil, "unparsed"
	}
	var inner rejection
	if len(r.Data) > 0 && string(r.Data) != "null" && json.Unmarshal(r.Data, &inner) == nil {
		return []rejection{r, inner}, "wrapped"
	}
	return []rejection{r}, "object"
}
