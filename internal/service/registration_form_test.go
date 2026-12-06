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
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/auth"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
)

type fakeAuth struct{}

func (fakeAuth) ParsePrincipal(_ context.Context, token string) (auth.Principal, error) {
	if token != "good" {
		return auth.Principal{}, auth.ErrUnauthenticated
	}
	return auth.Principal{Principal: "jdoe"}, nil
}

type fakeForms struct {
	form     *registration.Form
	err      error
	fallback string
	calls    int
}

func (f *fakeForms) Form(context.Context, string) (*registration.Form, error) {
	f.calls++
	return f.form, f.err
}

func (f *fakeForms) FallbackURL(string) (string, bool) { return f.fallback, f.fallback != "" }

// serve sends a form request through the generated HTTP server.
func serve(t *testing.T, forms Forms, token string) (int, map[string]any) {
	t.Helper()
	mux := goahttp.NewMuxer()
	server := svcsvr.New(svc.NewEndpoints(NewService(fakeAuth{}, forms)), mux,
		goahttp.RequestDecoder, goahttp.ResponseEncoder, nil, nil)
	svcsvr.Mount(mux, server)

	req := httptest.NewRequest(http.MethodGet, "/events/lfx-event/registration-form", nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), rec.Body.String())
	return rec.Code, body
}

func TestRegistrationFormIsReturned(t *testing.T) {
	forms := &fakeForms{form: &registration.Form{
		Revision: "rev-1",
		Tickets: []registration.Ticket{{
			RegistrationTypeID: "type-1", RegistrationPathID: "path-1", AdmissionItemID: "item-1",
			Name: "Attendee", Fee: registration.Fee{AmountMinor: 0, Currency: "USD"},
		}},
		Questions: []cvent.Question{
			{ID: "q-1", Text: "Company", Type: "OpenEndedTextOneLine", ChoicesNotFound: true},
			{ID: "q-2", Text: "Diet", Type: "SingleChoice", Tag: "required", Code: "DIET",
				Choices: []cvent.Choice{{ID: "c-1", Text: "Vegan"}, {Text: "Other"}}},
		},
	}}

	status, body := serve(t, forms, "good")

	require.Equal(t, http.StatusOK, status)
	assert.JSONEq(t, `{
		"event_uid": "lfx-event",
		"form_revision": "rev-1",
		"tickets": [{"registration_type_id": "type-1", "admission_item_id": "item-1", "name": "Attendee",
			"fee": {"amount_minor": 0, "currency": "USD"}}],
		"questions": [
			{"id": "q-1", "text": "Company", "type": "OpenEndedTextOneLine", "choices": []},
			{"id": "q-2", "text": "Diet", "type": "SingleChoice", "tag": "required", "code": "DIET",
				"choices": [{"id": "c-1", "text": "Vegan"}, {"text": "Other"}]}
		]
	}`, mustJSON(t, body), "absent tag, code and choice IDs are omitted, not invented; the path ID stays internal")
}

func TestRegistrationFormErrors(t *testing.T) {
	tests := []struct {
		name     string
		forms    Forms
		token    string
		status   int
		body     string
		readsAny bool
	}{
		{
			name:   "missing token",
			forms:  &fakeForms{},
			status: http.StatusUnauthorized,
			body:   `{"code": "unauthorized", "message": "Authentication is required."}`,
		},
		{
			name:   "invalid token",
			forms:  &fakeForms{},
			token:  "bad",
			status: http.StatusUnauthorized,
			body:   `{"code": "unauthorized", "message": "Authentication is required."}`,
		},
		{
			name:   "native registration off",
			forms:  nil,
			token:  "good",
			status: http.StatusNotFound,
			body:   `{"code": "not_found", "message": "The event does not offer native registration."}`,
		},
		{
			name:     "event not configured",
			forms:    &fakeForms{err: config.ErrEventNotConfigured},
			token:    "good",
			status:   http.StatusNotFound,
			body:     `{"code": "not_found", "message": "The event does not offer native registration."}`,
			readsAny: true,
		},
		{
			name:     "event not enabled looks the same",
			forms:    &fakeForms{err: config.ErrEventNotEnabled},
			token:    "good",
			status:   http.StatusNotFound,
			body:     `{"code": "not_found", "message": "The event does not offer native registration."}`,
			readsAny: true,
		},
		{
			name: "unavailable with fallback",
			forms: &fakeForms{err: &registration.UnavailableError{Reason: registration.ReasonNoEligibleTicket},
				fallback: "https://cvent.me/example"},
			token:  "good",
			status: http.StatusConflict,
			body: `{"code": "registration_unavailable", "message": "Native registration is not available for this event.",
				"reason": "no_eligible_ticket", "fallback_url": "https://cvent.me/example"}`,
			readsAny: true,
		},
		{
			name:   "unavailable without fallback",
			forms:  &fakeForms{err: &registration.UnavailableError{Reason: registration.ReasonUnsupportedQuestion}},
			token:  "good",
			status: http.StatusConflict,
			body: `{"code": "registration_unavailable", "message": "Native registration is not available for this event.",
				"reason": "unsupported_question"}`,
			readsAny: true,
		},
		{
			name:     "cvent unavailable",
			forms:    &fakeForms{err: &registration.UpstreamError{Err: &cvent.Error{Reason: cvent.ReasonRateLimited, Status: 429}}},
			token:    "good",
			status:   http.StatusServiceUnavailable,
			body:     `{"code": "upstream_unavailable", "message": "Registration data is temporarily unavailable. Try again."}`,
			readsAny: true,
		},
		{
			name:     "unexpected error",
			forms:    &fakeForms{err: errors.New("boom with details")},
			token:    "good",
			status:   http.StatusInternalServerError,
			body:     `{"code": "internal_error", "message": "An unexpected error occurred."}`,
			readsAny: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, body := serve(t, tt.forms, tt.token)

			assert.Equal(t, tt.status, status)
			assert.JSONEq(t, tt.body, mustJSON(t, body))
			if f, ok := tt.forms.(*fakeForms); ok && !tt.readsAny {
				assert.Zero(t, f.calls, "an unauthenticated caller triggers no Cvent read")
			}
		})
	}
}

func TestRegistrationFormNeedsAPrincipal(t *testing.T) {
	forms := &fakeForms{}

	_, err := NewService(fakeAuth{}, forms).GetRegistrationForm(context.Background(), &svc.GetRegistrationFormPayload{EventUID: "lfx-event"})

	var unauthorized *svc.UnauthorizedError
	assert.ErrorAs(t, err, &unauthorized)
	assert.Zero(t, forms.calls)
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}
