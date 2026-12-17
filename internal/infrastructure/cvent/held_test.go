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

func TestAttendeeAnsweredQuestions(t *testing.T) {
	const (
		q2 = "22222222-2222-2222-2222-222222222222"
		q3 = "33333333-3333-3333-3333-333333333333"
		q4 = "44444444-4444-4444-4444-444444444444"
	)
	attendee := func(extra map[string]any) map[string]any {
		a := map[string]any{"id": attendeeID, "status": "Cancelled",
			"event": map[string]any{"id": eventID}, "contact": map[string]any{"id": contactID}}
		for k, v := range extra {
			a[k] = v
		}
		return a
	}
	answer := func(id string, values ...any) map[string]any {
		return map[string]any{"question": map[string]any{"id": id}, "value": values}
	}
	responses := []map[string]any{
		attendee(map[string]any{"answers": []any{
			answer(questionID, "Vegan"), answer(q2), answer(q3, "", "  "), answer(q4, "", "Yes"),
		}}),
		attendee(nil),
		attendee(map[string]any{"answers": []any{}}),
		attendee(map[string]any{"answers": []any{answer(questionID, "Vegan"), map[string]any{"value": []any{"x"}}}}),
		attendee(map[string]any{"answers": []any{answer(questionID, 3)}}),
		attendee(map[string]any{"answers": "unexpected"}),
	}
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, n int) {
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{responses[n-1]}})
	})
	read := func() Attendee {
		t.Helper()
		attendees, err := c.ListAttendeesForContact(context.Background(), eventID, contactID)
		require.NoError(t, err, "the answers never fail the read")
		require.Len(t, attendees, 1)
		return attendees[0]
	}

	a := read()
	assert.True(t, a.AnswersRead)
	assert.Equal(t, []string{questionID, q4}, a.AnsweredQuestions, "a blank value holds no answer")

	a = read()
	assert.False(t, a.AnswersRead, "no answer list: the answers are unknown")
	assert.Empty(t, a.AnsweredQuestions)

	a = read()
	assert.True(t, a.AnswersRead, "an empty list is read as it is; the re-acceptance treats it as unknown")
	assert.Empty(t, a.AnsweredQuestions)

	for _, why := range []string{"an answer without a question id", "a value that is not text", "a list that is not one"} {
		a = read()
		assert.False(t, a.AnswersRead, why+": the answers are unknown")
		assert.Empty(t, a.AnsweredQuestions, why)
	}
}
