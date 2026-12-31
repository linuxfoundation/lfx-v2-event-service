// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package cvent

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListEventsKeepsWhatAPublicPageShows(t *testing.T) {
	c, fake, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{
			map[string]any{"id": eventID, "status": "Active", "title": "Open Summit", "start": "2027-03-01T09:00:00Z",
				"end": "2027-03-03T17:00:00Z", "timezone": "Europe/Oslo", "description": "<p>Hi</p>",
				"closeAfter": "2027-02-01T00:00:00Z", "eventStatus": "Upcoming", "registrationSecurityLevel": "Public",
				"testMode": true,
				"venues":   []any{map[string]any{"name": "Hall", "address": map[string]any{"city": "Oslo", "countryCode": "NO"}}},
				"_links":   map[string]any{"summary": map[string]any{"href": "https://web.cvent.com/event/x/summary"}}},
			// A page field that cannot be read costs the event its page, never the list.
			map[string]any{"id": contactID, "status": "Active", "title": "Broken", "venues": "none"},
		}})
	})

	events, err := c.ListEvents(context.Background())

	require.NoError(t, err)
	require.Len(t, events, 2)
	assert.Equal(t, &Event{ID: eventID, Name: "Open Summit", StartDate: "2027-03-01T09:00:00Z",
		EndDate: "2027-03-03T17:00:00Z", Status: "Active", Timezone: "Europe/Oslo", Description: "<p>Hi</p>",
		RegistrationCloses: "2027-02-01T00:00:00Z", SummaryURL: "https://web.cvent.com/event/x/summary",
		EventStatus: "Upcoming", SecurityLevel: "Public", TestMode: true,
		Venue: Venue{Name: "Hall", City: "Oslo", Country: "NO"}}, events[0].Page)
	assert.Nil(t, events[1].Page)
	assert.Len(t, fake.calls, 1)
}
