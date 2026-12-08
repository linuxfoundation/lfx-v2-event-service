// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
)

// Someone acting as another user must never create a registration for them
// or see their confirmation number, which admits its owner at check-in.
func TestImpersonatedSessionsAreRefused(t *testing.T) {
	confirmed := &attempts.Attempt{UID: statusUID, EventUID: "lfx-event",
		State: attempts.StateConfirmed, ConfirmationNumber: "ABC123"}

	t.Run("create", func(t *testing.T) {
		r := &fakeRegistrar{attempt: confirmed}
		rec, body := post(t, createHandler(r), "impersonated", "key-1", createBody)
		assert.Equal(t, http.StatusForbidden, rec.Code)
		assert.Equal(t, "impersonation_not_allowed", body["code"])
		assert.Empty(t, r.who.Principal, "nothing reached the registrar")
	})
	t.Run("status", func(t *testing.T) {
		r := &fakeRegistrar{attempt: confirmed}
		rec, body := getStatus(t, createHandler(r), "impersonated", statusUID)
		assert.Equal(t, http.StatusForbidden, rec.Code)
		assert.Equal(t, "impersonation_not_allowed", body["code"])
		assert.NotContains(t, body, "confirmation_number")
		assert.Empty(t, r.uid, "the store was not read")
	})
	t.Run("accepted registration", func(t *testing.T) {
		r := &fakeRegistrations{accepted: &registration.Accepted{ConfirmationNumber: "CONF-1"}}
		rec, body := getRegistration(t, readHandler(r), "impersonated")
		assert.Equal(t, http.StatusForbidden, rec.Code)
		assert.Equal(t, "impersonation_not_allowed", body["code"])
		assert.Zero(t, r.calls, "Cvent was not read")
	})
}
