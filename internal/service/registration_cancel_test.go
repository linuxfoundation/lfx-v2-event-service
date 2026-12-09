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
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	goahttp "goa.design/goa/v3/http"

	svcsvr "github.com/linuxfoundation/lfx-v2-event-service/gen/http/lfx_v2_event_service/server"
	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
)

type fakeCanceller struct {
	fakeRegistrar
	calls int
}

func (f *fakeCanceller) Cancel(_ context.Context, principal, uid string) (*attempts.Attempt, error) {
	f.calls++
	f.who = registration.Registrant{Principal: principal}
	f.uid = uid
	return f.attempt, f.err
}

func cancelHandler(c *fakeCanceller, on bool) http.Handler {
	mux := goahttp.NewMuxer()
	s := NewService(fakeAuth{}, nil, &c.fakeRegistrar)
	if on {
		s.WithCancellation(c)
	}
	server := svcsvr.New(svc.NewEndpoints(s), mux, goahttp.RequestDecoder, ResponseEncoder, nil, ErrorFormatter)
	svcsvr.Mount(mux, server)
	return mux
}

func deleteRegistration(t *testing.T, h http.Handler, token, uid string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodDelete, "/registrations/"+uid, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())
	return rec, out
}

func TestACancelledRegistrationAnswers200(t *testing.T) {
	c := &fakeCanceller{fakeRegistrar: fakeRegistrar{attempt: &attempts.Attempt{UID: statusUID, EventUID: "lfx-event",
		State: attempts.StateCancelled}}}

	rec, body := deleteRegistration(t, cancelHandler(c, true), "good", statusUID)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, map[string]any{"registration_uid": statusUID, "event_uid": "lfx-event",
		"status": "cancelled", "next_action": "none"}, body)
	assert.Equal(t, "jdoe", c.who.Principal, "the owner is checked against the token's principal")
	assert.Equal(t, statusUID, c.uid)
}

func TestACancellationBeingReadBackAnswers202(t *testing.T) {
	c := &fakeCanceller{fakeRegistrar: fakeRegistrar{attempt: &attempts.Attempt{UID: statusUID, EventUID: "lfx-event",
		State: attempts.StateConfirmed, ConfirmationNumber: "ABC123",
		Progress: attempts.Progress{CancelSentAt: time.Now()}}}}

	rec, body := deleteRegistration(t, cancelHandler(c, true), "good", statusUID)

	assert.Equal(t, http.StatusAccepted, rec.Code)
	assert.Equal(t, map[string]any{"registration_uid": statusUID, "event_uid": "lfx-event",
		"status": "confirmed", "next_action": "check_status"}, body, "no confirmation number")

	rec, body = getStatus(t, cancelHandler(c, true), "good", statusUID)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "check_status", body["next_action"], "the status says it is still changing")
}

func TestCancellationErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		err      error
		fallback string
		status   int
		body     map[string]any
	}{
		"not found": {attempts.ErrNotFound, "", http.StatusNotFound,
			map[string]any{"code": "not_found", "message": "The registration was not found."}},
		"someone else's": {registration.ErrNotOwner, "", http.StatusForbidden,
			map[string]any{"code": "forbidden", "message": "This registration is not yours."}},
		"not confirmed": {&registration.CancelError{Code: registration.CodeNotCancellable}, "", http.StatusConflict,
			map[string]any{"code": "not_cancellable", "message": "Only a confirmed registration can be cancelled."}},
		"made in Cvent": {&registration.CancelError{Code: registration.CodeCancelInCvent, EventUID: "lfx-event"},
			"https://cvent.me/example", http.StatusConflict,
			map[string]any{"code": "cancel_in_cvent", "message": "This registration is cancelled through Cvent.",
				"fallback_url": "https://cvent.me/example"}},
		"edit in flight": {attempts.ErrEditInProgress, "", http.StatusConflict,
			map[string]any{"code": "edit_in_progress", "message": "A change to this registration is in progress. Try again in a few minutes."}},
		"unconfirmed": {registration.ErrCancelUnconfirmed, "", http.StatusServiceUnavailable,
			map[string]any{"code": "cancellation_unconfirmed",
				"message": "The cancellation could not be confirmed yet. Check the registration's status, then try again."}},
		"state store": {&registration.StateError{Err: errors.New("nats down")}, "", http.StatusServiceUnavailable,
			map[string]any{"code": "upstream_unavailable", "message": "Registration is temporarily unavailable. Try again."}},
		"cvent": {&cvent.Error{Reason: cvent.ReasonServerError, Status: 503}, "", http.StatusServiceUnavailable,
			map[string]any{"code": "upstream_unavailable", "message": "Registration is temporarily unavailable. Try again."}},
	} {
		t.Run(name, func(t *testing.T) {
			c := &fakeCanceller{fakeRegistrar: fakeRegistrar{err: tc.err, fallback: tc.fallback}}

			rec, body := deleteRegistration(t, cancelHandler(c, true), "good", statusUID)

			assert.Equal(t, tc.status, rec.Code)
			assert.Equal(t, tc.body, body)
		})
	}
}

func TestCancellationIsRefusedWhenOffImpersonatedOrUnauthenticated(t *testing.T) {
	for name, tc := range map[string]struct {
		token  string
		on     bool
		status int
		code   string
	}{
		"off":          {"good", false, http.StatusNotFound, "not_found"},
		"impersonated": {"impersonated", true, http.StatusForbidden, "impersonation_not_allowed"},
		"no token":     {"", true, http.StatusUnauthorized, ""},
	} {
		t.Run(name, func(t *testing.T) {
			c := &fakeCanceller{fakeRegistrar: fakeRegistrar{attempt: &attempts.Attempt{UID: statusUID,
				State: attempts.StateCancelled}}}

			rec, body := deleteRegistration(t, cancelHandler(c, tc.on), tc.token, statusUID)

			assert.Equal(t, tc.status, rec.Code)
			if tc.code != "" {
				assert.Equal(t, tc.code, body["code"])
			}
			assert.Zero(t, c.calls, "nothing is cancelled")
		})
	}
}

func TestCancellationsAreRateLimited(t *testing.T) {
	c := &fakeCanceller{fakeRegistrar: fakeRegistrar{attempt: &attempts.Attempt{UID: statusUID, EventUID: "lfx-event",
		State: attempts.StateCancelled}}}
	h := cancelHandler(c, true)

	var rec *httptest.ResponseRecorder
	for range submissionBurst + 1 {
		rec, _ = deleteRegistration(t, h, "good", statusUID)
	}

	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.NotEmpty(t, rec.Header().Get("Retry-After"))
	assert.Equal(t, submissionBurst, c.calls)
}

func TestAnUnresolvedCancellationKeepsTheClientPolling(t *testing.T) {
	c := &fakeCanceller{fakeRegistrar: fakeRegistrar{attempt: &attempts.Attempt{UID: statusUID, EventUID: "lfx-event",
		State: attempts.StateConfirmed, ConfirmationNumber: "ABC123",
		Progress: attempts.Progress{CancelSentAt: time.Now().Add(-time.Hour)}}}}

	rec, body := getStatus(t, cancelHandler(c, true), "good", statusUID)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "check_status", body["next_action"], "until Cvent shows it, however long ago it was sent")
}
