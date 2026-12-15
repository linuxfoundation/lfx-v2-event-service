// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package cvent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func fullReacceptance() Reacceptance {
	return Reacceptance{AttendeeID: attendeeID, EventID: eventID, ContactID: contactID,
		AdmissionItemID: itemID, RegistrationTypeID: typeID}
}

func TestReacceptAttendeeSendsTheVerifiedShape(t *testing.T) {
	for name, tc := range map[string]struct {
		answers []Answer
		want    map[string]any
	}{
		"without answers, as checked on LF's account": {
			want: map[string]any{},
		},
		"with answers": {
			answers: []Answer{{QuestionID: questionID, Values: []string{"Vegetarian"}}},
			want: map[string]any{"answers": []any{map[string]any{
				"question": map[string]any{"id": questionID}, "value": []any{"Vegetarian"}}}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var got map[string]any
			c, fake, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request, _ int) {
				body, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(body, &got)
				writeJSON(w, http.StatusOK, map[string]any{"status": 200, "message": "Successful"})
			})
			x := fullReacceptance()
			x.Answers = tc.answers

			require.NoError(t, c.ReacceptAttendee(context.Background(), x))

			assert.Equal(t, []string{"PUT /ea/attendees/" + attendeeID}, fake.calls)
			want := map[string]any{
				"event":            map[string]any{"id": eventID},
				"contact":          map[string]any{"id": contactID},
				"status":           "Accepted",
				"admissionItem":    map[string]any{"id": itemID},
				"registrationType": map[string]any{"id": typeID},
			}
			for k, v := range tc.want {
				want[k] = v
			}
			assert.Equal(t, want, got, "no registration path: Cvent refuses it in a PUT")
		})
	}
}

func TestReacceptAttendeeRefusesAnIncompleteReacceptance(t *testing.T) {
	for name, change := range map[string]func(*Reacceptance){
		"attendee":          func(x *Reacceptance) { x.AttendeeID = "a/../b" },
		"event":             func(x *Reacceptance) { x.EventID = "" },
		"contact":           func(x *Reacceptance) { x.ContactID = "" },
		"admission item":    func(x *Reacceptance) { x.AdmissionItemID = "" },
		"registration type": func(x *Reacceptance) { x.RegistrationTypeID = "" },
		"question":          func(x *Reacceptance) { x.Answers = []Answer{{QuestionID: "q/../1"}} },
	} {
		t.Run(name, func(t *testing.T) {
			c, fake, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeJSON(w, http.StatusOK, map[string]any{})
			})
			x := fullReacceptance()
			change(&x)

			err := c.ReacceptAttendee(context.Background(), x)

			assert.Equal(t, ReasonInvalidInput, reason(t, err))
			assert.Empty(t, fake.calls, "nothing is sent")
		})
	}
}

func TestDeletedContactsAreLeftOutOfLookups(t *testing.T) {
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{
			map[string]any{"id": contactID, "email": "a@example.org", "sourceId": "jdoe", "deleted": true},
			map[string]any{"id": "other", "email": "a@example.org", "sourceId": "jdoe", "deleted": false},
		}})
	})

	byEmail, err := c.ListContactsByEmail(context.Background(), "a@example.org")
	require.NoError(t, err)
	bySourceID, err := c.ListContactsBySourceID(context.Background(), "jdoe")
	require.NoError(t, err)

	for _, contacts := range [][]Contact{byEmail, bySourceID} {
		require.Len(t, contacts, 1, "Cvent lists deleted contacts, flagged")
		assert.Equal(t, "other", contacts[0].ID)
	}
}
