// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/project"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/service"
)

type publicEvents struct {
	event registration.PublicEvent
	err   error
}

func (p publicEvents) Public(string) (registration.PublicEvent, error) { return p.event, p.err }

func getPublic(t *testing.T, events publicEvents) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	s := service.NewService(nil, nil, nil).WithPublicEvents(events)
	h := newHandler(&config.Config{}, svc.NewEndpoints(s))
	rec := httptest.NewRecorder()
	// No Authorization header: the caller is anonymous.
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/events/test-one-page-form-2027/public", nil))
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	return rec, body
}

func keys(m map[string]any) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// The response holds the public fields and nothing else: nothing about a
// person, a registration or a code.
func TestPublicEventResponse(t *testing.T) {
	rec, body := getPublic(t, publicEvents{event: registration.PublicEvent{
		Name: "Event", Start: "s", End: "e", Timezone: "UTC", City: "Oslo", Country: "Norway", VenueName: "Hall",
		VenueAddress: "1 Main St", Description: "Hello", RegistrationCloses: "c", WebsiteURL: "https://example.com",
		LogoURL: "https://events.linuxfoundation.org/logo-white.svg", MenuColor: "#112d48",
		Price: &registration.Fee{AmountMinor: 1050, Currency: "USD"},
		Host:  &project.Host{Name: "P", LogoURL: "https://example.com/l.png", Parent: "F"},
	}})
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "public, max-age=60", rec.Header().Get("Cache-Control"))
	assert.Contains(t, rec.Header().Values("Vary"), "Accept")
	assert.Equal(t, []string{"city", "country", "currency", "description", "end", "host", "logo_url", "menu_color", "name",
		"price_from",
		"registration_closes", "slug", "start", "timezone", "venue_address", "venue_name", "website_url"}, keys(body))
	assert.Equal(t, []string{"logo_url", "name", "parent"}, keys(body["host"].(map[string]any)))
	assert.Equal(t, 10.5, body["price_from"])
}

func TestPublicEventResponseOmitsAbsentFields(t *testing.T) {
	_, body := getPublic(t, publicEvents{event: registration.PublicEvent{Name: "Event"}})
	assert.Equal(t, []string{"name", "slug"}, keys(body))

	_, body = getPublic(t, publicEvents{event: registration.PublicEvent{Name: "Event",
		Price: &registration.Fee{Currency: "USD"}}})
	assert.Equal(t, 0.0, body["price_from"], "free is a price")

	_, body = getPublic(t, publicEvents{event: registration.PublicEvent{Name: "Event",
		RegistrationURL: "https://register.linuxfoundation.org/d/abc"}})
	assert.Equal(t, "https://register.linuxfoundation.org/d/abc", body["registration_url"])
}

func TestPublicEventErrors(t *testing.T) {
	for err, status := range map[error]int{
		registration.ErrEventNotServed: http.StatusNotFound,
		registration.ErrPublicNotRead:  http.StatusServiceUnavailable,
	} {
		rec, _ := getPublic(t, publicEvents{err: err})
		assert.Equal(t, status, rec.Code)
		assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	}
}
