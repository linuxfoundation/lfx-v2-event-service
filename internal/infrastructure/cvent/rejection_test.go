// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package cvent

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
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
	cases := map[string]struct {
		raw  string
		want []any
	}{
		"details name the field": {
			raw: rejectedEmail,
			want: []any{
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
				slog.Any("cvent_codes", []string{"Bad Argument"}),
				slog.Any("cvent_targets", []string{"Contact"}),
				slog.Any("cvent_fields", []string{"countryCode"}),
			},
		},
		"several fields in one message, each once": {
			raw: `{"message":"firstName lastName and firstName are required"}`,
			want: []any{
				slog.Any("cvent_fields", []string{"firstName", "lastName"}),
			},
		},
		"a field name with a digit": {
			raw:  `{"message":"address1 is too long"}`,
			want: []any{slog.Any("cvent_fields", []string{"address1"})},
		},
		"a field name inside a longer word is not a mention": {
			raw:  `{"message":"emails and sourceIds"}`,
			want: nil,
		},
		"a code or target that is not a short identifier is left out": {
			raw: `{"code":"o.brien@example.org","target":"` + strings.Repeat("a", 41) + `"}`,
		},
		"not a rejection": {raw: `["not", "an", "object"]`},
		"empty":           {raw: ``},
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
	assert.Contains(t, logs.String(), `cvent_codes="[Bad Argument 422]"`)
	assert.Contains(t, logs.String(), "cvent_targets=[Contact]")
	assert.Contains(t, logs.String(), `cvent_fields="[email emailAddress]"`)
	assert.NotContains(t, logs.String(), "brien", "submitted values are not logged")
	assert.NotContains(t, logs.String(), "Validation Failure", "messages are not logged")
}

func TestRefusedWriteLogsTheFieldNotTheValue(t *testing.T) {
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, http.StatusBadRequest, rawJSON(rejectedCountry))
	})
	logs := captureLogs(t)

	err := c.UpdateContact(context.Background(), contactID, ContactUpdate{WorkAddress: Address{CountryCode: "OB"}})

	assert.Equal(t, ReasonRejected, reason(t, err))
	assert.Contains(t, logs.String(), "cvent refused a write")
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
