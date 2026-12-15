// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package cvent

import (
	"context"
	"log/slog"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The rejections below are Cvent's own answers, from the sandbox, with the
// submitted values swapped for the ones each test checks are not logged.
const (
	rejectedEmail = `{"code":"Bad Argument","message":"Validation Failure","target":"Contact",` +
		`"details":[{"code":"422","message":"The email 'o.brien@example.org' supplied for field 'emailAddress' was invalid.","target":"Contact"}]}`
	rejectedCountry = `{"code":"Bad Argument","message":"The value Obrienland is not a known countryCode","target":"Contact"}`
)

func TestRejectionAttrs(t *testing.T) {
	shape := func(s string) any { return slog.String("cvent_rejection_shape", s) }
	cases := map[string]struct {
		raw  string
		want []any
	}{
		"details name the field": {
			raw: rejectedEmail,
			want: []any{
				shape("object"),
				slog.Any("cvent_codes", []string{"Bad Argument", "422"}),
				slog.Any("cvent_targets", []string{"Contact"}),
				// "The email '…' supplied for field 'emailAddress'": a listed
				// word in the prose counts too.
				slog.Any("cvent_fields", []string{"email", "emailAddress"}),
			},
		},
		"an unquoted value next to the field": {
			raw: rejectedCountry,
			want: []any{
				shape("object"),
				slog.Any("cvent_codes", []string{"Bad Argument"}),
				slog.Any("cvent_targets", []string{"Contact"}),
				slog.Any("cvent_fields", []string{"countryCode"}),
			},
		},
		"wrapped as a multi-status item": {
			raw: `{"status":400,"message":"Something went wrong while processing the entity.","data":` + rejectedCountry + `}`,
			want: []any{
				shape("wrapped"),
				slog.Any("cvent_codes", []string{"Bad Argument"}),
				slog.Any("cvent_targets", []string{"Contact"}),
				slog.Any("cvent_fields", []string{"countryCode"}),
			},
		},
		"LF's refusal of an answer: a sentence as the target is other": {
			raw: `{"status":422,"message":"Something went wrong while associating attendee to an event.","data":` +
				`{"code":"ServerError","message":"An error has occurred.","target":"Invalid answer provided for the registration question."}}`,
			want: []any{
				shape("wrapped"),
				slog.Any("cvent_codes", []string{"ServerError"}),
				slog.Any("cvent_targets", []string{"other"}),
				slog.Any("cvent_fields", []string{"event"}),
			},
		},
		"wrapped: both levels are read": {
			raw:  `{"code":"Conflict","data":{"code":"Bad Argument"}}`,
			want: []any{shape("wrapped"), slog.Any("cvent_codes", []string{"Conflict", "Bad Argument"})},
		},
		"null data is not a wrapper": {
			raw:  `{"code":"Conflict","data":null}`,
			want: []any{shape("object"), slog.Any("cvent_codes", []string{"Conflict"})},
		},
		"an array of items: the first is read": {
			raw: `[{"status":400,"data":` + rejectedCountry + `},{"status":400,"data":{"code":"Conflict"}}]`,
			want: []any{
				shape("array"),
				slog.Any("cvent_codes", []string{"Bad Argument"}),
				slog.Any("cvent_targets", []string{"Contact"}),
				slog.Any("cvent_fields", []string{"countryCode"}),
			},
		},
		"several fields in one message, each once": {
			raw:  `{"message":"firstName lastName and firstName are required"}`,
			want: []any{shape("object"), slog.Any("cvent_fields", []string{"firstName", "lastName"})},
		},
		"a field name with a digit": {
			raw:  `{"message":"address1 is too long"}`,
			want: []any{shape("object"), slog.Any("cvent_fields", []string{"address1"})},
		},
		"a field name inside a longer word is not a mention": {
			raw:  `{"message":"emails and sourceIds"}`,
			want: []any{shape("object")},
		},
		"a code or target not listed is other, even shaped like a name or an id": {
			raw: `{"code":"Jane Doe","target":"3f2c1e9a-8b7d-4c6e-9f10-2a3b4c5d6e7f",` +
				`"details":[{"code":"4220","target":"Jane"},{"code":"Conflict","target":"sourceId"}]}`,
			want: []any{
				shape("object"),
				slog.Any("cvent_codes", []string{"other", "Conflict"}),
				slog.Any("cvent_targets", []string{"other", "sourceId"}),
			},
		},
		"not a rejection":            {raw: `["not", "an", "object"]`, want: []any{shape("unparsed")}},
		"an empty array":             {raw: `[]`, want: []any{shape("unparsed")}},
		"a string":                   {raw: `"o.brien@example.org"`, want: []any{shape("unparsed")}},
		"empty":                      {raw: ``, want: []any{shape("unparsed")}},
		"data that is not an object": {raw: `{"status":400,"data":"Jane"}`, want: []any{shape("object")}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, rejectionAttrs([]byte(tc.raw)))
		})
	}
}

func TestRejectedItemLogsTheFieldNotTheValue(t *testing.T) {
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, http.StatusMultiStatus, []any{map[string]any{
			"status": 400, "message": "Something went wrong while processing the entity.",
			"data": rawJSON(rejectedEmail),
		}})
	})
	logs := captureLogs(t)

	_, err := c.CreateContact(context.Background(), NewContact{Email: "o.brien@example.org", FirstName: "Obrien"})

	assert.Equal(t, ReasonItemRejected, reason(t, err))
	assert.Contains(t, logs.String(), "cvent_rejection_shape=wrapped")
	assert.Contains(t, logs.String(), `cvent_codes="[Bad Argument 422]"`)
	assert.Contains(t, logs.String(), "cvent_targets=[Contact]")
	assert.Contains(t, logs.String(), `cvent_fields="[email emailAddress]"`)
	assert.NotContains(t, logs.String(), "brien", "submitted values are not logged")
	assert.NotContains(t, logs.String(), "Validation Failure", "messages are not logged")
}

func TestRejectedItemWithOnlyAMessageLogsTheField(t *testing.T) {
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, http.StatusMultiStatus, []any{map[string]any{"status": 400, "message": "firstName is required for Obrien"}})
	})
	logs := captureLogs(t)

	_, err := c.CreateContact(context.Background(), NewContact{Email: "a@example.org", FirstName: "Obrien"})

	assert.Equal(t, ReasonItemRejected, reason(t, err))
	assert.Contains(t, logs.String(), "cvent_rejection_shape=object")
	assert.Contains(t, logs.String(), "cvent_fields=[firstName]")
	assert.NotContains(t, logs.String(), "Obrien", "submitted values are not logged")
}

func TestRefusedWriteLogsTheFieldNotTheValue(t *testing.T) {
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, http.StatusBadRequest, rawJSON(rejectedCountry))
	})
	logs := captureLogs(t)

	err := c.UpdateContact(context.Background(), contactID, ContactUpdate{WorkAddress: Address{CountryCode: "OB"}})

	assert.Equal(t, ReasonRejected, reason(t, err))
	assert.Contains(t, logs.String(), "cvent refused a write")
	assert.Contains(t, logs.String(), "cvent_rejection_shape=object")
	assert.Contains(t, logs.String(), `cvent_codes="[Bad Argument]"`)
	assert.Contains(t, logs.String(), "cvent_fields=[countryCode]")
	assert.NotContains(t, logs.String(), "Obrienland", "submitted values are not logged")
}

func TestCreatedItemStillReturnsItsID(t *testing.T) {
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, http.StatusMultiStatus, []any{map[string]any{"status": 201, "data": map[string]any{"id": contactID}}})
	})

	id, err := c.CreateContact(context.Background(), NewContact{Email: "a@example.org"})

	require.NoError(t, err)
	assert.Equal(t, contactID, id)
}

// rawJSON embeds a JSON document as is in a writeJSON value.
type rawJSON string

func (r rawJSON) MarshalJSON() ([]byte, error) { return []byte(r), nil }

func TestUnreadableItemIsLoggedAsSuch(t *testing.T) {
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, http.StatusMultiStatus, []any{"created"})
	})
	logs := captureLogs(t)

	_, err := c.CreateContact(context.Background(), NewContact{Email: "a@example.org"})

	assert.Equal(t, ReasonOutcomeUnknown, reason(t, err))
	assert.Contains(t, logs.String(), "cvent write outcome unknown: item not readable")
}
