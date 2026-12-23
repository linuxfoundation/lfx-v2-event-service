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

func TestDebugPayloadLogsNeverCarryContactDetails(t *testing.T) {
	name, company, street := "Jane", "Acme", "1 Main St"
	form := &svc.RegistrationForm{EventUID: "lfx-event", FormRevision: "rev-1",
		Contact: &svc.ContactDetails{FirstName: &name, Company: &company, Address1: &street}}

	logged := redactedPayload(context.Background(), form)

	for _, value := range []string{name, company, street} {
		assert.NotContains(t, logged, value)
	}
	assert.Contains(t, logged, "rev-1", "the event's form is still logged")
	assert.NotNil(t, form.Contact, "the response itself is untouched")
}

func TestDebugPayloadLogsNeverCarryACompanyCode(t *testing.T) {
	code := &svc.CompanyCode{UID: "uid-1", Code: "LFX-EXAMPLE"}

	for _, v := range []any{code, &svc.CompanyCodeList{Codes: []*svc.CompanyCode{code}}} {
		assert.NotContains(t, redactedPayload(context.Background(), v), "EXAMPLE")
	}
}
