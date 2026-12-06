// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
)

func TestDebugPayloadLogsNeverCarryTheToken(t *testing.T) {
	token := "eyJhbGciOiJQUzI1NiJ9.secret"
	payload := &svc.GetRegistrationFormPayload{EventUID: "lfx-event", BearerToken: &token}

	logged := redactedPayload(context.Background(), payload)

	assert.NotContains(t, logged, "secret")
	assert.Contains(t, logged, "lfx-event", "the rest of the payload is still logged")
	assert.Equal(t, token, *payload.BearerToken, "the request's own payload is untouched")
}

func TestDebugPayloadLogsRedactUnreviewedTypes(t *testing.T) {
	type futurePayload struct{ Answers []string }

	logged := redactedPayload(context.Background(), &futurePayload{Answers: []string{"vegetarian"}})

	assert.Equal(t, "<redacted>", logged)
}
