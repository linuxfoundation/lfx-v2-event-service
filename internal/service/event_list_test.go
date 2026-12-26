// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	goahttp "goa.design/goa/v3/http"

	svcsvr "github.com/linuxfoundation/lfx-v2-event-service/gen/http/lfx_v2_event_service/server"
	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
)

const listEvents = `{
	"lfmZSsBde09Nb7LMue": {"enabled": true, "project_uid": "p1", "cvent_event_id": "` + testCventEvent + `", "tickets": [
		{"registration_type_id": "t1", "admission_item_id": "a1", "eligibility": "public"}], "questions": {}},
	"test-one-page-form-2027": {"enabled": false, "cvent_event_id": "` + testCventEvent + `",
		"alias_of": "lfmZSsBde09Nb7LMue"},
	"off": {"enabled": false, "project_uid": "p1"}
}`

// listSetup is a service over listEvents whose Cvent client counts its
// calls.
func listSetup(t *testing.T) (http.Handler, *registration.Resolver, *linkCodes) {
	t.Helper()
	regs, err := config.ParseRegistrations(true, listEvents)
	require.NoError(t, err)
	reader := &linkCodes{}
	resolver := registration.NewResolver(regs, reader)
	s := NewService(fakeAuth{}, &fakeForms{}, nil)
	s.WithEventConfig(regs)
	s.WithEventResolver(resolver)
	s.WithEventDetails(resolver)
	mux := goahttp.NewMuxer()
	server := svcsvr.New(svc.NewEndpoints(s), mux, goahttp.RequestDecoder, ResponseEncoder, nil, ErrorFormatter)
	server.ResolveEvent = StrictResolveQuery(server.ResolveEvent)
	svcsvr.Mount(mux, server)
	return mux, resolver, reader
}

func getEvents(t *testing.T, h http.Handler, target, token string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())
	return rec.Code, out
}

// refresh runs the details refresher until the test event is cached.
func refresh(t *testing.T, r *registration.Resolver) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.RunDetails(ctx) }()
	require.Eventually(t, func() bool { _, ok := r.Details(testCventEvent); return ok }, time.Second, time.Millisecond)
	cancel()
	<-done
}

// reads are the paths that answer with an event's details from the
// configuration alone.
var reads = []string{
	"/events/lfmZSsBde09Nb7LMue/settings",
	"/events/test-one-page-form-2027/settings",
	"/events/resolve?slug=test-one-page-form-2027",
	"/events/resolve?cvent_event_id=" + testCventEvent,
}

func TestEventDetailsAreGivenOnlyFromTheCacheWithoutCventCalls(t *testing.T) {
	h, resolver, reader := listSetup(t)
	details := map[string]any{"name": "TEST ONE PAGE FORM 2027"}
	for _, cached := range []bool{false, true} {
		if cached {
			refresh(t, resolver)
		}
		before := reader.calls.Load()
		for _, target := range reads {
			code, out := getEvents(t, h, target, "good")
			require.Equal(t, http.StatusOK, code, target)
			if cached {
				assert.Equal(t, details, out["details"], target)
			} else {
				assert.NotContains(t, out, "details", target)
			}
		}
		code, out := getEvents(t, h, "/events?project_uid=p1", "good")
		require.Equal(t, http.StatusOK, code)
		event := map[string]any{"event_uid": "lfmZSsBde09Nb7LMue", "keys": []any{"test-one-page-form-2027"},
			"cvent_event_id": testCventEvent, "native_registration": true, "company_codes": false}
		if cached {
			event["details"] = details
		}
		assert.Equal(t, map[string]any{"events": []any{event}}, out)
		assert.Equal(t, before, reader.calls.Load(), "no request calls Cvent")
	}

	// A link code still reads the account's event list, as before, but no
	// event: its code came with the details.
	events := reader.calls.Load() - reader.lists.Load()
	code, out := getEvents(t, h, "/events/resolve?link_code=5czt8h", "good")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, details, out["details"])
	assert.Equal(t, events, reader.calls.Load()-reader.lists.Load())
}

func TestTheEventListIsEmptyForAnotherProjectAndNeedsAToken(t *testing.T) {
	h, _, reader := listSetup(t)
	code, out := getEvents(t, h, "/events?project_uid=other", "good")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, map[string]any{"events": []any{}}, out)

	for _, token := range []string{"", "bad"} {
		code, _ = getEvents(t, h, "/events?project_uid=p1", token)
		assert.Equal(t, http.StatusUnauthorized, code, token)
	}
	assert.Zero(t, reader.calls.Load())
}

// A restricted event is listed only to a principal allowed to register for
// it; an unrestricted one to everyone.
func TestARestrictedEventIsListedOnlyToAnAllowedPrincipal(t *testing.T) {
	regs, err := config.ParseRegistrations(true, `{
		"open": {"enabled": true, "project_uid": "p1", "cvent_event_id": "`+testCventEvent+`", "tickets": [
			{"registration_type_id": "t1", "admission_item_id": "a1", "eligibility": "public"}], "questions": {}},
		"limited": {"enabled": true, "restricted": true, "project_uid": "p1", "cvent_event_id": "`+unservedCventEvent+`",
			"tickets": [{"registration_type_id": "t1", "admission_item_id": "a1", "eligibility": "public"}],
			"questions": {}}
	}`)
	require.NoError(t, err)
	regs.WithAllowedPrincipals([]string{"jdoe"}) // the principal of "good"
	reader := &linkCodes{}
	resolver := registration.NewResolver(regs, reader)
	s := NewService(fakeAuth{}, nil, nil)
	s.WithEventConfig(regs)
	s.WithAudience(regs)
	s.WithEventDetails(resolver)
	mux := goahttp.NewMuxer()
	svcsvr.Mount(mux, svcsvr.New(svc.NewEndpoints(s), mux, goahttp.RequestDecoder, ResponseEncoder, nil, ErrorFormatter))

	for token, want := range map[string][]string{"good": {"limited", "open"}, "other": {"open"}} {
		code, out := getEvents(t, mux, "/events?project_uid=p1", token)
		require.Equal(t, http.StatusOK, code, token)
		var got []string
		for _, e := range out["events"].([]any) {
			got = append(got, e.(map[string]any)["event_uid"].(string))
		}
		assert.Equal(t, want, got, token)
	}
	assert.Zero(t, reader.calls.Load(), "no request calls Cvent")
}
