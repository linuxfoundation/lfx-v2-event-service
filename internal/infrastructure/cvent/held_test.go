// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package cvent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestContactWithoutAWorkAddressHoldsNone(t *testing.T) {
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{
			map[string]any{"id": contactID, "email": "jane@example.com", "firstName": "Jane", "lastName": "Doe"},
		}})
	})

	contacts, err := c.ListContactsByEmail(context.Background(), "jane@example.com")

	require.NoError(t, err)
	require.Len(t, contacts, 1)
	assert.Equal(t, Details{FirstName: "Jane", LastName: "Doe"}, contacts[0].Details,
		"a listed contact carries its details; no address is a blank one")
}

func TestContactDetailsRedacted(t *testing.T) {
	contact := Contact{ID: contactID, Details: Details{FirstName: "Jane", Company: "Acme",
		WorkAddress: Address{City: "Springfield"}}}
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	logger.Info("contact", "contact", contact, "pointer", &contact, "details", contact.Details)
	text := slog.New(slog.NewTextHandler(&buf, nil))
	text.Info("contact", "contact", contact, "details", contact.Details)
	raw, err := json.Marshal(contact)
	require.NoError(t, err)

	for _, out := range []string{buf.String(), string(raw), fmt.Sprintf("%v %+v %#v", contact, contact, contact)} {
		assert.Contains(t, out, contactID)
		assert.Contains(t, out, "[redacted]")
		for _, v := range []string{"Jane", "Acme", "Springfield"} {
			assert.NotContains(t, out, v, "a contact's details are never logged, printed or marshalled")
		}
	}
}
