// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	goahttp "goa.design/goa/v3/http"

	svcsvr "github.com/linuxfoundation/lfx-v2-event-service/gen/http/lfx_v2_event_service/server"
	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
)

type fakeRegistrations struct {
	accepted *registration.Accepted
	err      error
	who      registration.Registrant
	calls    int
}

func (f *fakeRegistrations) Accepted(_ context.Context, who registration.Registrant, _ string) (*registration.Accepted, error) {
	f.calls++
	f.who = who
	return f.accepted, f.err
}

func readHandler(r Registrations) http.Handler {
	mux := goahttp.NewMuxer()
	s := NewService(fakeAuth{}, nil, nil)
	if r != nil {
		s.WithRegistrations(r)
	}
	server := svcsvr.New(svc.NewEndpoints(s), mux, goahttp.RequestDecoder, ResponseEncoder, nil, ErrorFormatter)
	svcsvr.Mount(mux, server)
	return mux
}

func getRegistration(t *testing.T, h http.Handler, token string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/events/lfx-event/registration", nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())
	return rec, out
}

func TestAcceptedRegistrationIsReturned(t *testing.T) {
	r := &fakeRegistrations{accepted: &registration.Accepted{AttendeeID: "a7d3e0c2-1f4b-4c8e-9a6d-2b5f8e1c3d90",
		ConfirmationNumber: "CONF-1", AttendeeName: "Jane Doe", TicketName: "General Admission", Event: cvent.Event{Name: "Test Summit", StartDate: "2027-02-02T23:00:00.000Z",
			EndDate: "2027-02-03T03:00:00.000Z", Timezone: "America/New_York"}}}

	rec, body := getRegistration(t, readHandler(r), "good")

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, map[string]any{"status": "Accepted", "confirmation_number": "CONF-1",
		"attendee_id": "a7d3e0c2-1f4b-4c8e-9a6d-2b5f8e1c3d90", "attendee_name": "Jane Doe",
		"ticket_name": "General Admission", "event_name": "Test Summit", "start_date": "2027-02-02T23:00:00.000Z",
		"end_date": "2027-02-03T03:00:00.000Z", "timezone": "America/New_York"}, body,
		"absent venue details are left out")
	assert.Equal(t, "jdoe", r.who.Principal, "the person comes from the token")
}

func TestRegistrationReadPassesOnWhetherTheEmailIsVerified(t *testing.T) {
	for token, want := range map[string]registration.Registrant{
		"verified": {Principal: "jdoe", Email: "jdoe@example.com", EmailVerified: true},
		"good":     {Principal: "jdoe"},
	} {
		r := &fakeRegistrations{err: registration.ErrNoAcceptedRegistration}
		getRegistration(t, readHandler(r), token)
		assert.Equal(t, want, r.who, token)
	}
}

func TestRegistrationReadErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		status int
		code   string
	}{
		"no accepted registration": {registration.ErrNoAcceptedRegistration, http.StatusNotFound, "not_found"},
		"event not configured":     {config.ErrEventNotConfigured, http.StatusNotFound, "not_found"},
		"cvent down":               {&registration.UpstreamError{Err: errors.New("down")}, http.StatusServiceUnavailable, "upstream_unavailable"},
		"unexpected":               {errors.New("boom"), http.StatusInternalServerError, "internal_error"},
	} {
		t.Run(name, func(t *testing.T) {
			rec, body := getRegistration(t, readHandler(&fakeRegistrations{err: tc.err}), "good")

			assert.Equal(t, tc.status, rec.Code)
			assert.Equal(t, tc.code, body["code"])
		})
	}
}

func TestRegistrationReadNeedsASignedInPersonAndALookup(t *testing.T) {
	r := &fakeRegistrations{}
	rec, _ := getRegistration(t, readHandler(r), "")
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Zero(t, r.calls)

	rec, body := getRegistration(t, readHandler(nil), "good")
	assert.Equal(t, http.StatusNotFound, rec.Code, "Cvent is not configured")
	assert.Equal(t, "not_found", body["code"])
}

func TestRegistrationReadsAreRateLimitedPerPrincipal(t *testing.T) {
	r := &fakeRegistrations{err: registration.ErrNoAcceptedRegistration}
	h := readHandler(r)
	for range formReadBurst {
		rec, _ := getRegistration(t, h, "good")
		require.Equal(t, http.StatusNotFound, rec.Code)
	}

	rec, body := getRegistration(t, h, "good")

	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Equal(t, "rate_limited", body["code"])
	assert.NotEmpty(t, rec.Header().Get("Retry-After"))
	assert.Equal(t, formReadBurst, r.calls, "a limited read does not reach Cvent")
}
