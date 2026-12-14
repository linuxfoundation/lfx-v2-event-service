// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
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

const testCventEvent = "6b0e14bf-42c2-4621-a35c-9d0b3eeb8042"

// resolveEvents is the dev test event under its LFX event ID, with its slug
// kept as an alias, and an event without a Cvent event.
const resolveEvents = `{
	"lfmZSsBde09Nb7LMue": {"enabled": false, "cvent_event_id": "` + testCventEvent + `"},
	"test-one-page-form-2027": {"enabled": false, "cvent_event_id": "` + testCventEvent + `",
		"alias_of": "lfmZSsBde09Nb7LMue"},
	"bare": {"enabled": false}
}`

// linkCodes serves the test event's web link code.
type linkCodes struct {
	err   error
	calls int
}

func (f *linkCodes) GetEvent(_ context.Context, eventID string) (*cvent.Event, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return &cvent.Event{ID: eventID, Name: "TEST ONE PAGE FORM 2027", Code: "24N4XTGWC62", LinkCode: "5czt8h"}, nil
}

func resolveHandler(t *testing.T, r EventResolver) http.Handler {
	t.Helper()
	s := NewService(fakeAuth{}, nil, nil)
	if r != nil {
		s.WithEventResolver(r)
	}
	mux := goahttp.NewMuxer()
	server := svcsvr.New(svc.NewEndpoints(s), mux, goahttp.RequestDecoder, ResponseEncoder, nil, ErrorFormatter)
	server.ResolveEvent = StrictResolveQuery(server.ResolveEvent)
	svcsvr.Mount(mux, server)
	return mux
}

func realResolver(t *testing.T, reader registration.EventReader) *registration.Resolver {
	t.Helper()
	regs, err := config.ParseRegistrations(true, resolveEvents)
	require.NoError(t, err)
	return registration.NewResolver(regs, reader)
}

func resolve(t *testing.T, h http.Handler, query url.Values, token string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/events/resolve?"+query.Encode(), nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())
	return rec.Code, out
}

func TestAnEventIsResolvedByEachOfItsNames(t *testing.T) {
	want := map[string]any{"event_uid": "lfmZSsBde09Nb7LMue", "cvent_event_id": testCventEvent}
	for name, query := range map[string]url.Values{
		"Cvent event ID": {"cvent_event_id": {testCventEvent}},
		"link code":      {"link_code": {"5czt8h"}},
		"slug":           {"slug": {"test-one-page-form-2027"}},
		"LFX event ID":   {"slug": {"lfmZSsBde09Nb7LMue"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := resolveHandler(t, realResolver(t, &linkCodes{}))
			code, out := resolve(t, h, query, "good")
			require.Equal(t, http.StatusOK, code, out)
			assert.Equal(t, want, out)
		})
	}

	h := resolveHandler(t, realResolver(t, &linkCodes{}))
	code, out := resolve(t, h, url.Values{"slug": {"bare"}}, "good")
	require.Equal(t, http.StatusOK, code, out)
	assert.Equal(t, map[string]any{"event_uid": "bare"}, out, "no Cvent event to give")
}

func TestAnEventNotServedIsNotFound(t *testing.T) {
	for name, query := range map[string]url.Values{
		"Cvent event ID": {"cvent_event_id": {"dddddddd-0000-4000-8000-000000000004"}},
		"link code":      {"link_code": {"zzzzzz"}},
		"slug":           {"slug": {"kubecon-na-2027"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := resolveHandler(t, realResolver(t, &linkCodes{}))
			code, out := resolve(t, h, query, "good")
			assert.Equal(t, http.StatusNotFound, code)
			assert.Equal(t, "not_found", out["code"])
		})
	}

	code, out := resolve(t, resolveHandler(t, nil), url.Values{"slug": {"test-one-page-form-2027"}}, "good")
	assert.Equal(t, http.StatusNotFound, code, "without a resolver")
	assert.Equal(t, "not_found", out["code"])
}

func TestResolveNeedsExactlyOneWellFormedName(t *testing.T) {
	for name, query := range map[string]url.Values{
		"none":                        {},
		"two":                         {"cvent_event_id": {testCventEvent}, "slug": {"test-one-page-form-2027"}},
		"all three":                   {"cvent_event_id": {testCventEvent}, "link_code": {"5czt8h"}, "slug": {"s"}},
		"Cvent ID not a UUID":         {"cvent_event_id": {"not-a-uuid"}},
		"link code with path":         {"link_code": {"5czt8h/4W"}},
		"empty link code":             {"link_code": {""}},
		"empty slug":                  {"slug": {""}},
		"one name and an empty other": {"cvent_event_id": {testCventEvent}, "slug": {""}},
		"slug repeated":               {"slug": {"test-one-page-form-2027", "other"}},
		"link code repeated":          {"link_code": {"5czt8h", "5czt8h"}},
		"Cvent ID repeated":           {"cvent_event_id": {testCventEvent, testCventEvent}},
	} {
		t.Run(name, func(t *testing.T) {
			reader := &linkCodes{}
			h := resolveHandler(t, realResolver(t, reader))
			code, out := resolve(t, h, query, "good")
			assert.Equal(t, http.StatusBadRequest, code, out)
			assert.Zero(t, reader.calls, "Cvent is not read")
		})
	}
}

func TestALinkCodeCventCannotMatchIsUnavailable(t *testing.T) {
	reader := &linkCodes{err: &cvent.Error{Reason: cvent.ReasonServerError, Status: 503}}
	h := resolveHandler(t, realResolver(t, reader))

	code, out := resolve(t, h, url.Values{"link_code": {"5czt8h"}}, "good")
	assert.Equal(t, http.StatusServiceUnavailable, code)
	assert.Equal(t, "upstream_unavailable", out["code"])

	code, out = resolve(t, h, url.Values{"cvent_event_id": {testCventEvent}}, "good")
	assert.Equal(t, http.StatusOK, code, "a Cvent event ID needs no Cvent read")
	assert.Equal(t, "lfmZSsBde09Nb7LMue", out["event_uid"])
}

// failingResolver fails every lookup with err.
type failingResolver struct{ err error }

func (f failingResolver) ByCventEventID(string) (registration.Identity, error) {
	return registration.Identity{}, f.err
}

func (f failingResolver) ByLinkCode(context.Context, string) (registration.Identity, error) {
	return registration.Identity{}, f.err
}

func (f failingResolver) ByKey(string) (registration.Identity, error) {
	return registration.Identity{}, f.err
}

func TestAnUnexpectedResolveErrorIsInternal(t *testing.T) {
	h := resolveHandler(t, failingResolver{err: errors.New("boom")})
	code, out := resolve(t, h, url.Values{"slug": {"s"}}, "good")
	assert.Equal(t, http.StatusInternalServerError, code)
	assert.Equal(t, "internal_error", out["code"])
}

func TestResolveNeedsASignedInCallerButNotTheirOwnSession(t *testing.T) {
	h := resolveHandler(t, realResolver(t, &linkCodes{}))
	query := url.Values{"slug": {"test-one-page-form-2027"}}
	for _, token := range []string{"", "bad"} {
		code, out := resolve(t, h, query, token)
		assert.Equal(t, http.StatusUnauthorized, code, token)
		assert.Equal(t, "unauthorized", out["code"])
	}
	code, out := resolve(t, h, query, "impersonated")
	assert.Equal(t, http.StatusOK, code, "it says nothing about the caller")
	assert.Equal(t, "lfmZSsBde09Nb7LMue", out["event_uid"])

	s := NewService(fakeAuth{}, nil, nil).WithEventResolver(realResolver(t, &linkCodes{}))
	slug := "test-one-page-form-2027"
	_, err := s.ResolveEvent(context.Background(), &svc.ResolveEventPayload{Slug: &slug})
	var unauthorized *svc.UnauthorizedError
	assert.ErrorAs(t, err, &unauthorized, "no principal")
}

func TestResolveIsNotRateLimitedAndReadsEachLinkCodeOnce(t *testing.T) {
	reader := &linkCodes{}
	h := resolveHandler(t, realResolver(t, reader))
	for range formReadBurst + 5 {
		code, out := resolve(t, h, url.Values{"link_code": {"5czt8h"}}, "good")
		require.Equal(t, http.StatusOK, code, out)
	}
	assert.Equal(t, 1, reader.calls)
}

func TestAQueryThatCannotBeDecodedIsRefused(t *testing.T) {
	h := resolveHandler(t, realResolver(t, &linkCodes{}))
	for _, raw := range []string{"slug=test-one-page-form-2027&slug=%zz", "slug=%zz", "cvent_event_id=" + testCventEvent + "&x=%zz"} {
		req := httptest.NewRequest(http.MethodGet, "/events/resolve?x=1", nil)
		req.URL.RawQuery = raw
		req.Header.Set("Authorization", "Bearer good")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code, raw)
		assert.Contains(t, rec.Body.String(), `"invalid_request"`, raw)
	}
}
