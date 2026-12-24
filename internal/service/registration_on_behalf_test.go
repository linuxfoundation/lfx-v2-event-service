// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	goahttp "goa.design/goa/v3/http"

	svcsvr "github.com/linuxfoundation/lfx-v2-event-service/gen/http/lfx_v2_event_service/server"
	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/profile"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
)

const attendeeEmail = "asmith@example.com"

var fixedTime = time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)

// fakeDirectory answers email lookups.
type fakeDirectory struct {
	username string
	err      error
	emails   []string
}

func (f *fakeDirectory) Username(_ context.Context, email string) (string, error) {
	f.emails = append(f.emails, email)
	return f.username, f.err
}

// allowed names those who may register others.
type allowed []string

func (a allowed) MayRegisterOthers(principal string) bool { return slices.Contains(a, principal) }

func onBehalfHandler(s *Service) http.Handler {
	mux := goahttp.NewMuxer()
	server := svcsvr.New(svc.NewEndpoints(s), mux, goahttp.RequestDecoder, ResponseEncoder, nil, ErrorFormatter)
	svcsvr.Mount(mux, server)
	return mux
}

func onBehalf(t *testing.T, h http.Handler, token, email string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	body := `{"attendee_email": "` + email + `", "registration_type_id": "type-1", "admission_item_id": "item-1",
		"form_revision": "rev-1", "answers": [{"question_id": "q1", "values": ["Acme"]}],
		"contact": {"first_name": "Ann", "last_name": "Smith"}, "discount_code": "FREE"}`
	req := httptest.NewRequest(http.MethodPost, "/events/lfx-event/registrations/on-behalf", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "key-1")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())
	return rec, out
}

// captureLogs returns everything logged during the test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &logs
}

func TestOnBehalfRegistersTheHolderOfTheEmail(t *testing.T) {
	logs := captureLogs(t)
	r := &fakeRegistrar{attempt: &attempts.Attempt{UID: "uid-1", State: attempts.StateConfirmed,
		ConfirmationNumber: "ABC123"}}
	d := &fakeDirectory{username: "asmith"}
	h := onBehalfHandler(NewService(fakeAuth{}, nil, r).WithRegistrars(allowed{"jdoe"}).WithDirectory(d))

	rec, body := onBehalf(t, h, "good", "ASmith@Example.com")

	assert.Equal(t, http.StatusOK, rec.Code, "%v", body)
	assert.Equal(t, map[string]any{"registration_uid": "uid-1", "status": "confirmed", "next_action": "none"}, body,
		"the confirmation number is the attendee's alone")
	assert.Equal(t, []string{attendeeEmail}, d.emails)
	assert.Equal(t, registration.Registrant{Principal: "asmith", Email: attendeeEmail, RegisteredBy: "jdoe"}, r.who)
	require.NotNil(t, r.req.Contact)
	assert.Equal(t, "Ann", r.req.Contact.FirstName)
	assert.Equal(t, "FREE", r.req.Submission.DiscountCode)
	for _, personal := range []string{attendeeEmail, "asmith", "jdoe", "ABC123"} {
		assert.NotContains(t, strings.ToLower(logs.String()), strings.ToLower(personal))
	}
}

func TestOnlyNamedPrincipalsMayRegisterOthers(t *testing.T) {
	for name, list := range map[string]Registrars{
		"no list set":   nil,
		"an empty list": allowed{},
		"not on it":     allowed{"asmith", "JDoe"},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			r := &fakeRegistrar{}
			d := &fakeDirectory{username: "asmith"}
			s := NewService(fakeAuth{}, nil, r).WithDirectory(d)
			if list != nil {
				s.WithRegistrars(list)
			}

			rec, body := onBehalf(t, onBehalfHandler(s), "good", attendeeEmail)

			assert.Equal(t, http.StatusForbidden, rec.Code, "%v", body)
			assert.Equal(t, "not_allowed", body["code"])
			assert.Empty(t, d.emails, "no account is looked up")
			assert.Empty(t, r.who.Principal)
			assert.NotContains(t, logs.String(), "jdoe")
			assert.NotContains(t, logs.String(), attendeeEmail)
		})
	}
}

func TestOnBehalfAPendingAttemptCarriesNoConfirmationNumber(t *testing.T) {
	r := &fakeRegistrar{attempt: &attempts.Attempt{UID: "uid-1", State: attempts.StateAwaitingConfirmation,
		ConfirmationNumber: "ABC123"}}
	s := NewService(fakeAuth{}, nil, r).WithRegistrars(allowed{"jdoe"}).
		WithDirectory(&fakeDirectory{username: "asmith"})

	rec, body := onBehalf(t, onBehalfHandler(s), "good", attendeeEmail)

	assert.Equal(t, http.StatusAccepted, rec.Code, "%v", body)
	assert.Equal(t, map[string]any{"registration_uid": "uid-1", "status": "awaiting_confirmation",
		"next_action": "check_status"}, body)
}

func TestOnBehalfRefusals(t *testing.T) {
	tests := []struct {
		name      string
		directory *fakeDirectory
		registrar *fakeRegistrar
		token     string
		email     string
		status    int
		code      string
	}{
		{name: "no account", directory: &fakeDirectory{err: profile.ErrNoAccount}, status: 404, code: "attendee_not_found"},
		{name: "auth service down", directory: &fakeDirectory{err: profile.ErrUnavailable}, status: 503,
			code: "upstream_unavailable"},
		{name: "own email", directory: &fakeDirectory{username: "jdoe"}, status: 400, code: "invalid_request"},
		{name: "named address", email: "Ann <asmith@example.com>", status: 400, code: "invalid_request"},
		{name: "impersonated", token: "impersonated", status: 403, code: "impersonation_not_allowed"},
		{name: "already registered", registrar: &fakeRegistrar{err: registration.ErrAlreadyRegistered},
			status: 409, code: "already_registered"},
		{name: "already registered in cvent", registrar: rejected(registration.CodeAlreadyRegistered),
			status: 409, code: "already_registered"},
		{name: "attendee's contact unusable", registrar: rejected(registration.CodeContactIncomplete),
			status: 409, code: "registration_unavailable"},
		{name: "attendee's contact unlinked", registrar: rejected(registration.CodeContactUnlinked),
			status: 409, code: "registration_unavailable"},
		{name: "passing failure", registrar: rejected(registration.CodeUpstreamUnavailable),
			status: 422, code: "registration_rejected"},
		{name: "write cvent refused", registrar: rejected(registration.CodeCventRejected),
			status: 422, code: "registration_rejected"},
		{name: "replay of a cancelled one", registrar: &fakeRegistrar{attempt: &attempts.Attempt{UID: "uid-1",
			State: attempts.StateCancelled}}, status: 404, code: "not_found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.directory == nil {
				tt.directory = &fakeDirectory{username: "asmith"}
			}
			if tt.registrar == nil {
				tt.registrar = &fakeRegistrar{}
			}
			if tt.token == "" {
				tt.token = "good"
			}
			if tt.email == "" {
				tt.email = attendeeEmail
			}
			s := NewService(fakeAuth{}, nil, tt.registrar).WithRegistrars(allowed{"jdoe"}).WithDirectory(tt.directory)

			rec, body := onBehalf(t, onBehalfHandler(s), tt.token, tt.email)

			assert.Equal(t, tt.status, rec.Code, "%v", body)
			assert.Equal(t, tt.code, body["code"], "%v", body)
		})
	}
}

func rejected(code string) *fakeRegistrar {
	return &fakeRegistrar{fallback: "https://cvent.example.com/register",
		attempt: &attempts.Attempt{UID: "uid-1", State: attempts.StateRejected, ErrorCode: code}}
}

func TestOnBehalfOfARestrictedEventAdmitsTheAttendee(t *testing.T) {
	r := &fakeRegistrar{attempt: &attempts.Attempt{UID: "uid-1", State: attempts.StateConfirmed}}
	d := &fakeDirectory{username: "asmith"}

	rec, _ := onBehalf(t, onBehalfHandler(NewService(fakeAuth{}, nil, r).WithRegistrars(allowed{"jdoe"}).WithDirectory(d).
		WithAudience(onlyAudience{"asmith"})), "good", attendeeEmail)
	assert.Equal(t, http.StatusOK, rec.Code, "the attendee is admitted, though the caller is not")

	rec, body := onBehalf(t, onBehalfHandler(NewService(fakeAuth{}, nil, r).WithRegistrars(allowed{"jdoe"}).WithDirectory(d).
		WithAudience(onlyAudience{"jdoe"})), "good", attendeeEmail)
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "registration_unavailable", body["code"])
	assert.NotContains(t, body, "fallback_url")
}

func TestOnBehalfLimitsEmailLookups(t *testing.T) {
	d := &fakeDirectory{err: profile.ErrNoAccount}
	h := onBehalfHandler(NewService(fakeAuth{}, nil, &fakeRegistrar{}).WithRegistrars(allowed{"jdoe"}).WithDirectory(d))
	for range onBehalfBurst {
		rec, _ := onBehalf(t, h, "good", attendeeEmail)
		require.Equal(t, http.StatusNotFound, rec.Code)
	}

	rec, body := onBehalf(t, h, "good", attendeeEmail)

	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Equal(t, "rate_limited", body["code"])
	assert.NotEmpty(t, rec.Header().Get("Retry-After"))
	assert.Len(t, d.emails, onBehalfBurst, "a limited request looks nothing up")
}

func TestStatusForTheRegistrarHidesTheAttendeesDetails(t *testing.T) {
	r := &fakeRegistrar{asRegistrar: true, attempt: &attempts.Attempt{UID: statusUID, EventUID: "lfx-event",
		State: attempts.StateConfirmed, ConfirmationNumber: "ABC123",
		Progress: attempts.Progress{CancelSentAt: fixedTime}}}

	rec, body := getStatus(t, createHandler(r), "good", statusUID)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, map[string]any{"registration_uid": statusUID, "event_uid": "lfx-event",
		"status": "confirmed", "next_action": "none"}, body)

	r.attempt = &attempts.Attempt{UID: statusUID, EventUID: "lfx-event",
		State: attempts.StateFailedNeedsAttention, ErrorCode: registration.CodeContactAmbiguous}
	_, body = getStatus(t, createHandler(r), "good", statusUID)
	assert.NotContains(t, body, "error_code")
	assert.Equal(t, "check_status", body["next_action"])
}

func TestOnBehalfTakesTheRegistrarEmailFromTheirToken(t *testing.T) {
	logs := captureLogs(t)
	r := &fakeRegistrar{attempt: &attempts.Attempt{UID: "uid-1", State: attempts.StateConfirmed}}
	h := onBehalfHandler(NewService(fakeAuth{}, nil, r).WithRegistrars(allowed{"jdoe"}).
		WithDirectory(&fakeDirectory{username: "asmith"}))

	rec, body := onBehalf(t, h, "verified", attendeeEmail)

	assert.Equal(t, http.StatusOK, rec.Code, "%v", body)
	assert.Equal(t, "jdoe@example.com", r.who.RegisteredByEmail)
	assert.NotContains(t, logs.String(), "jdoe@example.com")
}
