// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	goahttp "goa.design/goa/v3/http"

	svcsvr "github.com/linuxfoundation/lfx-v2-event-service/gen/http/lfx_v2_event_service/server"
	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
)

// settingsEvents configures one event of each kind: enabled, switched off
// with its Cvent event kept for the lookup, and switched off without one.
const settingsEvents = `{
	"enabled-event": {"enabled": true, "cvent_event_id": "e1e1e1e1-0000-4000-8000-000000000001", "tickets": [
		{"registration_type_id": "t1", "admission_item_id": "a1", "eligibility": "public"}], "questions": {}},
	"lookup-only": {"enabled": false, "cvent_event_id": "e2e2e2e2-0000-4000-8000-000000000002"},
	"bare": {"enabled": false}
}`

type settingsSetup struct {
	native        bool // the global switch
	forms         bool // the service started with native registration
	registrations bool // the service started with the lookup
	noConfig      bool
}

func settingsHandler(t *testing.T, c settingsSetup) (http.Handler, *fakeForms, *fakeRegistrations) {
	t.Helper()
	regs, err := config.ParseRegistrations(c.native, settingsEvents)
	require.NoError(t, err)
	forms := &fakeForms{}
	lookup := &fakeRegistrations{}
	var f Forms
	if c.forms {
		f = forms
	}
	s := NewService(fakeAuth{}, f, nil)
	if c.registrations {
		s.WithRegistrations(lookup)
	}
	if !c.noConfig {
		s.WithEventConfig(regs)
	}
	mux := goahttp.NewMuxer()
	server := svcsvr.New(svc.NewEndpoints(s), mux, goahttp.RequestDecoder, ResponseEncoder, nil, ErrorFormatter)
	svcsvr.Mount(mux, server)
	return mux, forms, lookup
}

func getSettings(t *testing.T, h http.Handler, event, token string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/events/"+event+"/settings", nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())
	return rec.Code, out
}

func TestEventSettingsFollowTheConfigurationAndWhatTheServiceStartedWith(t *testing.T) {
	all := settingsSetup{native: true, forms: true, registrations: true}
	cases := []struct {
		name           string
		setup          settingsSetup
		event          string
		native, lookup bool
	}{
		{"enabled event, everything on", all, "enabled-event", true, true},
		{"switched-off event keeps its lookup", all, "lookup-only", false, true},
		{"event without a Cvent event has neither", all, "bare", false, false},
		{"global switch off", settingsSetup{forms: true, registrations: true}, "enabled-event", false, true},
		{"started without the form", settingsSetup{native: true, registrations: true}, "enabled-event", false, true},
		{"started without the lookup", settingsSetup{native: true, forms: true}, "enabled-event", true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, forms, lookup := settingsHandler(t, tc.setup)
			code, out := getSettings(t, h, tc.event, "good")
			require.Equal(t, http.StatusOK, code, out)
			assert.Equal(t, map[string]any{"native_registration": tc.native, "registration_lookup": tc.lookup}, out)
			assert.Zero(t, forms.calls, "the settings never read the form")
			assert.Zero(t, lookup.calls, "the settings never read Cvent")
		})
	}
}

func TestEventSettingsOfAnUnconfiguredEventAreNotFound(t *testing.T) {
	h, _, _ := settingsHandler(t, settingsSetup{native: true, forms: true, registrations: true})
	code, out := getSettings(t, h, "unknown", "good")
	assert.Equal(t, http.StatusNotFound, code)
	assert.Equal(t, "not_found", out["code"])

	h, _, _ = settingsHandler(t, settingsSetup{native: true, forms: true, registrations: true, noConfig: true})
	code, _ = getSettings(t, h, "enabled-event", "good")
	assert.Equal(t, http.StatusNotFound, code)
}

func TestEventSettingsNeedASignedInCaller(t *testing.T) {
	h, _, _ := settingsHandler(t, settingsSetup{native: true, forms: true, registrations: true})
	for _, token := range []string{"", "bad"} {
		code, out := getSettings(t, h, "enabled-event", token)
		assert.Equal(t, http.StatusUnauthorized, code, token)
		assert.Equal(t, "unauthorized", out["code"])
	}
}

func TestEventSettingsRefuseACallWithoutAPrincipal(t *testing.T) {
	regs, err := config.ParseRegistrations(true, settingsEvents)
	require.NoError(t, err)
	s := NewService(fakeAuth{}, &fakeForms{}, nil).WithEventConfig(regs)
	_, err = s.GetEventSettings(context.Background(), &svc.GetEventSettingsPayload{EventUID: "enabled-event"})
	var unauthorized *svc.UnauthorizedError
	assert.ErrorAs(t, err, &unauthorized)
}

func TestEventSettingsAreReadableByAnImpersonatedSession(t *testing.T) {
	h, _, _ := settingsHandler(t, settingsSetup{native: true, forms: true, registrations: true})
	code, out := getSettings(t, h, "enabled-event", "impersonated")
	require.Equal(t, http.StatusOK, code, out)
	assert.Equal(t, true, out["native_registration"])
}

func TestEventSettingsAreNotRateLimited(t *testing.T) {
	h, _, _ := settingsHandler(t, settingsSetup{native: true, forms: true, registrations: true})
	for range formReadBurst + 5 {
		code, out := getSettings(t, h, "enabled-event", "good")
		require.Equal(t, http.StatusOK, code, out)
	}
}
