// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	goahttp "goa.design/goa/v3/http"

	svcsvr "github.com/linuxfoundation/lfx-v2-event-service/gen/http/lfx_v2_event_service/server"
	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/middleware"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
)

type fakeRegistrar struct {
	attempt  *attempts.Attempt
	err      error
	fallback string
	who      registration.Registrant
	req      registration.CreateRequest
	uid      string
}

func (f *fakeRegistrar) Register(_ context.Context, who registration.Registrant, req registration.CreateRequest) (*attempts.Attempt, error) {
	f.who, f.req = who, req
	if err := req.Admit(); err != nil {
		return nil, err
	}
	return f.attempt, f.err
}

func (f *fakeRegistrar) Status(_ context.Context, principal, uid string) (*attempts.Attempt, error) {
	f.who = registration.Registrant{Principal: principal}
	f.uid = uid
	return f.attempt, f.err
}

func (f *fakeRegistrar) FallbackURL(string) (string, bool) { return f.fallback, f.fallback != "" }

const createBody = `{
	"registration_type_id": "type-1",
	"admission_item_id": "item-1",
	"form_revision": "rev-1",
	"answers": [{"question_id": "q1", "values": ["Acme"]}],
	"attribution": {"utm_source": "newsletter"}
}`

// post sends a create request to the handler.
func post(t *testing.T, h http.Handler, token, key, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/events/lfx-event/registrations", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())
	return rec, out
}

func createHandler(r Registrar) http.Handler {
	mux := goahttp.NewMuxer()
	server := svcsvr.New(svc.NewEndpoints(NewService(fakeAuth{}, nil, r)), mux,
		goahttp.RequestDecoder, ResponseEncoder, nil, ErrorFormatter)
	svcsvr.Mount(mux, server)
	return mux
}

func TestCreateReturnsTheRecordedAttempt(t *testing.T) {
	r := &fakeRegistrar{attempt: &attempts.Attempt{UID: "uid-1", State: attempts.StateAwaitingConfirmation}}

	rec, body := post(t, createHandler(r), "good", "key-1", createBody)

	assert.Equal(t, http.StatusAccepted, rec.Code, "a created attendee is not yet a registration")
	assert.Equal(t, map[string]any{"registration_uid": "uid-1", "status": "awaiting_confirmation",
		"next_action": "check_status"}, body)
	assert.Equal(t, "jdoe", r.who.Principal, "identity comes from the token")
	assert.Equal(t, "key-1", r.req.IdempotencyKey)
	assert.Equal(t, registration.Submission{
		RegistrationTypeID: "type-1", AdmissionItemID: "item-1", FormRevision: "rev-1",
		Answers: []cvent.Answer{{QuestionID: "q1", Values: []string{"Acme"}}},
	}, r.req.Submission)
	assert.Equal(t, map[string]string{"utm_source": "newsletter"}, r.req.Attribution)
}

func TestCreateStatusFollowsTheAttemptState(t *testing.T) {
	for name, tc := range map[string]struct {
		attempt attempts.Attempt
		status  int
		body    map[string]any
	}{
		"confirmed replay": {
			attempts.Attempt{UID: "uid-1", State: attempts.StateConfirmed}, http.StatusOK,
			map[string]any{"registration_uid": "uid-1", "status": "confirmed", "next_action": "none"},
		},
		"uncertain": {
			attempts.Attempt{UID: "uid-1", State: attempts.StateOutcomeUnknown, ErrorCode: "create_outcome_unknown"},
			http.StatusAccepted,
			map[string]any{"registration_uid": "uid-1", "status": "outcome_unknown", "error_code": "create_outcome_unknown",
				"next_action": "check_status"},
		},
		"rejected": {
			attempts.Attempt{UID: "uid-1", State: attempts.StateRejected, ErrorCode: "already_registered"},
			http.StatusUnprocessableEntity,
			map[string]any{
				"code": "registration_rejected", "message": "The registration was not created.",
				"registration_uid": "uid-1", "status": "rejected", "error_code": "already_registered",
				"next_action": "use_fallback", "fallback_url": "https://cvent.me/example",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := &fakeRegistrar{attempt: &tc.attempt, fallback: "https://cvent.me/example"}

			rec, body := post(t, createHandler(r), "good", "key-1", createBody)

			assert.Equal(t, tc.status, rec.Code)
			assert.Equal(t, tc.body, body)
		})
	}
}

func TestCreateErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		status int
		code   string
		reason string
	}{
		"not native":         {config.ErrEventNotConfigured, http.StatusNotFound, "not_found", ""},
		"no email":           {registration.ErrNoEmail, http.StatusForbidden, "forbidden", ""},
		"ticket not offered": {registration.ErrTicketNotOffered, http.StatusForbidden, "forbidden", ""},
		"invalid answer":     {&registration.InvalidRequestError{Message: "unknown question q9"}, http.StatusBadRequest, "invalid_request", ""},
		"invalid key":        {attempts.ErrInvalidRequest, http.StatusBadRequest, "invalid_request", ""},
		"form changed":       {registration.ErrFormChanged, http.StatusConflict, "form_changed", ""},
		"key reused":         {attempts.ErrIdempotencyConflict, http.StatusConflict, "idempotency_conflict", ""},
		"event closed":       {&registration.UnavailableError{Reason: registration.ReasonEventClosed}, http.StatusConflict, "registration_unavailable", "event_closed"},
		"ticket became paid": {&registration.UnavailableError{Reason: registration.ReasonNotFree}, http.StatusConflict, "registration_unavailable", "ticket_unavailable"},
		"cvent unavailable":  {&registration.UpstreamError{Err: errors.New("down")}, http.StatusServiceUnavailable, "upstream_unavailable", ""},
		"state unavailable":  {&registration.StateError{Err: errors.New("down")}, http.StatusServiceUnavailable, "upstream_unavailable", ""},
		"unexpected":         {errors.New("boom"), http.StatusInternalServerError, "internal_error", ""},
	} {
		t.Run(name, func(t *testing.T) {
			r := &fakeRegistrar{err: tc.err, fallback: "https://cvent.me/example"}

			rec, body := post(t, createHandler(r), "good", "key-1", createBody)

			assert.Equal(t, tc.status, rec.Code)
			assert.Equal(t, tc.code, body["code"])
			if tc.reason != "" {
				assert.Equal(t, tc.reason, body["reason"])
				assert.Equal(t, "https://cvent.me/example", body["fallback_url"])
			} else {
				assert.NotContains(t, body, "fallback_url")
			}
		})
	}
}

func TestRefusedCredentialsBeforeTheAttemptAreLoggedForAnOperator(t *testing.T) {
	for name, tc := range map[string]struct {
		err   error
		level string
	}{
		"credentials refused": {&registration.UpstreamError{Err: &cvent.Error{Reason: cvent.ReasonForbidden, Status: 403}}, "level=ERROR"},
		"cvent down":          {&registration.UpstreamError{Err: &cvent.Error{Reason: cvent.ReasonServerError, Status: 502}}, "level=WARN"},
	} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })

			rec, body := post(t, createHandler(&fakeRegistrar{err: tc.err}), "good", "key-1", createBody)

			assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
			assert.Equal(t, "upstream_unavailable", body["code"])
			assert.Contains(t, logs.String(), tc.level+" msg=\"registration unavailable: cvent")
		})
	}
}

func TestNewSubmissionsAreRateLimitedPerPrincipal(t *testing.T) {
	h := createHandler(&fakeRegistrar{attempt: &attempts.Attempt{UID: "uid-1", State: attempts.StateStarted}})
	for range submissionBurst {
		rec, _ := post(t, h, "good", "key-1", createBody)
		require.Equal(t, http.StatusAccepted, rec.Code)
	}

	rec, body := post(t, h, "good", "key-1", createBody)
	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Equal(t, "rate_limited", body["code"])
	assert.NotEmpty(t, rec.Header().Get("Retry-After"))

	rec, _ = post(t, h, "other", "key-1", createBody)
	assert.Equal(t, http.StatusAccepted, rec.Code, "another principal has its own budget")
}

func TestCreateRequiresAuthKeyAndRegistration(t *testing.T) {
	r := &fakeRegistrar{attempt: &attempts.Attempt{UID: "uid-1", State: attempts.StateStarted}}

	rec, _ := post(t, createHandler(r), "", "key-1", createBody)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	rec, body := post(t, createHandler(nil), "good", "key-1", createBody)
	assert.Equal(t, http.StatusNotFound, rec.Code, "native registration is off")
	assert.Equal(t, "not_found", body["code"])
}

func TestMalformedRequestsGetTheDesignedErrorWithoutValues(t *testing.T) {
	r := &fakeRegistrar{attempt: &attempts.Attempt{UID: "uid-1", State: attempts.StateStarted}}
	secret := strings.Repeat("s", 201)
	for name, tc := range map[string]struct{ key, body string }{
		"missing key":      {"", createBody},
		"malformed json":   {"key-1", `{"answers": [`},
		"missing answers":  {"key-1", `{"registration_type_id": "t", "admission_item_id": "i", "form_revision": "r"}`},
		"too long a value": {"key-1", `{"registration_type_id": "t", "admission_item_id": "i", "form_revision": "r", "answers": [], "attribution": {"utm_source": "` + secret + `"}}`},
		"null answer":      {"key-1", `{"registration_type_id": "t", "admission_item_id": "i", "form_revision": "r", "answers": [null]}`},
	} {
		t.Run(name, func(t *testing.T) {
			r.req = registration.CreateRequest{}

			rec, body := post(t, createHandler(r), "good", tc.key, tc.body)

			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Equal(t, "invalid_request", body["code"])
			assert.NotEmpty(t, body["message"])
			assert.NotContains(t, rec.Body.String(), secret, "submitted values are not echoed")
			assert.Empty(t, r.req.IdempotencyKey, "nothing reaches the registrar")
		})
	}
}

func TestOversizedBodyIsRefusedBeforeDecoding(t *testing.T) {
	r := &fakeRegistrar{attempt: &attempts.Attempt{UID: "uid-1", State: attempts.StateStarted}}
	h := middleware.BodyLimitMiddleware(1024)(createHandler(r))
	body := `{"registration_type_id": "t", "admission_item_id": "i", "form_revision": "r", "answers": [],
		"attribution": {"utm_source": "` + strings.Repeat("x", 2048) + `"}}`

	rec, out := post(t, h, "good", "key-1", body)

	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "invalid_request", out["code"])
	assert.Empty(t, r.req.IdempotencyKey, "nothing reaches the registrar")
}
