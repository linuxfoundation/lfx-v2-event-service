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
			"that are open and free, and the questions the form asks. Nothing is cached. Cvent's API does not " +
			"say which questions are required or when they apply: questions are marked required from " +
			"LFX's per-event configuration, and the form does not reproduce Cvent's conditional rules.")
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

	dsl.Method("create-registration", func() {
		dsl.Description("Register the signed-in user for an approved, free ticket. Identity comes from the " +
			"token. The answers are sent to Cvent once, synchronously, and are never stored. Replaying the " +
			"same Idempotency-Key returns the recorded attempt without contacting Cvent again. A recorded " +
			"attempt is not a confirmed registration: 202 means the outcome is still being established.")
		dsl.Security(JWTAuth)
		dsl.Payload(func() {
			dsl.Token("bearer_token", dsl.String, "JWT token issued by Heimdall", func() {
				dsl.Example("eyJhbGci...")
			})
			dsl.Attribute("idempotency_key", dsl.String, "Caller-generated key for this submission. "+
				"Reuse it to recover a lost response; use a new one for a new submission.", func() {
				dsl.MinLength(1)
				dsl.MaxLength(255)
				dsl.Example("5f1c2a3e-8d4b-4c6e-9f0a-1b2c3d4e5f60")
			})
			dsl.Attribute("event_uid", dsl.String, "LFX event UID", func() {
				dsl.MinLength(1)
				dsl.Example("7cad5a8d-19d0-41a4-81a6-043453daf9ee")
			})
			dsl.Attribute("registration_type_id", dsl.String, "Registration type ID of the chosen ticket", func() {
				dsl.MinLength(1)
			})
			dsl.Attribute("admission_item_id", dsl.String, "Admission item ID of the chosen ticket", func() {
				dsl.MinLength(1)
			})
			dsl.Attribute("form_revision", dsl.String, "form_revision of the form the answers were given on", func() {
				dsl.MinLength(1)
			})
			dsl.Attribute("answers", dsl.ArrayOf(RegistrationAnswer), "Answers; a question may be left out. "+
				"They are sent to Cvent and never stored or logged.", func() {
				dsl.MaxLength(200)
			})
			dsl.Attribute("attribution", dsl.MapOf(dsl.String, dsl.String), "Marketing attribution from the "+
				"registration link: utm_* keys, ref and ad click IDs. Other keys are ignored; what is kept is "+
				"compacted into Cvent's referenceId.", func() {
				dsl.MaxLength(20)
				dsl.Key(func() { dsl.MaxLength(40) })
				dsl.Elem(func() { dsl.MaxLength(200) })
			})
			dsl.Attribute("discount_code", dsl.String, "A discount code the person entered. Only when discount "+
				"codes are on, and only a code that brings a paid ticket to zero is registered for here; one "+
				"that does not apply is 400 invalid_request, and one that leaves a price above zero is "+
				"409 registration_unavailable (check it first with the discount check). Never stored in "+
				"the clear, logged or sent to analytics.", func() {
				dsl.MaxLength(64)
			})
			dsl.Attribute("contact", ContactDetails, "The contact details the person confirmed or edited, "+
				"starting from the form's contact. first_name and last_name are required; a value Cvent would "+
				"refuse gets 400 invalid_request naming the field. Used to create the person's Cvent contact "+
				"when they have none; if Cvent still refuses the company, title or address, the contact is "+
				"created with the names only. When they already have one, the values they changed from the "+
				"form's contact are written to it, the work address whole if any part of it changed, and a "+
				"first or last name it lacks is filled in; a cleared value is not cleared in Cvent, and a failed "+
				"update does not stop the registration unless the contact lacks a name. Without it, the contact is "+
				"filled from their LFX profile and an existing one is used as it is. Never stored or logged.")
			dsl.Required("idempotency_key", "event_uid", "registration_type_id", "admission_item_id",
				"form_revision", "answers")
		})
		dsl.Result(RegistrationAttempt)
		dsl.Error("BadRequest", BadRequestError, "The request is malformed or does not match the current form")
		dsl.Error("Unauthorized", UnauthorizedError, "Missing or invalid token")
		dsl.Error("Forbidden", ForbiddenError, "The ticket is not offered to this user, the user has no email, "+
			"or the session impersonates the user (impersonation_not_allowed)")
		dsl.Error("NotFound", NotFoundError, "Native registration is off, or the event is not configured or enabled for it")
		dsl.Error("Conflict", ConflictError, "The form changed, the event or ticket cannot be registered for "+
			"natively right now, or the Idempotency-Key was used for a different request")
		dsl.Error("RegistrationRejected", RegistrationRejectedError, "The recorded attempt was rejected; "+
			"no registration was created")
		dsl.Error("RateLimited", RateLimitedError, "Too many submissions by this caller; retry after the given delay")
		dsl.Error("UpstreamUnavailable", UpstreamUnavailableError, "Cvent or the attempt store is unavailable; "+
			"retry with the same Idempotency-Key")
		dsl.Error("InternalServerError", InternalServerError, "Unexpected error")
		dsl.HTTP(func() {
			dsl.POST("/events/{event_uid}/registrations")
			dsl.Header("bearer_token:Authorization")
			dsl.Header("idempotency_key:Idempotency-Key")
			dsl.Body(func() {
				dsl.Attribute("registration_type_id")
				dsl.Attribute("admission_item_id")
				dsl.Attribute("form_revision")
				dsl.Attribute("answers")
				dsl.Attribute("attribution")
				dsl.Attribute("discount_code")
				dsl.Attribute("contact")
				dsl.Required("registration_type_id", "admission_item_id", "form_revision", "answers")
			})
			dsl.Response(dsl.StatusOK, func() {
				dsl.Description("A confirmed registration, with its confirmation number")
				dsl.Tag("status", "confirmed")
				// A tag is left out of the body unless the body lists it.
				dsl.Body(func() {
					dsl.Attribute("registration_uid")
					dsl.Attribute("status")
					dsl.Attribute("error_code")
					dsl.Attribute("next_action")
					dsl.Attribute("fallback_url")
					dsl.Attribute("confirmation_number")
					dsl.Required("registration_uid", "status", "next_action")
					dsl.Example("Confirmed", map[string]any{
						"registration_uid":    "0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b",
						"status":              "confirmed",
						"next_action":         "none",
						"confirmation_number": "R8XKQ2M4P7N",
					})
				})
			})
			dsl.Response(dsl.StatusAccepted, func() {
				dsl.Description("The attempt is recorded; its outcome is pending, uncertain or needs attention")
			})
			dsl.Response("BadRequest", dsl.StatusBadRequest)
			dsl.Response("Unauthorized", dsl.StatusUnauthorized)
			dsl.Response("Forbidden", dsl.StatusForbidden)
			dsl.Response("NotFound", dsl.StatusNotFound)
			dsl.Response("Conflict", dsl.StatusConflict)
			dsl.Response("RegistrationRejected", dsl.StatusUnprocessableEntity)
			dsl.Response("RateLimited", dsl.StatusTooManyRequests, func() {
				dsl.Header("retry_after:Retry-After")
			})
			dsl.Response("UpstreamUnavailable", dsl.StatusServiceUnavailable)
			dsl.Response("InternalServerError", dsl.StatusInternalServerError)
		})
	})

	dsl.Method("create-registration-on-behalf", func() {
		dsl.Description("Register someone else, named by email, for an approved, free ticket. The caller enters " +
			"the attendee's details and answers for them. The registration is the attendee's: it is theirs in My " +
			"Events, they get the confirmation email and only they can read, edit or cancel it. The attempt records " +
			"who made it, and that caller may read its status. The confirmation number is never returned here.")
		dsl.Security(JWTAuth)
		dsl.Payload(func() {
			dsl.Token("bearer_token", dsl.String, "JWT token issued by Heimdall", func() {
				dsl.Example("eyJhbGci...")
			})
			dsl.Attribute("idempotency_key", dsl.String, "Caller-generated key for this submission. "+
				"Reuse it to recover a lost response; use a new one for a new submission.", func() {
				dsl.MinLength(1)
				dsl.MaxLength(255)
				dsl.Example("5f1c2a3e-8d4b-4c6e-9f0a-1b2c3d4e5f60")
			})
			dsl.Attribute("event_uid", dsl.String, "LFX event UID", func() {
				dsl.MinLength(1)
				dsl.Example("7cad5a8d-19d0-41a4-81a6-043453daf9ee")
			})
			dsl.Attribute("attendee_email", dsl.String, "The attendee's email: the verified primary or a linked "+
				"address of their LFX account. Never stored or logged.", func() {
				dsl.Format(dsl.FormatEmail)
				dsl.MaxLength(254)
				dsl.Example("jane.doe@example.com")
			})
			dsl.Attribute("registration_type_id", dsl.String, "Registration type ID of the chosen ticket", func() {
				dsl.MinLength(1)
			})
			dsl.Attribute("admission_item_id", dsl.String, "Admission item ID of the chosen ticket", func() {
				dsl.MinLength(1)
			})
			dsl.Attribute("form_revision", dsl.String, "form_revision of the form the answers were given on", func() {
				dsl.MinLength(1)
			})
			dsl.Attribute("answers", dsl.ArrayOf(RegistrationAnswer), "The attendee's answers and consents, "+
				"given by the caller. They are sent to Cvent and never stored or logged.", func() {
				dsl.MaxLength(200)
			})
			dsl.Attribute("attribution", dsl.MapOf(dsl.String, dsl.String), "As on create", func() {
				dsl.MaxLength(20)
				dsl.Key(func() { dsl.MaxLength(40) })
				dsl.Elem(func() { dsl.MaxLength(200) })
			})
			dsl.Attribute("discount_code", dsl.String, "As on create", func() {
				dsl.MaxLength(64)
			})
			dsl.Attribute("contact", ContactDetails, "The attendee's details, as the caller entered them; "+
				"first_name and last_name are required. Used to create the attendee's Cvent contact when they "+
				"have none. A contact they already have is not changed, except to fill a missing name. The form's "+
				"contact is the caller's own and must not be sent here. Never stored or logged.")
			dsl.Required("idempotency_key", "event_uid", "attendee_email", "registration_type_id",
				"admission_item_id", "form_revision", "answers", "contact")
		})
		dsl.Result(RegistrationAttempt)
		dsl.Error("BadRequest", BadRequestError, "The request is malformed, does not match the current form or "+
			"names the caller's own email")
		dsl.Error("Unauthorized", UnauthorizedError, "Missing or invalid token")
		dsl.Error("Forbidden", ForbiddenError, "The caller may not register other people (not_allowed), the ticket "+
			"is not offered, or the session impersonates the user (impersonation_not_allowed)")
		dsl.Error("NotFound", NotFoundError, "No LFX account holds the email (attendee_not_found), or the event "+
			"does not offer native registration (not_found)")
		dsl.Error("Conflict", ConflictError, "The attendee is already registered (already_registered), cannot be "+
			"registered here (registration_unavailable), the form changed, or the Idempotency-Key was used for a "+
			"different request")
		dsl.Error("RegistrationRejected", RegistrationRejectedError, "The recorded attempt was rejected for a "+
			"passing reason; no registration was created")
		dsl.Error("RateLimited", RateLimitedError, "Too many requests by this caller; retry after the given delay")
		dsl.Error("UpstreamUnavailable", UpstreamUnavailableError, "Cvent, the auth service or the attempt store "+
			"is unavailable; retry with the same Idempotency-Key")
		dsl.Error("InternalServerError", InternalServerError, "Unexpected error")
		dsl.HTTP(func() {
			dsl.POST("/events/{event_uid}/registrations/on-behalf")
			dsl.Header("bearer_token:Authorization")
			dsl.Header("idempotency_key:Idempotency-Key")
			dsl.Body(func() {
				dsl.Attribute("attendee_email")
				dsl.Attribute("registration_type_id")
				dsl.Attribute("admission_item_id")
				dsl.Attribute("form_revision")
				dsl.Attribute("answers")
				dsl.Attribute("attribution")
				dsl.Attribute("discount_code")
				dsl.Attribute("contact")
				dsl.Required("attendee_email", "registration_type_id", "admission_item_id", "form_revision",
					"answers", "contact")
			})
			dsl.Response(dsl.StatusOK, func() {
				dsl.Description("The attendee is registered")
				dsl.Tag("status", "confirmed")
				dsl.Body(func() {
					dsl.Attribute("registration_uid")
					dsl.Attribute("status")
					dsl.Attribute("next_action")
					dsl.Required("registration_uid", "status", "next_action")
					dsl.Example("Confirmed", map[string]any{
						"registration_uid": "0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b",
						"status":           "confirmed",
						"next_action":      "none",
					})
				})
			})
			dsl.Response(dsl.StatusAccepted, func() {
				dsl.Description("The attempt is recorded; its outcome is pending, uncertain or needs attention")
				// Listed, so the contract never offers the confirmation number.
				dsl.Body(func() {
					dsl.Attribute("registration_uid")
					dsl.Attribute("status")
					dsl.Attribute("error_code")
					dsl.Attribute("next_action")
					dsl.Attribute("fallback_url")
					dsl.Required("registration_uid", "status", "next_action")
					dsl.Example("Awaiting confirmation", map[string]any{
						"registration_uid": "0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b",
						"status":           "awaiting_confirmation",
						"next_action":      "check_status",
					})
				})
			})
			dsl.Response("BadRequest", dsl.StatusBadRequest)
			dsl.Response("Unauthorized", dsl.StatusUnauthorized)
			dsl.Response("Forbidden", dsl.StatusForbidden)
			dsl.Response("NotFound", dsl.StatusNotFound)
			dsl.Response("Conflict", dsl.StatusConflict)
			dsl.Response("RegistrationRejected", dsl.StatusUnprocessableEntity)
			dsl.Response("RateLimited", dsl.StatusTooManyRequests, func() {
				dsl.Header("retry_after:Retry-After")
			})
			dsl.Response("UpstreamUnavailable", dsl.StatusServiceUnavailable)
			dsl.Response("InternalServerError", dsl.StatusInternalServerError)
		})
	})

	dsl.Method("check-registration-discount", func() {
		dsl.Description("Check a discount code against a ticket before submitting: whether it applies and what " +
			"the price is before and after it. Only when discount codes are on (REGISTRATION_DISCOUNTS_ENABLED); " +
			"404 otherwise. The code travels in the body, never the URL. A code that brings the price to zero is " +
			"registered for here (route native); one that leaves a price above zero is bought on Cvent (route " +
			"cvent, with fallback_url and the code to enter there). Nothing is written.")
		dsl.Security(JWTAuth)
		dsl.Payload(func() {
			dsl.Token("bearer_token", dsl.String, "JWT token issued by Heimdall", func() {
				dsl.Example("eyJhbGci...")
			})
			dsl.Attribute("event_uid", dsl.String, "LFX event UID", func() {
				dsl.MinLength(1)
				dsl.Example("7cad5a8d-19d0-41a4-81a6-043453daf9ee")
			})
			dsl.Attribute("registration_type_id", dsl.String, "Registration type ID of the chosen ticket", func() {
				dsl.MinLength(1)
			})
			dsl.Attribute("admission_item_id", dsl.String, "Admission item ID of the chosen ticket", func() {
				dsl.MinLength(1)
			})
			dsl.Attribute("discount_code", dsl.String, "The code the person entered, typed or from ?code=", func() {
				dsl.MinLength(1)
				dsl.MaxLength(64)
			})
			dsl.Required("event_uid", "registration_type_id", "admission_item_id", "discount_code")
		})
		dsl.Result(DiscountCheckResult)
		dsl.Error("BadRequest", BadRequestError, "The code is malformed")
		dsl.Error("Unauthorized", UnauthorizedError, "Missing or invalid token")
		dsl.Error("Forbidden", ForbiddenError, "The ticket is not offered to this user, or the session impersonates the user")
		dsl.Error("NotFound", NotFoundError, "Discount codes or native registration are off, or the event is not configured or enabled for it")
		dsl.Error("Conflict", ConflictError, "The event or ticket cannot be registered for natively right now")
		dsl.Error("RateLimited", RateLimitedError, "Too many checks by this caller; retry after the given delay")
		dsl.Error("UpstreamUnavailable", UpstreamUnavailableError, "Cvent could not be read; retry later")
		dsl.Error("InternalServerError", InternalServerError, "Unexpected error")
		dsl.HTTP(func() {
			dsl.POST("/events/{event_uid}/registration-discount-check")
			dsl.Header("bearer_token:Authorization")
			dsl.Body(func() {
				dsl.Attribute("registration_type_id")
				dsl.Attribute("admission_item_id")
				dsl.Attribute("discount_code")
				dsl.Required("registration_type_id", "admission_item_id", "discount_code")
			})
			dsl.Response(dsl.StatusOK)
			dsl.Response("BadRequest", dsl.StatusBadRequest)
			dsl.Response("Unauthorized", dsl.StatusUnauthorized)
			dsl.Response("Forbidden", dsl.StatusForbidden)
			dsl.Response("NotFound", dsl.StatusNotFound)
			dsl.Response("Conflict", dsl.StatusConflict)
			dsl.Response("RateLimited", dsl.StatusTooManyRequests, func() {
				dsl.Header("retry_after:Retry-After")
			})
			dsl.Response("UpstreamUnavailable", dsl.StatusServiceUnavailable)
			dsl.Response("InternalServerError", dsl.StatusInternalServerError)
		})
	})

	dsl.Method("get-registration-status", func() {
		dsl.Description("Read the answer-free status of the signed-in user's registration attempt. Only " +
			"the person who submitted it may read it. The confirmation number is included only once the " +
			"registration is confirmed. Status is read from the service's own records, not from Cvent, so " +
			"it can be polled; it keeps working after the event is switched off.")
		dsl.Security(JWTAuth)
		dsl.Payload(func() {
			dsl.Token("bearer_token", dsl.String, "JWT token issued by Heimdall", func() {
				dsl.Example("eyJhbGci...")
			})
			dsl.Attribute("registration_uid", dsl.String, "Registration attempt UID", func() {
				dsl.Format(dsl.FormatUUID)
				dsl.Example("0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b")
			})
			dsl.Required("registration_uid")
		})
		dsl.Result(RegistrationStatus)
		dsl.Error("BadRequest", BadRequestError, "The registration UID is malformed")
		dsl.Error("Unauthorized", UnauthorizedError, "Missing or invalid token")
		dsl.Error("Forbidden", ForbiddenError, "The registration belongs to someone else, or the session "+
			"impersonates the user (impersonation_not_allowed)")
		dsl.Error("NotFound", NotFoundError, "No such registration, or native registration is off")
		dsl.Error("UpstreamUnavailable", UpstreamUnavailableError, "The attempt store is unavailable; retry")
		dsl.Error("InternalServerError", InternalServerError, "Unexpected error")
		dsl.HTTP(func() {
			dsl.GET("/registrations/{registration_uid}/status")
			dsl.Header("bearer_token:Authorization")
			dsl.Response(dsl.StatusOK)
			dsl.Response("BadRequest", dsl.StatusBadRequest)
			dsl.Response("Unauthorized", dsl.StatusUnauthorized)
			dsl.Response("Forbidden", dsl.StatusForbidden)
			dsl.Response("NotFound", dsl.StatusNotFound)
			dsl.Response("UpstreamUnavailable", dsl.StatusServiceUnavailable)
			dsl.Response("InternalServerError", dsl.StatusInternalServerError)
		})
	})

	dsl.Method("cancel-registration", func() {
		dsl.Description("Cancel the signed-in user's confirmed registration (#14). Only its owner may " +
			"cancel it, and not while impersonated. Cvent is read first, so a cancellation is never sent " +
			"again without looking. Cvent sends whatever cancellation email the event is set up to send. " +
			"Cvent shows a cancellation seconds after accepting it, so one it accepts is read back within " +
			"the request, for up to about 12 seconds, and usually answered 200 cancelled. One Cvent has not " +
			"shown by then is answered 202, still confirmed with next_action check_status, and read back " +
			"within minutes; poll the status. 200 means it is cancelled, which releases the reservation. Cancelling a cancelled " +
			"registration answers 200 again. Only registrations made here are cancelled here; one made " +
			"in Cvent may have been paid for and is cancelled there (cancel_in_cvent).")
		dsl.Security(JWTAuth)
		dsl.Payload(func() {
			dsl.Token("bearer_token", dsl.String, "JWT token issued by Heimdall", func() {
				dsl.Example("eyJhbGci...")
			})
			dsl.Attribute("registration_uid", dsl.String, "Registration attempt UID", func() {
				dsl.Format(dsl.FormatUUID)
				dsl.Example("0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b")
			})
			dsl.Required("registration_uid")
		})
		dsl.Result(RegistrationStatus)
		dsl.Error("BadRequest", BadRequestError, "The registration UID is malformed")
		dsl.Error("Unauthorized", UnauthorizedError, "Missing or invalid token")
		dsl.Error("Forbidden", ForbiddenError, "The registration belongs to someone else, or the session "+
			"impersonates the user (impersonation_not_allowed)")
		dsl.Error("NotFound", NotFoundError, "No such registration, or cancellation is off")
		dsl.Error("Conflict", ConflictError, "The registration is not confirmed (not_cancellable), is "+
			"cancelled in Cvent (cancel_in_cvent, with fallback_url when one is configured), or an edit of its "+
			"answers is in flight or may still reach Cvent (edit_in_progress; retry later)")
		dsl.Error("RateLimited", RateLimitedError, "Too many cancellations by this caller; retry after the given delay")
		dsl.Error("UpstreamUnavailable", UpstreamUnavailableError, "Cvent or the attempt store is unavailable, "+
			"or Cvent did not confirm the cancellation; read the status, then retry")
		dsl.Error("InternalServerError", InternalServerError, "Unexpected error")
		dsl.HTTP(func() {
			dsl.DELETE("/registrations/{registration_uid}")
			dsl.Header("bearer_token:Authorization")
			dsl.Response(dsl.StatusOK, func() {
				dsl.Description("The registration is cancelled")
				dsl.Tag("status", "cancelled")
				dsl.Body(func() {
					dsl.Attribute("registration_uid")
					dsl.Attribute("event_uid")
					dsl.Attribute("status")
					dsl.Attribute("next_action")
					dsl.Required("registration_uid", "event_uid", "status", "next_action")
					dsl.Example("Cancelled", map[string]any{
						"registration_uid": "0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b",
						"event_uid":        "7cad5a8d-19d0-41a4-81a6-043453daf9ee",
						"status":           "cancelled",
						"next_action":      "none",
					})
				})
			})
			dsl.Response(dsl.StatusAccepted, func() {
				dsl.Description("Cvent accepted the cancellation but did not show it within the request; it is read back, poll the status")
			})
			dsl.Response("BadRequest", dsl.StatusBadRequest)
			dsl.Response("Unauthorized", dsl.StatusUnauthorized)
			dsl.Response("Forbidden", dsl.StatusForbidden)
			dsl.Response("NotFound", dsl.StatusNotFound)
			dsl.Response("Conflict", dsl.StatusConflict)
			dsl.Response("RateLimited", dsl.StatusTooManyRequests, func() {
				dsl.Header("retry_after:Retry-After")
			})
			dsl.Response("UpstreamUnavailable", dsl.StatusServiceUnavailable)
			dsl.Response("InternalServerError", dsl.StatusInternalServerError)
		})
	})

	dsl.Method("get-registration-edit-form", func() {
		dsl.Description("Read the edit form of the signed-in user's confirmed registration (#14): the event's " +
			"questions, read live from Cvent, and the current answers of the questions LFX lets the form " +
			"show back. Every other question is treated as sensitive, such as an accessibility, diversity or " +
			"allergy question: its answer is never read back, and it is listed in hidden_answers. Only its " +
			"owner may read it, and not while impersonated. Only a registration made here, for an event open " +
			"for native registration, is edited here.")
		dsl.Security(JWTAuth)
		dsl.Payload(func() {
			dsl.Token("bearer_token", dsl.String, "JWT token issued by Heimdall", func() {
				dsl.Example("eyJhbGci...")
			})
			dsl.Attribute("registration_uid", dsl.String, "Registration attempt UID", func() {
				dsl.Format(dsl.FormatUUID)
				dsl.Example("0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b")
			})
			dsl.Required("registration_uid")
		})
		dsl.Result(RegistrationEditForm)
		dsl.Error("BadRequest", BadRequestError, "The registration UID is malformed")
		dsl.Error("Unauthorized", UnauthorizedError, "Missing or invalid token")
		dsl.Error("Forbidden", ForbiddenError, "The registration belongs to someone else, or the session "+
			"impersonates the user (impersonation_not_allowed)")
		dsl.Error("NotFound", NotFoundError, "No such registration, or editing is off")
		dsl.Error("Conflict", ConflictError, "The registration is not confirmed, is being cancelled or is no "+
			"longer the person's in Cvent (not_editable), or is edited in Cvent (edit_in_cvent, with "+
			"fallback_url when one is configured)")
		dsl.Error("RateLimited", RateLimitedError, "Too many form reads by this caller; retry after the given delay")
		dsl.Error("UpstreamUnavailable", UpstreamUnavailableError, "Cvent or the attempt store is unavailable, "+
			"or Cvent could not show the registration as the person's; retry later")
		dsl.Error("InternalServerError", InternalServerError, "Unexpected error")
		dsl.HTTP(func() {
			dsl.GET("/registrations/{registration_uid}/form")
			dsl.Header("bearer_token:Authorization")
			dsl.Response(dsl.StatusOK)
			dsl.Response("BadRequest", dsl.StatusBadRequest)
			dsl.Response("Unauthorized", dsl.StatusUnauthorized)
			dsl.Response("Forbidden", dsl.StatusForbidden)
			dsl.Response("NotFound", dsl.StatusNotFound)
			dsl.Response("Conflict", dsl.StatusConflict)
			dsl.Response("RateLimited", dsl.StatusTooManyRequests, func() {
				dsl.Header("retry_after:Retry-After")
			})
			dsl.Response("UpstreamUnavailable", dsl.StatusServiceUnavailable)
			dsl.Response("InternalServerError", dsl.StatusInternalServerError)
		})
	})

	dsl.Method("edit-registration", func() {
		dsl.Description("Change the answers of the signed-in user's confirmed registration (#14). Only the " +
			"answers sent change: a question left out keeps its answer, including a hidden one, and one sent " +
			"with no values is cleared, unless it is required. The answers are checked against the current " +
			"form, as on submit. Cvent is read first, so the registration is still the person's. The answers " +
			"are sent to Cvent once and never stored or logged; Cvent sends whatever email the event is set " +
			"up to send for a change. 200 means Cvent shows the new answers. Cvent shows a change seconds " +
			"after accepting it: one it does not show within about 12 seconds gets 503 edit_unconfirmed, and " +
			"sending the same edit again is safe. Only its owner may edit it, and not while impersonated.")
		dsl.Security(JWTAuth)
		dsl.Payload(func() {
			dsl.Token("bearer_token", dsl.String, "JWT token issued by Heimdall", func() {
				dsl.Example("eyJhbGci...")
			})
			dsl.Attribute("registration_uid", dsl.String, "Registration attempt UID", func() {
				dsl.Format(dsl.FormatUUID)
				dsl.Example("0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b")
			})
			dsl.Attribute("form_revision", dsl.String, "form_revision of the edit form the answers were given on", func() {
				dsl.MinLength(1)
			})
			dsl.Attribute("answers", dsl.ArrayOf(EditAnswer), "The answers to change, at least one. They are "+
				"sent to Cvent and never stored or logged.", func() {
				dsl.MinLength(1)
				dsl.MaxLength(200)
			})
			dsl.Required("registration_uid", "form_revision", "answers")
		})
		dsl.Result(RegistrationStatus)
		dsl.Error("BadRequest", BadRequestError, "The request is malformed or does not match the current form")
		dsl.Error("Unauthorized", UnauthorizedError, "Missing or invalid token")
		dsl.Error("Forbidden", ForbiddenError, "The registration belongs to someone else, or the session "+
			"impersonates the user (impersonation_not_allowed)")
		dsl.Error("NotFound", NotFoundError, "No such registration, or editing is off")
		dsl.Error("Conflict", ConflictError, "The form changed (form_changed), the registration is not "+
			"confirmed, is being cancelled or is no longer the person's in Cvent (not_editable), it is edited "+
			"in Cvent (edit_in_cvent, with fallback_url when one is configured), or another edit of it is in "+
			"flight (edit_in_progress; retry once it ends)")
		dsl.Error("RateLimited", RateLimitedError, "Too many submissions by this caller; retry after the given delay")
		dsl.Error("UpstreamUnavailable", UpstreamUnavailableError, "Cvent or the attempt store is unavailable, "+
			"Cvent could not show the registration as the person's, or Cvent did not show the edit in time "+
			"(edit_unconfirmed); retry")
		dsl.Error("InternalServerError", InternalServerError, "Unexpected error")
		dsl.HTTP(func() {
			dsl.PUT("/registrations/{registration_uid}")
			dsl.Header("bearer_token:Authorization")
			dsl.Body(func() {
				dsl.Attribute("form_revision")
				dsl.Attribute("answers")
				dsl.Required("form_revision", "answers")
			})
			dsl.Response(dsl.StatusOK, func() {
				dsl.Description("Cvent shows the new answers")
				dsl.Body(func() {
					dsl.Attribute("registration_uid")
					dsl.Attribute("event_uid")
					dsl.Attribute("status")
					dsl.Attribute("next_action")
					dsl.Required("registration_uid", "event_uid", "status", "next_action")
					dsl.Example("Edited", map[string]any{
						"registration_uid": "0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b",
						"event_uid":        "7cad5a8d-19d0-41a4-81a6-043453daf9ee",
						"status":           "confirmed",
						"next_action":      "none",
					})
				})
			})
			dsl.Response("BadRequest", dsl.StatusBadRequest)
			dsl.Response("Unauthorized", dsl.StatusUnauthorized)
			dsl.Response("Forbidden", dsl.StatusForbidden)
			dsl.Response("NotFound", dsl.StatusNotFound)
			dsl.Response("Conflict", dsl.StatusConflict)
			dsl.Response("RateLimited", dsl.StatusTooManyRequests, func() {
				dsl.Header("retry_after:Retry-After")
			})
			dsl.Response("UpstreamUnavailable", dsl.StatusServiceUnavailable)
			dsl.Response("InternalServerError", dsl.StatusInternalServerError)
		})
	})

	dsl.Method("get-my-registration", func() {
		dsl.Description("Read the signed-in user's accepted Cvent registration for an event, for My Events " +
			"and the wallet pass: confirmation number, ticket and status, with the event's details. It is " +
			"read from Cvent, so it also finds a registration made on Cvent's own site. The person is matched " +
			"by their LFID on the contact's sourceId first, then by the email in their token, which Heimdall " +
			"includes only once the identity provider verified it; a token without an email matches by LFID " +
			"only. Contacts are checked newest first, at most 5. Only an " +
			"Accepted registration with a confirmation number is returned; anything else is not found, including a registration made here whose discount code is not settled (" +
			"Cvent may show it Accepted at full price before the discount and its refund are done), even " +
			"when native registration is off.")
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
		dsl.Result(AcceptedRegistration)
		dsl.Error("Unauthorized", UnauthorizedError, "Missing or invalid token")
		dsl.Error("Forbidden", ForbiddenError, "The session impersonates the user (impersonation_not_allowed): "+
			"a confirmation number is never shown to someone acting as its owner")
		dsl.Error("NotFound", NotFoundError, "No accepted registration for this person, or the event is not configured")
		dsl.Error("RateLimited", RateLimitedError, "Too many Cvent reads by this caller; retry after the given delay")
		dsl.Error("UpstreamUnavailable", UpstreamUnavailableError, "Cvent could not be read; retry later")
		dsl.Error("InternalServerError", InternalServerError, "Unexpected error")
		dsl.HTTP(func() {
			dsl.GET("/events/{event_uid}/registration")
			dsl.Header("bearer_token:Authorization")
			dsl.Response(dsl.StatusOK)
			dsl.Response("Unauthorized", dsl.StatusUnauthorized)
			dsl.Response("Forbidden", dsl.StatusForbidden)
			dsl.Response("NotFound", dsl.StatusNotFound)
			dsl.Response("RateLimited", dsl.StatusTooManyRequests, func() {
				dsl.Header("retry_after:Retry-After")
			})
			dsl.Response("UpstreamUnavailable", dsl.StatusServiceUnavailable)
			dsl.Response("InternalServerError", dsl.StatusInternalServerError)
		})
	})

	dsl.Method("list-events", func() {
		dsl.Description("List a project's events this service serves: those configured with the project_uid " +
			"and enabled, with their details as last read from Cvent. An alias is not listed on its own; it is " +
			"one of its event's keys. It reads only the configuration and the details cache: it never calls " +
			"Cvent and is not rate-limited. An event configured as restricted is listed only to a caller " +
			"allowed to register for it. An impersonated session may use it, and sees what the person it acts " +
			"as would. A project with no such event gets an empty list.")
		dsl.Security(JWTAuth)
		dsl.Payload(func() {
			dsl.Token("bearer_token", dsl.String, "JWT token issued by Heimdall", func() {
				dsl.Example("eyJhbGci...")
			})
			dsl.Attribute("project_uid", dsl.String, "LFX v2 project UID", func() {
				dsl.MinLength(1)
				dsl.MaxLength(200)
				dsl.Example("7cad5a8d-19d0-41a4-81a6-043453daf9ee")
			})
			dsl.Required("project_uid")
		})
		dsl.Result(EventList)
		dsl.Error("BadRequest", BadRequestError, "project_uid is missing or malformed")
		dsl.Error("Unauthorized", UnauthorizedError, "Missing or invalid token")
		dsl.Error("InternalServerError", InternalServerError, "Unexpected error")
		dsl.HTTP(func() {
			dsl.GET("/events")
			dsl.Header("bearer_token:Authorization")
			dsl.Param("project_uid")
			dsl.Response(dsl.StatusOK)
			dsl.Response("BadRequest", dsl.StatusBadRequest)
			dsl.Response("Unauthorized", dsl.StatusUnauthorized)
			dsl.Response("InternalServerError", dsl.StatusInternalServerError)
		})
	})

	dsl.Method("get-event-settings", func() {
		dsl.Description("Read which registration features the service offers for an event, so the client " +
			"knows what to show before it asks for more. It reads the service's configuration only: it " +
			"never calls Cvent, is not rate-limited and says nothing about the caller, so an impersonated " +
			"session may read it. native_registration says the registration form may be requested; the " +
			"form can still answer registration_unavailable from current Cvent data. registration_lookup " +
			"says get-my-registration can find the person's registration, wherever it was made.")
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
		dsl.Result(EventSettings)
		dsl.Error("Unauthorized", UnauthorizedError, "Missing or invalid token")
		dsl.Error("NotFound", NotFoundError, "The event is not configured")
		dsl.Error("InternalServerError", InternalServerError, "Unexpected error")
		dsl.HTTP(func() {
			dsl.GET("/events/{event_uid}/settings")
			dsl.Header("bearer_token:Authorization")
			dsl.Response(dsl.StatusOK)
			dsl.Response("Unauthorized", dsl.StatusUnauthorized)
			dsl.Response("NotFound", dsl.StatusNotFound)
			dsl.Response("InternalServerError", dsl.StatusInternalServerError)
		})
	})

	dsl.Method("resolve-event", func() {
		dsl.Description("Find the event this service serves, and the event_uid to call it with, from exactly " +
			"one of: a Cvent event ID, the code of the event's Cvent web link (the <code> of " +
			"https://register.linuxfoundation.org/d/<code>), or a key the service is configured with, such as " +
			"an event's slug kept as an alias of its LFX event ID. Only configured events are served; any " +
			"other is not_found or not_served. A Cvent event ID or a key is resolved from the configuration; a link code " +
			"from each configured event's link code, read from Cvent once a day. A Cvent event ID or link code " +
			"no configured event has is looked up in the Cvent account's event list, read at most every 15 " +
			"minutes: an Active event found there that is not a test event is answered not_served, with its Cvent " +
			"event ID and registration page, so the client can send the person to Cvent, and with its LFX event ID " +
			"when the platform's event table, read from Snowflake every 15 minutes, maps it. It says nothing about " +
			"the caller, so an impersonated session may use it, and it is not rate-limited, since its Cvent " +
			"reads do not grow with requests.")
		dsl.Security(JWTAuth)
		dsl.Payload(func() {
			dsl.Token("bearer_token", dsl.String, "JWT token issued by Heimdall", func() {
				dsl.Example("eyJhbGci...")
			})
			dsl.Attribute("cvent_event_id", dsl.String, "Cvent event ID", func() {
				dsl.Format(dsl.FormatUUID)
				dsl.Example("6b0e14bf-42c2-4621-a35c-9d0b3eeb8042")
			})
			dsl.Attribute("link_code", dsl.String, "Code of the event's Cvent web link", func() {
				dsl.Pattern("^[A-Za-z0-9]{1,32}$")
				dsl.Example("5czt8h")
			})
			dsl.Attribute("slug", dsl.String, "A key the service is configured with, such as the event's slug, or the "+
				"event's slug on the events website", func() {
				dsl.MaxLength(200)
				dsl.Example("test-one-page-form-2027")
			})
		})
		dsl.Result(EventIdentity)
		dsl.Error("BadRequest", BadRequestError, "Not exactly one of cvent_event_id, link_code and slug, or one is malformed")
		dsl.Error("Unauthorized", UnauthorizedError, "Missing or invalid token")
		dsl.Error("NotServed", EventNotServedError, "No event this service serves matches: not_served when "+
			"the event is an Active one of the Cvent account's, with its Cvent event ID and registration page; "+
			"not_found otherwise")
		dsl.Error("UpstreamUnavailable", UpstreamUnavailableError, "A Cvent event ID or link code could not be "+
			"matched because Cvent could not be read; retry later")
		dsl.Error("InternalServerError", InternalServerError, "Unexpected error")
		dsl.HTTP(func() {
			dsl.GET("/events/resolve")
			dsl.Header("bearer_token:Authorization")
			dsl.Param("cvent_event_id")
			dsl.Param("link_code")
			dsl.Param("slug")
			dsl.Response(dsl.StatusOK)
			dsl.Response("BadRequest", dsl.StatusBadRequest)
			dsl.Response("Unauthorized", dsl.StatusUnauthorized)
			dsl.Response("NotServed", dsl.StatusNotFound)
			dsl.Response("UpstreamUnavailable", dsl.StatusServiceUnavailable)
			dsl.Response("InternalServerError", dsl.StatusInternalServerError)
		})
	})

	dsl.Method("get-public-event", func() {
		dsl.Description("What anyone may read about an open event: one this service serves (configured, enabled, not " +
			"restricted and Active in Cvent), or any other open, public event of the Cvent account whose LFX " +
			"project is public. It needs no signed-in user and holds nothing about people, registrations or " +
			"codes. It is answered from content read in the background, about every 15 minutes, so a request " +
			"never calls Cvent.")
		dsl.Payload(func() {
			dsl.Attribute("slug", dsl.String, "A key the service is configured with, such as the event's slug; for an "+
				"event it is not configured with, the LFX event ID or the code of its Cvent web link; or the "+
				"event's slug on the events website", func() {
				dsl.MaxLength(200)
				dsl.Pattern("^[A-Za-z0-9_-]+$")
				dsl.Example("test-one-page-form-2027")
			})
			dsl.Required("slug")
		})
		dsl.Result(PublicEvent)
		dsl.Error("BadRequest", BadRequestError, "The slug is malformed")
		dsl.Error("NotFound", NotFoundError, "No open event is served under the slug")
		dsl.Error("UpstreamUnavailable", UpstreamUnavailableError, "The event has not been read from Cvent yet; retry later")
		dsl.Error("InternalServerError", InternalServerError, "Unexpected error")
		dsl.HTTP(func() {
			dsl.GET("/events/{slug}/public")
			dsl.Response(dsl.StatusOK)
			dsl.Response("BadRequest", dsl.StatusBadRequest)
			dsl.Response("NotFound", dsl.StatusNotFound)
			dsl.Response("UpstreamUnavailable", dsl.StatusServiceUnavailable)
			dsl.Response("InternalServerError", dsl.StatusInternalServerError)
		})
	})

	dsl.Method("create-company-code", func() {
		dsl.Description("Issue a Cvent discount code to a company (#145). Only when company codes are on; " +
			"404 otherwise. Heimdall admits only who may issue codes. The service generates the code, creates " +
			"it in Cvent, never stackable or applied automatically, and records which company it belongs to. " +
			"Replaying the same Idempotency-Key returns the same code. A create whose outcome is unknown is " +
			"looked up in Cvent and never sent again.")
		dsl.Security(JWTAuth)
		dsl.Payload(func() {
			dsl.Token("bearer_token", dsl.String, "JWT token issued by Heimdall", func() {
				dsl.Example("eyJhbGci...")
			})
			dsl.Attribute("idempotency_key", dsl.String, "Caller-generated key for this code. Reuse it to "+
				"recover a lost response; use a new one for a new code.", func() {
				dsl.MinLength(1)
				dsl.MaxLength(255)
				dsl.Example("5f1c2a3e-8d4b-4c6e-9f0a-1b2c3d4e5f60")
			})
			dsl.Attribute("event_uid", dsl.String, "LFX event UID", func() {
				dsl.MinLength(1)
				dsl.Example("7cad5a8d-19d0-41a4-81a6-043453daf9ee")
			})
			dsl.Attribute("company_uid", dsl.String, "The company's 18-character Salesforce account id, the b2b_org uid", func() {
				dsl.Pattern(companyUIDPattern)
				dsl.Example("0014100000Te2QKAAZ")
			})
			companyCodeName("company_name", "Company name", "Example Corp")
			companyCodeName("event_slug", "Event slug", "example-summit-2027")
			companyCodeName("event_name", "Event name", "Example Summit 2027")
			dsl.Attribute("method", dsl.String, "How the code takes its value off a price", func() {
				dsl.Enum("percent", "amount")
			})
			dsl.Attribute("value", dsl.Float64, "A percentage above 0 up to 100, or an amount in the event's "+
				"currency with at most two decimals", func() {
				dsl.Example(100)
			})
			dsl.Attribute("capacity", dsl.Int, "How many uses the code has", func() {
				dsl.Minimum(1)
				dsl.Maximum(32767)
				dsl.Example(5)
			})
			dsl.Attribute("expires_on", dsl.String, "The last day the code works", func() {
				dsl.Format(dsl.FormatDate)
				dsl.Example("2027-03-31")
			})
			dsl.Attribute("admission_item_ids", dsl.ArrayOf(dsl.String), "The admission items the code is "+
				"limited to; none means any ticket", func() {
				dsl.MaxLength(20)
			})
			dsl.Required("idempotency_key", "event_uid", "company_uid", "company_name", "event_slug",
				"event_name", "method", "value", "capacity", "expires_on")
		})
		dsl.Result(CompanyCode)
		companyCodeErrors()
		dsl.Error("BadRequest", BadRequestError, "The discount, number of uses, date or another value is not valid")
		dsl.Error("Conflict", ConflictError, "company_code_exists, with the existing code's uid, or "+
			"idempotency_conflict")
		dsl.Error("RateLimited", RateLimitedError, "Too many codes issued by this caller; retry after the given delay")
		dsl.HTTP(func() {
			dsl.POST("/events/{event_uid}/company-codes")
			dsl.Header("bearer_token:Authorization")
			dsl.Header("idempotency_key:Idempotency-Key")
			dsl.Body(func() {
				for _, name := range []string{"company_uid", "company_name", "event_slug", "event_name", "method",
					"value", "capacity", "expires_on", "admission_item_ids"} {
					dsl.Attribute(name)
				}
				dsl.Required("company_uid", "company_name", "event_slug", "event_name", "method", "value",
					"capacity", "expires_on")
			})
			dsl.Response(dsl.StatusCreated)
			companyCodeResponses()
			dsl.Response("BadRequest", dsl.StatusBadRequest)
			dsl.Response("Conflict", dsl.StatusConflict)
			dsl.Response("RateLimited", dsl.StatusTooManyRequests, func() {
				dsl.Header("retry_after:Retry-After")
			})
		})
	})

	dsl.Method("list-company-codes", func() {
		dsl.Description("List an event's company codes with the codes, newest first (#145). Only when " +
			"company codes are on. Heimdall admits only who may issue codes.")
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
		dsl.Result(CompanyCodeList)
		companyCodeErrors()
		dsl.HTTP(func() {
			dsl.GET("/events/{event_uid}/company-codes")
			dsl.Header("bearer_token:Authorization")
			dsl.Response(dsl.StatusOK)
			companyCodeResponses()
		})
	})

	dsl.Method("get-company-code", func() {
		dsl.Description("Reveal one of a company's codes (#145). Only when company codes are on. Heimdall " +
			"admits only the company's writers; a code of another company is 404.")
		dsl.Security(JWTAuth)
		dsl.Payload(func() {
			dsl.Token("bearer_token", dsl.String, "JWT token issued by Heimdall", func() {
				dsl.Example("eyJhbGci...")
			})
			dsl.Attribute("event_uid", dsl.String, "LFX event UID", func() {
				dsl.MinLength(1)
				dsl.Example("7cad5a8d-19d0-41a4-81a6-043453daf9ee")
			})
			dsl.Attribute("company_uid", dsl.String, "The company's 18-character Salesforce account id", func() {
				dsl.Pattern(companyUIDPattern)
				dsl.Example("0014100000Te2QKAAZ")
			})
			dsl.Attribute("uid", dsl.String, "Company code record UID", func() {
				dsl.Format(dsl.FormatUUID)
				dsl.Example("0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b")
			})
			dsl.Required("event_uid", "company_uid", "uid")
		})
		dsl.Result(CompanyCode)
		companyCodeErrors()
		dsl.HTTP(func() {
			dsl.GET("/events/{event_uid}/companies/{company_uid}/company-codes/{uid}")
			dsl.Header("bearer_token:Authorization")
			dsl.Response(dsl.StatusOK)
			companyCodeResponses()
		})
	})

	dsl.Method("share-company-code", func() {
		dsl.Description("Email one of a company's codes to addresses on the company's domains (#168). Only " +
			"when company codes are on. Heimdall admits only the company's writers. The same Idempotency-Key " +
			"and request send nothing twice.")
		dsl.Security(JWTAuth)
		dsl.Payload(func() {
			bearerToken()
			dsl.Attribute("idempotency_key", dsl.String, "Makes a repeated request send nothing twice", func() {
				dsl.MinLength(1)
				dsl.MaxLength(255)
				dsl.Example("5a0c1c3e-6b2f-4b55-9a1a-2c6f0f7d9e10")
			})
			companyCodeEventUID()
			companyCodeCompanyUID()
			companyCodeRecordUID()
			shareRecipients()
			dsl.Required("idempotency_key", "event_uid", "company_uid", "uid", "emails")
		})
		dsl.Result(CompanyCodeShareResult)
		companyCodeErrors()
		dsl.Error("BadRequest", BadRequestError, "The addresses or message are not valid")
		dsl.Error("Conflict", ConflictError, "idempotency_conflict, or code_not_shareable for an inactive code")
		dsl.Error("RateLimited", RateLimitedError, "Too many shares for this company; retry after the given delay")
		dsl.HTTP(func() {
			dsl.POST("/events/{event_uid}/companies/{company_uid}/company-codes/{uid}/shares")
			dsl.Header("bearer_token:Authorization")
			dsl.Header("idempotency_key:Idempotency-Key")
			dsl.Body(func() {
				dsl.Attribute("emails")
				dsl.Attribute("message")
				dsl.Required("emails")
			})
			dsl.Response(dsl.StatusOK)
			companyCodeResponses()
			dsl.Response("BadRequest", dsl.StatusBadRequest)
			dsl.Response("Conflict", dsl.StatusConflict)
			dsl.Response("RateLimited", dsl.StatusTooManyRequests, func() {
				dsl.Header("retry_after:Retry-After")
			})
		})
	})

	dsl.Method("list-company-code-shares", func() {
		dsl.Description("Who a company's code was shared with, newest first (#168). Heimdall admits the " +
			"company's writers and auditors; a code of another company is 404.")
		dsl.Security(JWTAuth)
		dsl.Payload(func() {
			bearerToken()
			companyCodeEventUID()
			companyCodeCompanyUID()
			companyCodeRecordUID()
			dsl.Required("event_uid", "company_uid", "uid")
		})
		dsl.Result(CompanyCodeShareList)
		companyCodeErrors()
		dsl.HTTP(func() {
			dsl.GET("/events/{event_uid}/companies/{company_uid}/company-codes/{uid}/shares")
			dsl.Header("bearer_token:Authorization")
			dsl.Response(dsl.StatusOK)
			companyCodeResponses()
		})
	})

	dsl.Method("list-event-company-code-shares", func() {
		dsl.Description("Who a code was shared with, for staff (#168). Heimdall admits only who may issue codes.")
		dsl.Security(JWTAuth)
		dsl.Payload(func() {
			bearerToken()
			companyCodeEventUID()
			companyCodeRecordUID()
			dsl.Required("event_uid", "uid")
		})
		dsl.Result(CompanyCodeShareList)
		companyCodeErrors()
		dsl.HTTP(func() {
			dsl.GET("/events/{event_uid}/company-codes/{uid}/shares")
			dsl.Header("bearer_token:Authorization")
			dsl.Response(dsl.StatusOK)
			companyCodeResponses()
		})
	})

	dsl.Method("raise-company-code-capacity", func() {
		dsl.Description("Add uses to a company's code (#170): raise its capacity in Cvent and in its record. " +
			"Only when company codes are on. Heimdall admits only who may issue codes. The capacity only goes " +
			"up, and never below what is used or held. Replaying the same Idempotency-Key raises nothing twice.")
		dsl.Security(JWTAuth)
		dsl.Payload(func() {
			bearerToken()
			dsl.Attribute("idempotency_key", dsl.String, "Makes a repeated request raise nothing twice", func() {
				dsl.MinLength(1)
				dsl.MaxLength(255)
				dsl.Example("9b2f4a10-7c3e-4d8a-9f11-2a6b5c4d3e2f")
			})
			companyCodeEventUID()
			companyCodeRecordUID()
			dsl.Attribute("capacity", dsl.Int, "The new total number of uses", func() {
				dsl.Minimum(1)
				dsl.Maximum(32767)
				dsl.Example(10)
			})
			dsl.Required("idempotency_key", "event_uid", "uid", "capacity")
		})
		dsl.Result(CompanyCode)
		companyCodeErrors()
		dsl.Error("BadRequest", BadRequestError, "The number of uses is not valid")
		dsl.Error("Conflict", ConflictError, "capacity_below_in_use, capacity_not_increased, code_expired or "+
			"idempotency_conflict")
		dsl.Error("RateLimited", RateLimitedError, "Too many changes by this caller; retry after the given delay")
		dsl.HTTP(func() {
			dsl.POST("/events/{event_uid}/company-codes/{uid}/capacity")
			dsl.Header("bearer_token:Authorization")
			dsl.Header("idempotency_key:Idempotency-Key")
			dsl.Body(func() {
				dsl.Attribute("capacity")
				dsl.Required("capacity")
			})
			dsl.Response(dsl.StatusOK)
			companyCodeResponses()
			dsl.Response("BadRequest", dsl.StatusBadRequest)
			dsl.Response("Conflict", dsl.StatusConflict)
			dsl.Response("RateLimited", dsl.StatusTooManyRequests, func() {
				dsl.Header("retry_after:Retry-After")
			})
		})
	})

	dsl.Method("extend-company-code-expiry", func() {
		dsl.Description("Move the last day of a company's code later (#173), an expired code's included: in " +
			"Cvent and then in its record. Only when company codes are on. Heimdall admits only who may issue " +
			"codes. The date only moves later, never past the event's last day. Replaying the same " +
			"Idempotency-Key changes nothing twice.")
		dsl.Security(JWTAuth)
		dsl.Payload(func() {
			bearerToken()
			dsl.Attribute("idempotency_key", dsl.String, "Makes a repeated request change nothing twice", func() {
				dsl.MinLength(1)
				dsl.MaxLength(255)
				dsl.Example("9b2f4a10-7c3e-4d8a-9f11-2a6b5c4d3e2f")
			})
			companyCodeEventUID()
			companyCodeRecordUID()
			dsl.Attribute("expires_on", dsl.String, "The new last day the code works", func() {
				dsl.Format(dsl.FormatDate)
				dsl.Example("2027-03-31")
			})
			dsl.Required("idempotency_key", "event_uid", "uid", "expires_on")
		})
		dsl.Result(CompanyCode)
		companyCodeErrors()
		dsl.Error("BadRequest", BadRequestError, "The date is not valid")
		dsl.Error("Conflict", ConflictError, "expiry_not_later, expiry_after_event_end, company_code_exists or "+
			"idempotency_conflict")
		dsl.Error("RateLimited", RateLimitedError, "Too many changes by this caller; retry after the given delay")
		dsl.HTTP(func() {
			dsl.POST("/events/{event_uid}/company-codes/{uid}/expiry")
			dsl.Header("bearer_token:Authorization")
			dsl.Header("idempotency_key:Idempotency-Key")
			dsl.Body(func() {
				dsl.Attribute("expires_on")
				dsl.Required("expires_on")
			})
			dsl.Response(dsl.StatusOK)
			companyCodeResponses()
			dsl.Response("BadRequest", dsl.StatusBadRequest)
			dsl.Response("Conflict", dsl.StatusConflict)
			dsl.Response("RateLimited", dsl.StatusTooManyRequests, func() {
				dsl.Header("retry_after:Retry-After")
			})
		})
	})

	dsl.Method("share-event", func() {
		dsl.Description("Email an event's registration link, without a code, to addresses on the company's " +
			"domains (#170). Only when company codes are on. Heimdall admits only the company's writers. The " +
			"same Idempotency-Key and request send nothing twice.")
		dsl.Security(JWTAuth)
		dsl.Payload(func() {
			bearerToken()
			dsl.Attribute("idempotency_key", dsl.String, "Makes a repeated request send nothing twice", func() {
				dsl.MinLength(1)
				dsl.MaxLength(255)
				dsl.Example("5a0c1c3e-6b2f-4b55-9a1a-2c6f0f7d9e10")
			})
			companyCodeEventUID()
			companyCodeCompanyUID()
			shareRecipients()
			dsl.Attribute("event_slug", dsl.String, "The event's page slug, for the link; the event UID is "+
				"linked without one", func() {
				dsl.MaxLength(200)
				dsl.Pattern("^[a-z0-9]+(-[a-z0-9]+)*$")
				dsl.Example("example-summit-2027")
			})
			dsl.Required("idempotency_key", "event_uid", "company_uid", "emails")
		})
		dsl.Result(CompanyCodeShareResult)
		companyCodeErrors()
		dsl.Error("BadRequest", BadRequestError, "The addresses or message are not valid")
		dsl.Error("Conflict", ConflictError, "idempotency_conflict")
		dsl.Error("RateLimited", RateLimitedError, "Too many shares for this company; retry after the given delay")
		dsl.HTTP(func() {
			dsl.POST("/events/{event_uid}/companies/{company_uid}/shares")
			dsl.Header("bearer_token:Authorization")
			dsl.Header("idempotency_key:Idempotency-Key")
			dsl.Body(func() {
				dsl.Attribute("emails")
				dsl.Attribute("message")
				dsl.Attribute("event_slug")
				dsl.Required("emails")
			})
			dsl.Response(dsl.StatusOK)
			companyCodeResponses()
			dsl.Response("BadRequest", dsl.StatusBadRequest)
			dsl.Response("Conflict", dsl.StatusConflict)
			dsl.Response("RateLimited", dsl.StatusTooManyRequests, func() {
				dsl.Header("retry_after:Retry-After")
			})
		})
	})

	dsl.Method("list-event-shares", func() {
		dsl.Description("Who a company shared an event's registration link with, newest first (#170). " +
			"Heimdall admits the company's writers and auditors.")
		dsl.Security(JWTAuth)
		dsl.Payload(func() {
			bearerToken()
			companyCodeEventUID()
			companyCodeCompanyUID()
			dsl.Required("event_uid", "company_uid")
		})
		dsl.Result(CompanyCodeShareList)
		companyCodeErrors()
		dsl.HTTP(func() {
			dsl.GET("/events/{event_uid}/companies/{company_uid}/shares")
			dsl.Header("bearer_token:Authorization")
			dsl.Response(dsl.StatusOK)
			companyCodeResponses()
		})
	})

	dsl.Method("list-company-event-shares", func() {
		dsl.Description("How many addresses a company shared each event's registration link with (#170). " +
			"Heimdall admits the company's writers and auditors.")
		dsl.Security(JWTAuth)
		dsl.Payload(func() {
			bearerToken()
			companyCodeCompanyUID()
			dsl.Required("company_uid")
		})
		dsl.Result(CompanyEventShareSummary)
		companyCodeErrors()
		dsl.HTTP(func() {
			dsl.GET("/events/company-shares/{company_uid}")
			dsl.Header("bearer_token:Authorization")
			dsl.Response(dsl.StatusOK)
			companyCodeResponses()
		})
	})

	dsl.Method("list-my-company-codes", func() {
		dsl.Description("The active codes with uses left that were shared with the caller's verified email " +
			"addresses (#168). Any signed-in user; only their own codes are answered.")
		dsl.Security(JWTAuth)
		dsl.Payload(func() {
			bearerToken()
		})
		dsl.Result(MyCompanyCodeList)
		companyCodeErrors()
		dsl.HTTP(func() {
			dsl.GET("/me/company-codes")
			dsl.Header("bearer_token:Authorization")
			dsl.Response(dsl.StatusOK)
			companyCodeResponses()
		})
	})

	dsl.Method("validate-cvent-webhook", func() {
		dsl.Description("Cvent's check of the webhook endpoint, sent when a webhook configuration is " +
			"activated or validated. It answers 200 when the Authorization header holds the configured " +
			"webhook token. This route is not behind Heimdall: Heimdall would replace the header.")
		dsl.Payload(func() {
			dsl.Attribute("token", dsl.String, "The webhook token configured in Cvent")
		})
		dsl.Error("Unauthorized", UnauthorizedError, "Missing or wrong webhook token")
		dsl.Error("NotFound", NotFoundError, "No webhook token is configured: webhooks are off")
		dsl.HTTP(func() {
			dsl.GET("/webhooks/cvent")
			dsl.Header("token:Authorization")
			dsl.Response(dsl.StatusOK)
			dsl.Response("Unauthorized", dsl.StatusUnauthorized)
			dsl.Response("NotFound", dsl.StatusNotFound)
		})
	})

	dsl.Method("receive-cvent-webhook", func() {
		dsl.Description("A Cvent webhook message, posted to the configured URL. " + cventDeliveryDescription)
		dsl.Payload(func() {
			dsl.Attribute("token", dsl.String, "The webhook token configured in Cvent")
		})
		cventDelivery("/webhooks/cvent")
	})

	dsl.Method("receive-cvent-webhook-routed", func() {
		dsl.Description("A Cvent webhook message posted with the event type and message ID appended to " +
			"the configured URL, as Cvent's documentation describes. " + cventDeliveryDescription)
		dsl.Payload(func() {
			dsl.Attribute("token", dsl.String, "The webhook token configured in Cvent")
			dsl.Attribute("route", dsl.String, "The event type and message ID appended to the path; ignored")
		})
		cventDelivery("/webhooks/cvent/{*route}")
	})
})

// companyUIDPattern is an 18-character Salesforce account id.
const companyUIDPattern = "^[A-Za-z0-9]{18}$"

func companyCodeName(name, description, example string) {
	dsl.Attribute(name, dsl.String, description, func() {
		dsl.MinLength(1)
		dsl.MaxLength(200)
		dsl.Example(example)
	})
}

// shareRecipients is who a share goes to, and the sender's note.
func shareRecipients() {
	dsl.Attribute("emails", dsl.ArrayOf(dsl.String, func() { dsl.MaxLength(254) }), "The recipients", func() {
		dsl.MinLength(1)
		dsl.MaxLength(20)
		dsl.Example([]string{"jane@example.com"})
	})
	dsl.Attribute("message", dsl.String, "A plain-text note from the sender", func() {
		dsl.MaxLength(500)
	})
}

// companyCodeErrors are the errors every company code route answers.
func companyCodeErrors() {
	dsl.Error("Unauthorized", UnauthorizedError, "Missing or invalid token")
	dsl.Error("Forbidden", ForbiddenError, "The session impersonates the user (impersonation_not_allowed)")
	dsl.Error("NotFound", NotFoundError, "Company codes are off or not available for this event, or there is no such code")
	dsl.Error("UpstreamUnavailable", UpstreamUnavailableError, "Cvent or the code store could not complete the call; retry")
	dsl.Error("InternalServerError", InternalServerError, "Unexpected error")
}

func companyCodeResponses() {
	dsl.Response("Unauthorized", dsl.StatusUnauthorized)
	dsl.Response("Forbidden", dsl.StatusForbidden)
	dsl.Response("NotFound", dsl.StatusNotFound)
	dsl.Response("UpstreamUnavailable", dsl.StatusServiceUnavailable)
	dsl.Response("InternalServerError", dsl.StatusInternalServerError)
}

// CompanyCode is a company's discount code and its record.
var CompanyCode = dsl.Type("CompanyCode", func() {
	dsl.Attribute("uid", dsl.String, "Record UID")
	dsl.Attribute("event_uid", dsl.String, "LFX event UID")
	dsl.Attribute("event_slug", dsl.String, "Event slug")
	dsl.Attribute("event_name", dsl.String, "Event name")
	dsl.Attribute("company_uid", dsl.String, "The company's b2b_org uid")
	dsl.Attribute("company_name", dsl.String, "Company name")
	dsl.Attribute("method", dsl.String, "percent or amount", func() { dsl.Enum("percent", "amount") })
	dsl.Attribute("value", dsl.Float64, "The percentage, or the amount in major units")
	dsl.Attribute("currency", dsl.String, "ISO 4217 currency of an amount; empty for a percentage")
	dsl.Attribute("capacity", dsl.Int, "How many uses the code has")
	dsl.Attribute("used", dsl.Int, "Order lines that carry the code, counted every few minutes")
	dsl.Attribute("expires_on", dsl.String, "The last day the code works", func() { dsl.Format(dsl.FormatDate) })
	dsl.Attribute("active", dsl.Boolean, "Whether Cvent shows the code active and it has not expired")
	dsl.Attribute("code_hint", dsl.String, "The end of the code, to tell codes apart")
	dsl.Attribute("created_at", dsl.String, "When it was issued", func() { dsl.Format(dsl.FormatDateTime) })
	dsl.Attribute("updated_at", dsl.String, "When it last changed", func() { dsl.Format(dsl.FormatDateTime) })
	dsl.Attribute("code", dsl.String, "The discount code. Do not log it or send it to analytics.", func() {
		dsl.Example("LFX-EXAMPLE")
	})
	dsl.Attribute("shared_count", dsl.Int, "How many addresses the code was shared with")
	dsl.Attribute("issued_by", CompanyCodeIssuer, "Who issued it; only the issuer routes (create and list) say")
	dsl.Attribute("adds_uses", dsl.Boolean, "Uses can be added to it; only the issuer routes say")
	dsl.Attribute("extends_expiry", dsl.Boolean, "Its last day can be moved later; only the issuer routes say")
	dsl.Required("uid", "event_uid", "event_slug", "event_name", "company_uid", "company_name", "method", "value",
		"currency", "capacity", "used", "expires_on", "active", "code_hint", "created_at", "updated_at", "code",
		"shared_count")
})

// CompanyCodeIssuer is who issued a company code.
var CompanyCodeIssuer = dsl.Type("CompanyCodeIssuer", func() {
	dsl.Attribute("username", dsl.String, "LFID username")
	dsl.Attribute("name", dsl.String, "Name, empty when the profile gave none")
	dsl.Required("username", "name")
})

// CompanyCodeShareResult is what became of each recipient of a share.
var CompanyCodeShareResult = dsl.Type("CompanyCodeShareResult", func() {
	dsl.Attribute("sent", dsl.ArrayOf(dsl.String), "Addresses the code was emailed to")
	dsl.Attribute("refused", dsl.ArrayOf(CompanyCodeRefusal), "Addresses it was not sent to")
	dsl.Required("sent", "refused")
})

// CompanyCodeRefusal is a recipient a code was not sent to.
var CompanyCodeRefusal = dsl.Type("CompanyCodeRefusal", func() {
	dsl.Attribute("email", dsl.String, "The address")
	dsl.Attribute("reason", dsl.String, "Why", func() { dsl.Enum("not_company_domain", "over_capacity", "invalid") })
	dsl.Required("email", "reason")
})

// CompanyCodeShareList is who a code was shared with.
var CompanyCodeShareList = dsl.Type("CompanyCodeShareList", func() {
	dsl.Attribute("shares", dsl.ArrayOf(CompanyCodeShare), "Newest first")
	dsl.Required("shares")
})

// CompanyCodeShare is one recipient of a code.
var CompanyCodeShare = dsl.Type("CompanyCodeShare", func() {
	dsl.Attribute("email", dsl.String, "The recipient")
	dsl.Attribute("sent_at", dsl.String, "When it was last sent", func() { dsl.Format(dsl.FormatDateTime) })
	dsl.Attribute("sent_by_name", dsl.String, "Who sent it")
	dsl.Attribute("status", dsl.String, "registered once a registration made in LFX used the code with this address",
		func() { dsl.Enum("sent", "registered") })
	dsl.Required("email", "sent_at", "sent_by_name", "status")
})

// MyCompanyCodeList is the codes shared with the caller.
var MyCompanyCodeList = dsl.Type("MyCompanyCodeList", func() {
	dsl.Attribute("codes", dsl.ArrayOf(MyCompanyCode), "Soonest to expire first")
	dsl.Required("codes")
})

// MyCompanyCode is a code shared with the caller.
var MyCompanyCode = dsl.Type("MyCompanyCode", func() {
	dsl.Attribute("event_uid", dsl.String, "LFX event UID")
	dsl.Attribute("event_name", dsl.String, "Event name")
	dsl.Attribute("start", dsl.String, "Event start, empty when unknown")
	dsl.Attribute("end", dsl.String, "Event end, empty when unknown")
	dsl.Attribute("discount", CompanyCodeDiscount)
	dsl.Attribute("expires_at", dsl.String, "The last day the code works", func() { dsl.Format(dsl.FormatDate) })
	dsl.Attribute("company_name", dsl.String, "The company that shared it")
	dsl.Attribute("register_url", dsl.String, "The registration page with the code. Do not log it.", func() {
		dsl.Example("https://app.example.com/events/summit/register?code=LFX-EXAMPLE")
	})
	dsl.Required("event_uid", "event_name", "start", "end", "discount", "expires_at", "company_name", "register_url")
})

// CompanyCodeDiscount is what a code takes off.
var CompanyCodeDiscount = dsl.Type("CompanyCodeDiscount", func() {
	dsl.Attribute("method", dsl.String, "percent or amount", func() { dsl.Enum("percent", "amount") })
	dsl.Attribute("value", dsl.Float64, "The percentage, or the amount in major units")
	dsl.Attribute("currency", dsl.String, "ISO 4217 currency of an amount; empty for a percentage")
	dsl.Required("method", "value", "currency")
})

// CompanyCodeList is an event's company codes.
var CompanyCodeList = dsl.Type("CompanyCodeList", func() {
	dsl.Attribute("codes", dsl.ArrayOf(CompanyCode), "Newest first")
	dsl.Required("codes")
})

// cventDeliveryDescription is what both Cvent delivery routes do.
const cventDeliveryDescription = "The body is read as a stream, at most 1 MiB, and never logged. For a " +
	"registration message, each entry's message ID, attendee and event IDs are durably queued " +
	"before 200 is returned; nothing else in the message, such as answers or contact details, is " +
	"kept. Other message types are acknowledged without being queued. Cvent does not retry a " +
	"failed delivery, so every failure is logged as an error to alert on."

// cventDelivery declares the errors and HTTP mapping of a Cvent delivery
// route. Live Cvent posts to the configured URL itself, so the plain path is
// a method of its own: Goa needs a method's params in all its routes.
func cventDelivery(path string) {
	dsl.Error("BadRequest", BadRequestError, "The body is not a Cvent webhook message, or its type is not a plain name")
	dsl.Error("Unauthorized", UnauthorizedError, "Missing or wrong webhook token")
	dsl.Error("NotFound", NotFoundError, "No webhook token is configured: webhooks are off")
	dsl.Error("PayloadTooLarge", PayloadTooLargeError, "The body is larger than 1 MiB")
	dsl.Error("Unprocessable", UnprocessableError, "A registration message lacks a valid attendee or event ID")
	dsl.Error("UpstreamUnavailable", UpstreamUnavailableError, "The message could not be queued")
	dsl.HTTP(func() {
		dsl.POST(path)
		dsl.Header("token:Authorization")
		dsl.SkipRequestBodyEncodeDecode()
		dsl.Response(dsl.StatusOK)
		dsl.Response("BadRequest", dsl.StatusBadRequest)
		dsl.Response("Unauthorized", dsl.StatusUnauthorized)
		dsl.Response("NotFound", dsl.StatusNotFound)
		dsl.Response("PayloadTooLarge", dsl.StatusRequestEntityTooLarge)
		dsl.Response("Unprocessable", dsl.StatusUnprocessableEntity)
		dsl.Response("UpstreamUnavailable", dsl.StatusServiceUnavailable)
	})
}

// EventSettings says which registration features the service offers for an event.
var EventSettings = dsl.Type("EventSettings", func() {
	dsl.Attribute("native_registration", dsl.Boolean, "Native registration is on for the event: the "+
		"registration form may be requested. When false, send the person to Cvent.")
	dsl.Attribute("registration_lookup", dsl.Boolean, "The person's registration can be read with "+
		"get-my-registration, whether it was made here or on Cvent's own site.")
	dsl.Attribute("details", EventDetails, "The event's details, when the service has read them")
	dsl.Required("native_registration", "registration_lookup")
})

// EventIdentity is how the service serves an event.
var EventIdentity = dsl.Type("EventIdentity", func() {
	dsl.Attribute("event_uid", dsl.String, "The event_uid to call the service's other endpoints with: the LFX "+
		"event ID, or whatever key the event is configured under", func() {
		dsl.Example("lfmZSsBde09Nb7LMue")
	})
	dsl.Attribute("cvent_event_id", dsl.String, "The event's Cvent event ID, when it has one", func() {
		dsl.Example("6b0e14bf-42c2-4621-a35c-9d0b3eeb8042")
	})
	dsl.Attribute("details", EventDetails, "The event's details, when the service has read them")
	dsl.Required("event_uid")
})

// EventDetails is what Cvent says about an event.
var EventDetails = dsl.Type("EventDetails", func() {
	dsl.Description("An event's details as last read from Cvent, which the service reads about once a day. " +
		"A field Cvent does not give is absent.")
	dsl.Attribute("name", dsl.String, "Event name")
	dsl.Attribute("start_date", dsl.String, "Event start, ISO 8601", func() { dsl.Example("2027-02-02T23:00:00.000Z") })
	dsl.Attribute("end_date", dsl.String, "Event end, ISO 8601", func() { dsl.Example("2027-02-03T03:00:00.000Z") })
	dsl.Attribute("timezone", dsl.String, "Event time zone as Cvent returns it", func() {
		dsl.Example("America/New_York")
	})
	dsl.Attribute("venue_name", dsl.String, "Name of the event's first venue")
	dsl.Attribute("venue_city", dsl.String, "City of the event's first venue")
	dsl.Attribute("status", dsl.String, "Cvent event status", func() { dsl.Example("Active") })
})

// PublicEventHost is the public project an event belongs to.
var PublicEventHost = dsl.Type("PublicEventHost", func() {
	dsl.Attribute("name", dsl.String, "Project name")
	dsl.Attribute("logo_url", dsl.String, "Project logo, an https URL")
	dsl.Attribute("parent", dsl.String, "Parent project name, only when the parent is public too")
	dsl.Required("name")
})

// PublicEvent is what anyone may read about an open event.
var PublicEvent = dsl.Type("PublicEvent", func() {
	dsl.Description("An open event's public content. A field Cvent does not give is absent.")
	dsl.Attribute("slug", dsl.String, "The slug asked for", func() { dsl.Example("test-one-page-form-2027") })
	dsl.Attribute("name", dsl.String, "Event name")
	dsl.Attribute("start", dsl.String, "Event start, ISO 8601")
	dsl.Attribute("end", dsl.String, "Event end, ISO 8601")
	dsl.Attribute("timezone", dsl.String, "Event time zone as Cvent returns it")
	dsl.Attribute("city", dsl.String, "City of the event's first venue")
	dsl.Attribute("country", dsl.String, "Country of the event's first venue")
	dsl.Attribute("venue_name", dsl.String, "Name of the event's first venue")
	dsl.Attribute("venue_address", dsl.String, "Address of the event's first venue, when it has a street")
	dsl.Attribute("description", dsl.String, "Event description as plain text, lines separated by newlines")
	dsl.Attribute("host", PublicEventHost, "The event's project, only when it is public")
	dsl.Attribute("price_from", dsl.Float64, "Lowest price of the public tickets open now, in major units; 0 is free. "+
		"Absent when not certain.")
	dsl.Attribute("currency", dsl.String, "ISO 4217 currency of price_from")
	dsl.Attribute("registration_closes", dsl.String, "When Cvent closes registration, ISO 8601")
	dsl.Attribute("website_url", dsl.String, "The event's Cvent summary page")
	dsl.Attribute("registration_url", dsl.String, "The event's Cvent registration page, only for an event this "+
		"service has no registration of its own for")
	dsl.Attribute("cover_url", dsl.String, "The event's banner on the events website, an https URL there")
	dsl.Attribute("menu_color", dsl.String, "The event's brand colour on the events website, as #rrggbb", func() {
		dsl.Example("#112d48")
	})
	dsl.Attribute("share_image_url", dsl.String, "The event's image for link previews on the events website, "+
		"an https URL there")
	dsl.Attribute("logo_url", dsl.String, "The event's white logo on the events website, for a dark background, "+
		"an https URL there")
	dsl.Attribute("preferred_slug", dsl.String, "The event's slug on the events website, a key this event is "+
		"also served under", func() { dsl.Example("kubecon-cloudnativecon-europe") })
	dsl.Required("slug", "name")
})

// ListedEvent is one event of a project's event list.
var ListedEvent = dsl.Type("ListedEvent", func() {
	dsl.Attribute("event_uid", dsl.String, "The event_uid to call the service's other endpoints with", func() {
		dsl.Example("lfmZSsBde09Nb7LMue")
	})
	dsl.Attribute("keys", dsl.ArrayOf(dsl.String), "Other keys the event is configured with, such as its "+
		"slug; empty when it has none", func() {
		dsl.Example([]string{"test-one-page-form-2027"})
	})
	dsl.Attribute("cvent_event_id", dsl.String, "The event's Cvent event ID", func() {
		dsl.Example("6b0e14bf-42c2-4621-a35c-9d0b3eeb8042")
	})
	dsl.Attribute("details", EventDetails, "The event's details, when the service has read them")
	dsl.Attribute("native_registration", dsl.Boolean, "Native registration is on for the event, as in "+
		"get-event-settings")
	dsl.Attribute("company_codes", dsl.Boolean, "Company codes are on in this service; the same for every event")
	dsl.Required("event_uid", "keys", "cvent_event_id", "native_registration", "company_codes")
})

// EventList is a project's events.
var EventList = dsl.Type("EventList", func() {
	dsl.Attribute("events", dsl.ArrayOf(ListedEvent), "The project's events, in event_uid order")
	dsl.Required("events")
})

// AcceptedRegistration is a person's accepted Cvent registration for an event.
var AcceptedRegistration = dsl.Type("AcceptedRegistration", func() {
	dsl.Attribute("status", dsl.String, "Registration status", func() { dsl.Enum("Accepted") })
	dsl.Attribute("confirmation_number", dsl.String, "Cvent confirmation number. It admits the person at "+
		"check-in: clients must not log or share it.")
	dsl.Attribute("attendee_id", dsl.String, "Cvent attendee ID of the registration, for the wallet pass. "+
		"It names no one without Cvent credentials.")
	dsl.Attribute("attendee_name", dsl.String, "Name on the registration, when Cvent has one")
	dsl.Attribute("ticket_name", dsl.String, "Name of the ticket picked: its registration type, as the form names it, or else its admission item, when Cvent has one")
	dsl.Attribute("event_name", dsl.String, "Event name")
	dsl.Attribute("start_date", dsl.String, "Event start, ISO 8601", func() { dsl.Example("2027-02-02T23:00:00.000Z") })
	dsl.Attribute("end_date", dsl.String, "Event end, ISO 8601", func() { dsl.Example("2027-02-03T03:00:00.000Z") })
	dsl.Attribute("timezone", dsl.String, "Event time zone as Cvent returns it, when it has one", func() {
		dsl.Example("America/New_York")
	})
	dsl.Attribute("venue", dsl.String, "Venue name, when Cvent has one")
	dsl.Attribute("venue_city", dsl.String, "Venue city, when Cvent has one")
	dsl.Attribute("venue_address", dsl.String, "Venue street address, when Cvent has one")
	dsl.Attribute("registration_uid", dsl.String, "UID of the registration, when it was made here (or made in "+
		"Cvent and linked to the person), is theirs and is confirmed: the one to cancel, edit or read the status of. "+
		"Absent for a registration made in Cvent's own site and not linked, or while it is not confirmed here.", func() {
		dsl.Example("0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b")
	})
	dsl.Attribute("can_cancel", dsl.Boolean, "Whether to offer cancelling the registration here (DELETE "+
		"/registrations/{registration_uid}). Set with registration_uid: false when cancellation is off, the "+
		"registration was made in Cvent, which cancels it, or a cancellation already sent is being read back. A paid registration is still answered cancel_in_cvent "+
		"when cancelled.")
	dsl.Required("status", "confirmation_number", "attendee_id", "event_name", "start_date", "end_date")
})

// RegistrationAnswer is the answer to one question.
var RegistrationAnswer = dsl.Type("RegistrationAnswer", func() {
	dsl.Attribute("question_id", dsl.String, "Question ID from the form", func() { dsl.MinLength(1) })
	dsl.Attribute("values", dsl.ArrayOf(dsl.String), "One value, or several for a MultiChoice question. "+
		"A choice is answered with its text.", func() {
		dsl.MinLength(1)
		dsl.MaxLength(100)
	})
	dsl.Required("question_id", "values")
})

// EditAnswer is the new answer to one question; no values clears it.
var EditAnswer = dsl.Type("EditAnswer", func() {
	dsl.Attribute("question_id", dsl.String, "Question ID from the edit form", func() { dsl.MinLength(1) })
	dsl.Attribute("values", dsl.ArrayOf(dsl.String), "One value, or several for a MultiChoice question; "+
		"none clears an optional question. A choice is answered with its text.", func() {
		dsl.MaxLength(100)
	})
	dsl.Required("question_id", "values")
})

// RegistrationEditForm is a confirmed registration's edit form.
var RegistrationEditForm = dsl.Type("RegistrationEditForm", func() {
	dsl.Description("A registration's edit form, read from Cvent when requested.")
	dsl.Attribute("registration_uid", dsl.String, "Registration attempt UID")
	dsl.Attribute("event_uid", dsl.String, "LFX event UID")
	dsl.Attribute("form_revision", dsl.String, "Opaque revision of the questions, as on the registration "+
		"form. Send it back on edit; a different current revision means the form changed and must be reloaded.")
	dsl.Attribute("questions", dsl.ArrayOf(FormQuestion), "The questions the form asks: the event's, or those its configuration shows, in the order Cvent returned them")
	dsl.Attribute("answers", dsl.ArrayOf(RegistrationAnswer), "The current answers of the questions whose "+
		"answer may be shown back; an unanswered one is left out. Personal data: not part of form_revision.")
	dsl.Attribute("hidden_answers", dsl.ArrayOf(dsl.String), "IDs of the questions whose current answer is "+
		"never shown. Leave one out of an edit to keep its answer; send it to replace or clear it.")
	dsl.Required("registration_uid", "event_uid", "form_revision", "questions", "answers", "hidden_answers")
})

// RegistrationAttempt is the answer-free state of a registration attempt.
var RegistrationAttempt = dsl.Type("RegistrationAttempt", func() {
	dsl.Description("A recorded registration attempt. It never contains answers.")
	dsl.Attribute("registration_uid", dsl.String, "Registration attempt UID")
	dsl.Attribute("status", dsl.String, "Where the attempt is. Only confirmed is a registration.", func() {
		dsl.Enum(registrationStates...)
	})
	dsl.Attribute("error_code", dsl.String, "Safe reason, when the status has one")
	nextActionAttributes()
	dsl.Attribute("confirmation_number", dsl.String, "Cvent confirmation number, only once confirmed, so the "+
		"confirmation can be shown without a status read. It admits the person at check-in: do not log or share it.")
	dsl.Required("registration_uid", "status", "next_action")
	dsl.Example("Awaiting confirmation", map[string]any{
		"registration_uid": "0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b",
		"status":           "awaiting_confirmation",
		"next_action":      "check_status",
	})
})

// RegistrationStatus is the answer-free status of a registration attempt, as
// its owner may read it.
var RegistrationStatus = dsl.Type("RegistrationStatus", func() {
	dsl.Description("The status of a registration attempt. It never contains answers.")
	dsl.Attribute("registration_uid", dsl.String, "Registration attempt UID")
	dsl.Attribute("event_uid", dsl.String, "LFX event UID")
	dsl.Attribute("status", dsl.String, "Where the attempt is. Only confirmed is a registration.", func() {
		dsl.Enum(registrationStates...)
	})
	dsl.Attribute("error_code", dsl.String, "Safe reason, when the status has one")
	nextActionAttributes()
	dsl.Attribute("confirmation_number", dsl.String, "Cvent confirmation number, only once confirmed. "+
		"It admits the person at check-in: do not log or share it.")
	dsl.Required("registration_uid", "event_uid", "status", "next_action")
	dsl.Example("Confirmed", map[string]any{
		"registration_uid":    "0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b",
		"event_uid":           "7cad5a8d-19d0-41a4-81a6-043453daf9ee",
		"status":              "confirmed",
		"next_action":         "none",
		"confirmation_number": "EXAMPLE1234",
	})
})

// registrationStates are the attempt states a client can see.
var registrationStates = []any{
	"started", "creating_in_cvent", "awaiting_confirmation", "confirmed",
	"rejected", "outcome_unknown", "failed_needs_attention", "cancelled",
}

// nextActionAttributes tell the client what to do about an attempt.
func nextActionAttributes() {
	dsl.Attribute("next_action", dsl.String, "What the client should do: none (finished); check_status "+
		"(the outcome is being established, read the status again later); submit_again (nothing was "+
		"created, a new submission with a new Idempotency-Key may succeed); retry_later (nothing was "+
		"created, but a new submission is refused until an earlier Cvent write is resolved); use_fallback "+
		"(register or check through Cvent, at fallback_url when present).", func() {
		dsl.Enum("none", "check_status", "submit_again", "retry_later", "use_fallback")
	})
	dsl.Attribute("fallback_url", dsl.String, "Operator-configured Cvent registration page, for "+
		"use_fallback when one is configured", func() {
		dsl.Format(dsl.FormatURI)
		dsl.Example("https://cvent.me/example")
	})
}

// RegistrationForm is an event's live registration form.
var RegistrationForm = dsl.Type("RegistrationForm", func() {
	dsl.Description("An event's registration form, read from Cvent when requested.")
	dsl.Attribute("event_uid", dsl.String, "LFX event UID")
	dsl.Attribute("form_revision", dsl.String, "Opaque revision of the questions, choices, required questions and question links. "+
		"Send it back on submit; a different current revision means the form changed and must be reloaded.")
	dsl.Attribute("tickets", dsl.ArrayOf(FormTicket), "Approved tickets that Cvent currently shows open: free ones, "+
		"registered for here, and paid ones, bought on Cvent. At least one is free, unless discount codes are "+
		"on: then a paid ticket alone is offered, since a code may bring it to zero.")
	dsl.Attribute("questions", dsl.ArrayOf(FormQuestion), "The questions the form asks (the event's, or those its configuration shows), in the order Cvent returned them. "+
		"Applicability and display order are not known and are not implied.")
	dsl.Attribute("contact", ContactDetails, "The signed-in person's contact details from their LFX profile, "+
		"for them to confirm or edit and send back as contact on submit. Values Cvent would refuse are left "+
		"out. Absent when the profile cannot be read. Personal data: not part of form_revision.")
	dsl.Required("event_uid", "form_revision", "tickets", "questions")
})

// ContactDetails are a person's contact details for their Cvent contact.
var ContactDetails = dsl.Type("ContactDetails", func() {
	dsl.Description("Contact details for the person's Cvent contact. Cvent's limits, in characters: first_name " +
		"30, last_name 50, company and job_title 100, address1, address2 and city 40, postal_code 25. A " +
		"longer value gets 400 invalid_request naming the field; the request body as a whole is capped at 1 MiB.")
	dsl.Attribute("first_name", dsl.String, "First name; required on submit", func() {
		dsl.Example("Jane")
	})
	dsl.Attribute("last_name", dsl.String, "Last name; required on submit", func() {
		dsl.Example("Doe")
	})
	dsl.Attribute("company", dsl.String, "Company or organization", func() {
		dsl.Example("Example Corp")
	})
	dsl.Attribute("job_title", dsl.String, "Job title", func() {
		dsl.Example("Software Engineer")
	})
	dsl.Attribute("address1", dsl.String, "Work address, first line", func() {
		dsl.Example("1 Example Street")
	})
	dsl.Attribute("address2", dsl.String, "Work address, second line", func() {
		dsl.Example("Suite 100")
	})
	dsl.Attribute("city", dsl.String, "Work city", func() {
		dsl.Example("San Francisco")
	})
	dsl.Attribute("region_code", dsl.String, "US state code; only with country_code US", func() {
		dsl.Example("CA")
	})
	dsl.Attribute("postal_code", dsl.String, "Work postal code", func() {
		dsl.Example("94105")
	})
	dsl.Attribute("country_code", dsl.String, "ISO 3166-1 alpha-2 country code", func() {
		dsl.Example("US")
	})
})

// FormTicket is a ticket offered on the form.
var FormTicket = dsl.Type("FormTicket", func() {
	dsl.Attribute("registration_type_id", dsl.String, "Cvent registration type ID")
	dsl.Attribute("admission_item_id", dsl.String, "Cvent admission item ID")
	dsl.Attribute("name", dsl.String, "Registration type name")
	dsl.Attribute("fee", TicketFee, "Current fee: zero for a native ticket, the price of a cvent one")
	dsl.Attribute("registration", dsl.String, "Where the ticket is registered for: native, here, with this "+
		"form; cvent, on Cvent at registration_url, since paid tickets are bought there. Submitting a cvent "+
		"ticket is refused.", func() {
		dsl.Enum("native", "cvent")
	})
	dsl.Attribute("registration_url", dsl.String, "The Cvent page where a cvent ticket is bought; absent "+
		"for a native ticket", func() {
		dsl.Format(dsl.FormatURI)
		dsl.Example("https://cvent.example.com/event/register")
	})
	dsl.Required("registration_type_id", "admission_item_id", "name", "fee", "registration")
})

// DiscountCheckResult is what a discount code does to a ticket's price.
var DiscountCheckResult = dsl.Type("DiscountCheckResult", func() {
	dsl.Description("Whether a discount code applies to a ticket, and its price before and after.")
	dsl.Attribute("valid", dsl.Boolean, "Whether the code applies to the ticket")
	dsl.Attribute("reason", dsl.String, "Why the code does not apply, when it does not", func() {
		dsl.Enum("unknown_code", "inactive", "not_applicable", "auto_applied", "not_needed", "price_unknown")
	})
	dsl.Attribute("price_before", TicketFee, "The ticket's price before the code")
	dsl.Attribute("price_after", TicketFee, "The ticket's price after the code; equal to price_before when the code does not apply")
	dsl.Attribute("route", dsl.String, "Where the person registers with this code: native, here, when the price "+
		"after is zero; cvent otherwise (also when the code does not apply and the ticket is paid)", func() {
		dsl.Enum("native", "cvent")
	})
	dsl.Attribute("fallback_url", dsl.String, "The Cvent page where the ticket is bought, for route cvent when one "+
		"is configured. It carries no code: Cvent's link parameter for one is not confirmed.", func() {
		dsl.Format(dsl.FormatURI)
		dsl.Example("https://cvent.me/example")
	})
	dsl.Attribute("fallback_code", dsl.String, "The code to enter on Cvent, for route cvent with a valid code")
	dsl.Required("valid", "price_before", "price_after", "route")
})

// TicketFee is a fee in integer minor units.
var TicketFee = dsl.Type("TicketFee", func() {
	dsl.Attribute("amount_minor", dsl.Int64, "Amount in ISO 4217 minor units of the currency, such as cents", func() { dsl.Example(0) })
	dsl.Attribute("currency", dsl.String, "ISO 4217 currency code", func() { dsl.Example("USD") })
	dsl.Required("amount_minor", "currency")
})

// FormQuestion is a question as Cvent returned it, with whether LFX requires it.
var FormQuestion = dsl.Type("FormQuestion", func() {
	dsl.Attribute("id", dsl.String, "Cvent question ID")
	dsl.Attribute("text", dsl.String, "Question text")
	dsl.Attribute("type", dsl.String, "Cvent question type", func() {
		dsl.Enum("OpenEndedTextOneLine", "OpenEndedTextCommentBox", "SingleChoice", "MultiChoice")
	})
	dsl.Attribute("code", dsl.String, "Question code, only when Cvent has one. Not a rule source.")
	dsl.Attribute("tag", dsl.String, "Question tag, only when Cvent has one. Not a source of requiredness or applicability.")
	dsl.Attribute("choices", dsl.ArrayOf(FormChoice), "Available choices; empty for text questions. "+
		"Answer a choice question with the choice text.")
	dsl.Attribute("required", dsl.Boolean, "Whether an answer is required. Set by LFX's per-event "+
		"configuration, not by Cvent; a submission without it is refused. A required consent, such as "+
		"agreeing to the code of conduct, is a choice question whose only choice must be given.")
	dsl.Attribute("link", dsl.String, "An https page the question refers to, such as the event's code of "+
		"conduct, only when LFX's per-event configuration gives one. Cvent's API drops links from "+
		"question text, so show this one with the question.", func() {
		dsl.Format(dsl.FormatURI)
		dsl.Example("https://events.linuxfoundation.org/about/code-of-conduct/")
	})
	dsl.Required("id", "text", "type", "choices", "required")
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

// EventNotServedError is returned by resolve-event when no event the service
// serves matches. An event of the Cvent account the service does not serve is
// not_served, with what the client needs to send the person to Cvent.
var EventNotServedError = dsl.Type("EventNotServedError", func() {
	dsl.Attribute("code", dsl.String, "Machine-readable error code: not_served for an event of the Cvent "+
		"account the service does not serve, not_found otherwise", func() {
		dsl.Enum("not_found", "not_served")
		dsl.Example("not_served")
	})
	dsl.Attribute("message", dsl.String, "Error message", func() {
		dsl.Example("The event is not served here. Register on Cvent.")
	})
	dsl.Attribute("cvent_event_id", dsl.String, "The event's Cvent event ID, with not_served", func() {
		dsl.Example("6b0e14bf-42c2-4621-a35c-9d0b3eeb8042")
	})
	dsl.Attribute("registration_url", dsl.String, "The event's Cvent registration page, with not_served, "+
		"when Cvent has one", func() {
		dsl.Format(dsl.FormatURI)
		dsl.Example("https://register.linuxfoundation.org/d/5czt8h/4W")
	})
	dsl.Attribute("event_uid", dsl.String, "The event's LFX event ID, with not_served, when the platform's "+
		"event table maps its Cvent event to one LFX event that is not a test event", func() {
		dsl.Example("lfmZSsBde09Nb7LMue")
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
		dsl.Enum("event_closed", "unsupported_question", "form_config_mismatch", "no_eligible_ticket")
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

// BadRequestError is returned for a malformed submission or one that does not
// fit the current form. It names at most a question ID, never a value.
var BadRequestError = dsl.Type("BadRequestError", func() {
	dsl.Attribute("code", dsl.String, "Machine-readable error code", func() { dsl.Example("invalid_request") })
	dsl.Attribute("message", dsl.String, "Error message", func() {
		dsl.Example("An answer does not match the current form.")
	})
	dsl.Required("code", "message")
})

// ForbiddenError is returned when the caller may not register as requested.
var ForbiddenError = dsl.Type("ForbiddenError", func() {
	dsl.Attribute("code", dsl.String, "Machine-readable error code", func() { dsl.Example("forbidden") })
	dsl.Attribute("message", dsl.String, "Error message", func() {
		dsl.Example("This ticket is not available to you.")
	})
	dsl.Required("code", "message")
})

// ConflictError is returned when a submission cannot proceed as sent. The
// code tells the client what to do: reload the form, offer the fallback, or
// use a new Idempotency-Key.
var ConflictError = dsl.Type("ConflictError", func() {
	dsl.Attribute("code", dsl.String, "Machine-readable error code", func() {
		dsl.Enum("form_changed", "registration_unavailable", "idempotency_conflict", "not_cancellable", "cancel_in_cvent",
			"not_editable", "edit_in_cvent", "edit_in_progress", "already_registered", "code_not_shareable",
			"capacity_below_in_use", "capacity_not_increased", "code_expired", "company_code_exists",
			"expiry_not_later", "expiry_after_event_end")
		dsl.Example("form_changed")
	})
	dsl.Attribute("message", dsl.String, "Error message", func() {
		dsl.Example("The registration form changed. Reload it and try again.")
	})
	dsl.Attribute("reason", dsl.String, "Why native registration is unavailable, for registration_unavailable", func() {
		dsl.Enum("event_closed", "unsupported_question", "form_config_mismatch", "no_eligible_ticket", "ticket_unavailable")
	})
	dsl.Attribute("fallback_url", dsl.String, "Operator-configured Cvent registration page, for "+
		"registration_unavailable, cancel_in_cvent and edit_in_cvent when one is configured", func() {
		dsl.Format(dsl.FormatURI)
		dsl.Example("https://cvent.me/example")
	})
	dsl.Attribute("uid", dsl.String, "The company's existing code, for company_code_exists")
	dsl.Required("code", "message")
})

// RegistrationRejectedError is returned for a recorded attempt that ended
// without creating a registration. The person may submit again with a new
// Idempotency-Key.
var RegistrationRejectedError = dsl.Type("RegistrationRejectedError", func() {
	dsl.Attribute("code", dsl.String, "Machine-readable error code", func() { dsl.Example("registration_rejected") })
	dsl.Attribute("message", dsl.String, "Error message", func() {
		dsl.Example("The registration was not created.")
	})
	dsl.Attribute("registration_uid", dsl.String, "Registration attempt UID")
	dsl.Attribute("status", dsl.String, "Always rejected", func() { dsl.Enum("rejected") })
	dsl.Attribute("error_code", dsl.String, "Safe reason the attempt was rejected", func() {
		dsl.Example("already_registered")
	})
	nextActionAttributes()
	dsl.Required("code", "message", "registration_uid", "status", "error_code", "next_action")
	dsl.Example("Already registered in Cvent", map[string]any{
		"code":             "registration_rejected",
		"message":          "The registration was not created.",
		"registration_uid": "0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b",
		"status":           "rejected",
		"error_code":       "already_registered",
		"next_action":      "use_fallback",
		"fallback_url":     "https://cvent.me/example",
	})
})

// PayloadTooLargeError is returned for a request body over the size limit.
var PayloadTooLargeError = dsl.Type("PayloadTooLargeError", func() {
	dsl.Attribute("code", dsl.String, "Machine-readable error code", func() { dsl.Example("payload_too_large") })
	dsl.Attribute("message", dsl.String, "Error message", func() { dsl.Example("The request body is too large.") })
	dsl.Required("code", "message")
})

// UnprocessableError is returned for a well-formed request the service cannot
// act on. It names no submitted value.
var UnprocessableError = dsl.Type("UnprocessableError", func() {
	dsl.Attribute("code", dsl.String, "Machine-readable error code", func() { dsl.Example("missing_identifier") })
	dsl.Attribute("message", dsl.String, "Error message", func() {
		dsl.Example("A registration message has no valid attendee or event ID.")
	})
	dsl.Required("code", "message")
})

func bearerToken() {
	dsl.Token("bearer_token", dsl.String, "JWT token issued by Heimdall", func() {
		dsl.Example("eyJhbGci...")
	})
}

func companyCodeEventUID() {
	dsl.Attribute("event_uid", dsl.String, "LFX event UID", func() {
		dsl.MinLength(1)
		dsl.Example("7cad5a8d-19d0-41a4-81a6-043453daf9ee")
	})
}

func companyCodeCompanyUID() {
	dsl.Attribute("company_uid", dsl.String, "The company's 18-character Salesforce account id", func() {
		dsl.Pattern(companyUIDPattern)
		dsl.Example("0014100000Te2QKAAZ")
	})
}

func companyCodeRecordUID() {
	dsl.Attribute("uid", dsl.String, "Company code record UID", func() {
		dsl.Format(dsl.FormatUUID)
		dsl.Example("0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b")
	})
}

// CompanyEventShareSummary is the events a company shared without a code.
var CompanyEventShareSummary = dsl.Type("CompanyEventShareSummary", func() {
	dsl.Attribute("events", dsl.ArrayOf(CompanyEventShareCount), "Events with at least one recipient")
	dsl.Required("events")
})

// CompanyEventShareCount is how many addresses one event was shared with.
var CompanyEventShareCount = dsl.Type("CompanyEventShareCount", func() {
	dsl.Attribute("event_uid", dsl.String, "LFX event UID")
	dsl.Attribute("shared_count", dsl.Int, "How many addresses")
	dsl.Required("event_uid", "shared_count")
})
