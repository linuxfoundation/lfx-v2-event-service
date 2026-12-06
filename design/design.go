// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package design defines the Goa API and service endpoints.
// Run `make apigen` to regenerate the code in gen/ after modifying this file.
package design

import "goa.design/goa/v3/dsl"

var _ = dsl.API("lfx-v2-event-service", func() {
	dsl.Title("LFX V2 Event Service")
	dsl.Version("1.0")
})

// JWTAuth is the Heimdall-issued JWT that identifies the caller.
var JWTAuth = dsl.JWTSecurity("jwt", func() {
	dsl.Description("Heimdall authorization")
})

var _ = dsl.Service("lfx_v2_event_service", func() {
	dsl.Description("LFX V2 Event Service: native registration on Cvent events")

	dsl.Method("livez", func() {
		dsl.Description("Liveness probe.")
		dsl.Meta("swagger:generate", "false")
		dsl.Result(dsl.Bytes, func() { dsl.Example("OK") })
		dsl.HTTP(func() {
			dsl.GET("/livez")
			dsl.Response(dsl.StatusOK, func() { dsl.ContentType("text/plain") })
		})
	})

	dsl.Method("readyz", func() {
		dsl.Description("Readiness probe.")
		dsl.Meta("swagger:generate", "false")
		dsl.Result(dsl.Bytes, func() { dsl.Example("OK") })
		dsl.Error("ServiceUnavailable", ServiceUnavailableError, "Service unavailable")
		dsl.HTTP(func() {
			dsl.GET("/readyz")
			dsl.Response(dsl.StatusOK, func() { dsl.ContentType("text/plain") })
			dsl.Response("ServiceUnavailable", dsl.StatusServiceUnavailable)
		})
	})

	dsl.Method("get-registration-form", func() {
		dsl.Description("Read an event's registration form live from Cvent: the approved tickets " +
			"that are open and free, and the event's questions. Nothing is cached. The form does not " +
			"say which questions are required or when they apply: Cvent's API does not expose those " +
			"rules, so the form does not reproduce every Cvent form rule.")
		dsl.Security(JWTAuth)
		dsl.Payload(func() {
			dsl.Token("bearer_token", dsl.String, "JWT token issued by Heimdall", func() {
				dsl.Example("eyJhbGci...")
			})
			dsl.Attribute("event_uid", dsl.String, "LFX event UID", func() {
				dsl.MinLength(1)
				dsl.Example("7cad5a8d-19d0-41a4-81a6-043453daf9ee")
			})
			dsl.Required("event_uid")
		})
		dsl.Result(RegistrationForm)
		dsl.Error("Unauthorized", UnauthorizedError, "Missing or invalid token")
		dsl.Error("NotFound", NotFoundError, "Native registration is off, or the event is not configured or enabled for it")
		dsl.Error("RegistrationUnavailable", RegistrationUnavailableError, "The event cannot be registered for natively right now")
		dsl.Error("RateLimited", RateLimitedError, "Too many form reads by this caller; retry after the given delay")
		dsl.Error("UpstreamUnavailable", UpstreamUnavailableError, "Cvent could not be read; retry later")
		dsl.Error("InternalServerError", InternalServerError, "Unexpected error")
		dsl.HTTP(func() {
			dsl.GET("/events/{event_uid}/registration-form")
			dsl.Header("bearer_token:Authorization")
			dsl.Response(dsl.StatusOK)
			dsl.Response("Unauthorized", dsl.StatusUnauthorized)
			dsl.Response("NotFound", dsl.StatusNotFound)
			dsl.Response("RegistrationUnavailable", dsl.StatusConflict)
			dsl.Response("RateLimited", dsl.StatusTooManyRequests, func() {
				dsl.Header("retry_after:Retry-After")
			})
			dsl.Response("UpstreamUnavailable", dsl.StatusServiceUnavailable)
			dsl.Response("InternalServerError", dsl.StatusInternalServerError)
		})
	})
})

// RegistrationForm is an event's live registration form.
var RegistrationForm = dsl.Type("RegistrationForm", func() {
	dsl.Description("An event's registration form, read from Cvent when requested.")
	dsl.Attribute("event_uid", dsl.String, "LFX event UID")
	dsl.Attribute("form_revision", dsl.String, "Opaque revision of the questions and choices. "+
		"Send it back on submit; a different current revision means the form changed and must be reloaded.")
	dsl.Attribute("tickets", dsl.ArrayOf(FormTicket), "Approved tickets that Cvent currently shows open and free")
	dsl.Attribute("questions", dsl.ArrayOf(FormQuestion), "The event's questions, in the order Cvent returned them. "+
		"Requiredness, applicability and display order are not known and are not implied.")
	dsl.Required("event_uid", "form_revision", "tickets", "questions")
})

// FormTicket is a ticket offered on the form.
var FormTicket = dsl.Type("FormTicket", func() {
	dsl.Attribute("registration_type_id", dsl.String, "Cvent registration type ID")
	dsl.Attribute("admission_item_id", dsl.String, "Cvent admission item ID")
	dsl.Attribute("name", dsl.String, "Registration type name")
	dsl.Attribute("fee", TicketFee, "Current fee")
	dsl.Required("registration_type_id", "admission_item_id", "name", "fee")
})

// TicketFee is a fee in integer minor units.
var TicketFee = dsl.Type("TicketFee", func() {
	dsl.Attribute("amount_minor", dsl.Int64, "Amount in minor units of the currency", func() { dsl.Example(0) })
	dsl.Attribute("currency", dsl.String, "ISO 4217 currency code", func() { dsl.Example("USD") })
	dsl.Required("amount_minor", "currency")
})

// FormQuestion is a question as Cvent returned it.
var FormQuestion = dsl.Type("FormQuestion", func() {
	dsl.Attribute("id", dsl.String, "Cvent question ID")
	dsl.Attribute("text", dsl.String, "Question text")
	dsl.Attribute("type", dsl.String, "Cvent question type", func() {
		dsl.Enum("OpenEndedTextOneLine", "SingleChoice", "MultiChoice")
	})
	dsl.Attribute("code", dsl.String, "Question code, only when Cvent has one. Not a rule source.")
	dsl.Attribute("tag", dsl.String, "Question tag, only when Cvent has one. Not a source of requiredness or applicability.")
	dsl.Attribute("choices", dsl.ArrayOf(FormChoice), "Available choices; empty for text questions. "+
		"Answer a choice question with the choice text.")
	dsl.Required("id", "text", "type", "choices")
})

// FormChoice is one choice of a choice question.
var FormChoice = dsl.Type("FormChoice", func() {
	dsl.Attribute("id", dsl.String, "Choice ID, only when Cvent has one (the Other choice has none)")
	dsl.Attribute("text", dsl.String, "Choice text, which is also the answer value")
	dsl.Required("text")
})

// ServiceUnavailableError is the DSL type for a service unavailable error.
var ServiceUnavailableError = dsl.Type("ServiceUnavailableError", func() {
	dsl.Attribute("code", dsl.String, "HTTP status code", func() { dsl.Example("503") })
	dsl.Attribute("message", dsl.String, "Error message", func() { dsl.Example("The service is unavailable.") })
	dsl.Required("code", "message")
})

// UnauthorizedError is returned for a missing or invalid token.
var UnauthorizedError = dsl.Type("UnauthorizedError", func() {
	dsl.Attribute("code", dsl.String, "Machine-readable error code", func() { dsl.Example("unauthorized") })
	dsl.Attribute("message", dsl.String, "Error message", func() { dsl.Example("Authentication is required.") })
	dsl.Required("code", "message")
})

// NotFoundError is returned when an event is not open to native registration
// by configuration. It does not say which setting is off.
var NotFoundError = dsl.Type("NotFoundError", func() {
	dsl.Attribute("code", dsl.String, "Machine-readable error code", func() { dsl.Example("not_found") })
	dsl.Attribute("message", dsl.String, "Error message", func() {
		dsl.Example("The event does not offer native registration.")
	})
	dsl.Required("code", "message")
})

// RegistrationUnavailableError is returned when current Cvent data does not
// allow native registration. The client offers the fallback, if any.
var RegistrationUnavailableError = dsl.Type("RegistrationUnavailableError", func() {
	dsl.Attribute("code", dsl.String, "Machine-readable error code", func() { dsl.Example("registration_unavailable") })
	dsl.Attribute("message", dsl.String, "Error message", func() {
		dsl.Example("Native registration is not available for this event.")
	})
	dsl.Attribute("reason", dsl.String, "Why native registration is unavailable", func() {
		dsl.Enum("event_closed", "unsupported_question", "no_eligible_ticket")
	})
	dsl.Attribute("fallback_url", dsl.String, "Operator-configured Cvent registration page, when one is configured", func() {
		dsl.Format(dsl.FormatURI)
		dsl.Example("https://cvent.me/example")
	})
	dsl.Required("code", "message", "reason")
})

// RateLimitedError is returned when one caller reads forms too often. Each
// read reaches Cvent, whose request budget is shared account-wide.
var RateLimitedError = dsl.Type("RateLimitedError", func() {
	dsl.Attribute("code", dsl.String, "Machine-readable error code", func() { dsl.Example("rate_limited") })
	dsl.Attribute("message", dsl.String, "Error message", func() {
		dsl.Example("Too many requests. Try again later.")
	})
	dsl.Attribute("retry_after", dsl.Int, "Seconds to wait before retrying", func() { dsl.Example(6) })
	dsl.Required("code", "message", "retry_after")
})

// UpstreamUnavailableError is returned when Cvent could not be read
// completely. The client retries; no stale or partial form is served.
var UpstreamUnavailableError = dsl.Type("UpstreamUnavailableError", func() {
	dsl.Attribute("code", dsl.String, "Machine-readable error code", func() { dsl.Example("upstream_unavailable") })
	dsl.Attribute("message", dsl.String, "Error message", func() {
		dsl.Example("Registration data is temporarily unavailable. Try again.")
	})
	dsl.Required("code", "message")
})

// InternalServerError is returned for unexpected errors.
var InternalServerError = dsl.Type("InternalServerError", func() {
	dsl.Attribute("code", dsl.String, "Machine-readable error code", func() { dsl.Example("internal_error") })
	dsl.Attribute("message", dsl.String, "Error message", func() { dsl.Example("An unexpected error occurred.") })
	dsl.Required("code", "message")
})
