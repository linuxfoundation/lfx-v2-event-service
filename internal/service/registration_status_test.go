// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/middleware"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
)

const statusUID = "0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b"

// getStatus sends a status request to the handler.
func getStatus(t *testing.T, h http.Handler, token, uid string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/registrations/"+uid+"/status", nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())
	return rec, out
}

func TestStatusIsReadForItsOwner(t *testing.T) {
	r := &fakeRegistrar{attempt: &attempts.Attempt{UID: statusUID, EventUID: "lfx-event",
		State: attempts.StateConfirmed, ConfirmationNumber: "ABC123"}}

	rec, body := getStatus(t, createHandler(r), "good", statusUID)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, map[string]any{"registration_uid": statusUID, "event_uid": "lfx-event",
		"status": "confirmed", "next_action": "none", "confirmation_number": "ABC123"}, body)
	assert.Equal(t, "jdoe", r.who.Principal, "the owner is checked against the token's principal")
	assert.Equal(t, statusUID, r.uid)
}

func TestStatusIsNeverCached(t *testing.T) {
	r := &fakeRegistrar{attempt: &attempts.Attempt{UID: statusUID, EventUID: "lfx-event",
		State: attempts.StateConfirmed, ConfirmationNumber: "ABC123"}}
	h := middleware.NoStoreMiddleware()(createHandler(r))

	for _, token := range []string{"good", ""} {
		rec, _ := getStatus(t, h, token, statusUID)

		assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"),
			"the confirmation number must not stay in a browser cache, nor an error replace a later status")
	}
}

func TestStatusGuidesTheClientForEachState(t *testing.T) {
	for name, tc := range map[string]struct {
		attempt attempts.Attempt
		body    map[string]any
	}{
		"pending": {
			attempts.Attempt{State: attempts.StateAwaitingConfirmation, ConfirmationNumber: "ABC123"},
			map[string]any{"status": "awaiting_confirmation", "next_action": "check_status"},
		},
		"uncertain": {
			attempts.Attempt{State: attempts.StateOutcomeUnknown, ErrorCode: registration.CodeCreateOutcomeUnknown},
			map[string]any{"status": "outcome_unknown", "error_code": "create_outcome_unknown", "next_action": "check_status"},
		},
		"with an operator": {
			attempts.Attempt{State: attempts.StateFailedNeedsAttention, ErrorCode: registration.CodeContactAmbiguous},
			map[string]any{"status": "failed_needs_attention", "error_code": "contact_ambiguous", "next_action": "check_status"},
		},
		"rejected, may submit again": {
			attempts.Attempt{State: attempts.StateRejected, ErrorCode: registration.CodeUpstreamUnavailable},
			map[string]any{"status": "rejected", "error_code": "upstream_unavailable", "next_action": "submit_again"},
		},
		"rejected while a contact create is unresolved": {
			attempts.Attempt{State: attempts.StateRejected, ErrorCode: registration.CodeContactOutcomeUnknown},
			map[string]any{"status": "rejected", "error_code": "contact_outcome_unknown", "next_action": "retry_later"},
		},
		"already registered in Cvent": {
			attempts.Attempt{State: attempts.StateRejected, ErrorCode: registration.CodeAlreadyRegistered},
			map[string]any{"status": "rejected", "error_code": "already_registered", "next_action": "use_fallback",
				"fallback_url": "https://cvent.me/example"},
		},
		"profile without a usable name": {
			attempts.Attempt{State: attempts.StateRejected, ErrorCode: registration.CodeProfileIncomplete},
			map[string]any{"status": "rejected", "error_code": "profile_incomplete", "next_action": "use_fallback",
				"fallback_url": "https://cvent.me/example"},
		},
		"Cvent contact without a name": {
			attempts.Attempt{State: attempts.StateRejected, ErrorCode: registration.CodeContactIncomplete},
			map[string]any{"status": "rejected", "error_code": "contact_incomplete", "next_action": "use_fallback",
				"fallback_url": "https://cvent.me/example"},
		},
		"Cvent holds an unlinked contact with the email": {
			attempts.Attempt{State: attempts.StateRejected, ErrorCode: registration.CodeContactUnlinked},
			map[string]any{"status": "rejected", "error_code": "contact_unlinked", "next_action": "use_fallback",
				"fallback_url": "https://cvent.me/example"},
		},
		"Cvent refuses to register the cancelled attendee again": {
			attempts.Attempt{State: attempts.StateRejected, ErrorCode: registration.CodeReregistrationRefused},
			map[string]any{"status": "rejected", "error_code": "reregistration_refused", "next_action": "use_fallback",
				"fallback_url": "https://cvent.me/example"},
		},
		"Cvent refuses the service's credentials": {
			attempts.Attempt{State: attempts.StateRejected, ErrorCode: registration.CodeCventAccessDenied},
			map[string]any{"status": "rejected", "error_code": "cvent_access_denied", "next_action": "use_fallback",
				"fallback_url": "https://cvent.me/example"},
		},
		"cancelled": {
			attempts.Attempt{State: attempts.StateCancelled, ConfirmationNumber: "ABC123"},
			map[string]any{"status": "cancelled", "next_action": "none"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			a := tc.attempt
			a.UID, a.EventUID = statusUID, "lfx-event"
			r := &fakeRegistrar{attempt: &a, fallback: "https://cvent.me/example"}

			rec, body := getStatus(t, createHandler(r), "good", statusUID)

			assert.Equal(t, http.StatusOK, rec.Code)
			tc.body["registration_uid"], tc.body["event_uid"] = statusUID, "lfx-event"
			assert.Equal(t, tc.body, body, "the confirmation number is only returned once confirmed")
		})
	}
}

func TestStatusErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		registrar Registrar
		token     string
		uid       string
		status    int
		code      string
	}{
		"no token":            {&fakeRegistrar{}, "", statusUID, http.StatusUnauthorized, "unauthorized"},
		"malformed uid":       {&fakeRegistrar{}, "good", "not-a-uid", http.StatusBadRequest, "invalid_request"},
		"someone else's":      {&fakeRegistrar{err: registration.ErrNotOwner}, "other", statusUID, http.StatusForbidden, "forbidden"},
		"unknown":             {&fakeRegistrar{err: attempts.ErrNotFound}, "good", statusUID, http.StatusNotFound, "not_found"},
		"registration is off": {nil, "good", statusUID, http.StatusNotFound, "not_found"},
		"store unavailable": {&fakeRegistrar{err: &registration.StateError{Err: errors.New("down")}}, "good", statusUID,
			http.StatusServiceUnavailable, "upstream_unavailable"},
		"unexpected": {&fakeRegistrar{err: errors.New("boom")}, "good", statusUID,
			http.StatusInternalServerError, "internal_error"},
	} {
		t.Run(name, func(t *testing.T) {
			rec, body := getStatus(t, createHandler(tc.registrar), tc.token, tc.uid)

			assert.Equal(t, tc.status, rec.Code)
			assert.Equal(t, tc.code, body["code"])
			assert.NotContains(t, body, "confirmation_number")
		})
	}
}
