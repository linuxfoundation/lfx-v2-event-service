// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"log/slog"
	"time"

	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/auth"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// A new submission reads the whole form and makes several Cvent writes, so
// each principal gets a small burst and then a slow refill. Replays of a
// recorded attempt are not limited. The limit is per replica (#15).
const (
	submissionBurst    = 3
	submissionInterval = 30 * time.Second
)

// Registrar creates registrations. It is nil while native registration is off.
type Registrar interface {
	Register(ctx context.Context, who registration.Registrant, req registration.CreateRequest) (*attempts.Attempt, error)
	StatusFor(ctx context.Context, principal, uid string) (*attempts.Attempt, bool, error)
	FallbackURL(eventUID string) (string, bool)
}

// CreateRegistration registers the signed-in user. Identity comes from the
// token only. A recorded attempt is returned as 200 once confirmed, 422 once
// rejected and 202 otherwise, with what the client should do next.
func (s *Service) CreateRegistration(ctx context.Context, p *svc.CreateRegistrationPayload) (*svc.RegistrationAttempt, error) {
	principal, ok := auth.PrincipalFrom(ctx)
	if !ok {
		return nil, errUnauthorized()
	}
	if principal.Impersonated {
		return nil, errImpersonated(ctx, "create-registration")
	}
	if s.registrar == nil {
		return nil, errNotFound()
	}
	answers, err := submittedAnswers(p.Answers)
	if err != nil {
		return nil, err
	}
	attempt, err := s.registrar.Register(ctx,
		registration.Registrant{Principal: principal.Principal, Email: principal.Email},
		registration.CreateRequest{
			EventUID:       p.EventUID,
			IdempotencyKey: p.IdempotencyKey,
			Submission: registration.Submission{
				RegistrationTypeID: p.RegistrationTypeID,
				AdmissionItemID:    p.AdmissionItemID,
				FormRevision:       p.FormRevision,
				Answers:            answers,
				DiscountCode:       deref(p.DiscountCode),
			},
			Attribution: p.Attribution,
			Redeemed: func(ctx context.Context, a *attempts.Attempt, code string) {
				s.redeemed(ctx, a, code, principal.Email)
			},
			Contact: contactDetails(p.Contact),
			// Checked after a replay, which is answered from the store, so a
			// recorded attempt can still be read back.
			Admit: func() error {
				if !s.admitted(ctx, p.EventUID, principal.Principal) {
					return notAdmittedError{}
				}
				if allowed, retryAfter := s.submissions.allow(principal.Principal); !allowed {
					return &svc.RateLimitedError{
						Code:       "rate_limited",
						Message:    "Too many requests. Try again later.",
						RetryAfter: retryAfter,
					}
				}
				return nil
			},
		})
	if err != nil {
		return nil, s.createError(ctx, p.EventUID, err)
	}
	slog.InfoContext(ctx, "registration attempt", "event_uid", p.EventUID,
		"registration_uid", attempt.UID, "state", attempt.State, "error_code", attempt.ErrorCode)
	action, fallback := s.guidance(attempt)
	if attempt.State == attempts.StateRejected {
		return nil, &svc.RegistrationRejectedError{
			Code:            "registration_rejected",
			Message:         "The registration was not created.",
			RegistrationUID: attempt.UID,
			Status:          string(attempt.State),
			ErrorCode:       attempt.ErrorCode,
			NextAction:      action,
			FallbackURL:     fallback,
		}
	}
	out := &svc.RegistrationAttempt{
		RegistrationUID: attempt.UID,
		Status:          string(attempt.State),
		ErrorCode:       optional(attempt.ErrorCode),
		NextAction:      action,
		FallbackURL:     fallback,
	}
	if attempt.State == attempts.StateConfirmed {
		// With the number, the client shows the confirmation at once instead
		// of reading the status for it.
		out.ConfirmationNumber = optional(attempt.ConfirmationNumber)
	}
	return out, nil
}

// submittedAnswers are the request's answers as Cvent takes them.
func submittedAnswers(in []*svc.RegistrationAnswer) ([]cvent.Answer, error) {
	answers := make([]cvent.Answer, 0, len(in))
	for _, a := range in {
		// Goa's validation skips null entries; dropping one would send a
		// different submission than the one made.
		if a == nil {
			return nil, &svc.BadRequestError{Code: "invalid_request",
				Message: "Each answer must be an object with question_id and values."}
		}
		answers = append(answers, cvent.Answer{QuestionID: a.QuestionID, Values: a.Values})
	}
	return answers, nil
}

func (s *Service) createError(ctx context.Context, eventUID string, err error) error {
	var (
		rateLimited *svc.RateLimitedError
		invalid     *registration.InvalidRequestError
		upstream    *registration.UpstreamError
		state       *registration.StateError
	)
	switch {
	case errors.As(err, &notAdmittedError{}):
		return refusedSubmission()
	case errors.As(err, &rateLimited):
		slog.InfoContext(ctx, "registration submission rate limited", "event_uid", eventUID)
		return rateLimited
	case errors.Is(err, config.ErrRegistrationDisabled),
		errors.Is(err, config.ErrEventNotConfigured),
		errors.Is(err, config.ErrEventNotEnabled):
		return errNotFound()
	case errors.Is(err, registration.ErrNoEmail):
		return &svc.ForbiddenError{Code: "forbidden", Message: "An email address is required to register."}
	case errors.Is(err, registration.ErrAlreadyRegistered):
		return errAlreadyRegistered()
	case errors.Is(err, registration.ErrTicketNotOffered):
		return &svc.ForbiddenError{Code: "forbidden", Message: "This ticket is not available to you."}
	case errors.As(err, &invalid):
		return &svc.BadRequestError{Code: "invalid_request", Message: invalid.Message}
	case errors.Is(err, attempts.ErrInvalidRequest):
		return &svc.BadRequestError{Code: "invalid_request",
			Message: "The Idempotency-Key must be 1-255 printable characters without spaces."}
	case errors.Is(err, registration.ErrFormChanged):
		return &svc.ConflictError{Code: "form_changed",
			Message: "The registration form changed. Reload it and try again."}
	case errors.Is(err, attempts.ErrIdempotencyConflict):
		return &svc.ConflictError{Code: "idempotency_conflict",
			Message: "The Idempotency-Key was used for a different submission. Use a new key."}
	case errors.As(err, &upstream):
		cventFailed(ctx, "registration unavailable: cvent read failed", err, "event_uid", eventUID)
		return errUpstreamUnavailable()
	case errors.As(err, &state):
		slog.ErrorContext(ctx, "registration unavailable: state store failed", "event_uid", eventUID, log.ErrKey, err)
		return errUpstreamUnavailable()
	}
	if reason, ok := registration.UnavailableReason(err); ok {
		e := &svc.ConflictError{
			Code:    "registration_unavailable",
			Message: "Native registration is not available for this event or ticket.",
		}
		r := conflictReason(reason)
		e.Reason = &r
		if url, ok := s.registrar.FallbackURL(eventUID); ok {
			e.FallbackURL = &url
		}
		return e
	}
	slog.ErrorContext(ctx, "registration failed", "event_uid", eventUID, log.ErrKey, err)
	return &svc.InternalServerError{Code: "internal_error", Message: "An unexpected error occurred."}
}

// conflictReason keeps the event-level reasons the form also reports and
// folds the ticket-level ones into ticket_unavailable: reloading the form
// shows what is offered now.
func conflictReason(reason registration.Reason) string {
	switch reason {
	case registration.ReasonEventClosed, registration.ReasonUnsupportedQuestion, registration.ReasonFormConfigMismatch,
		registration.ReasonNoEligibleTicket:
		return string(reason)
	}
	return "ticket_unavailable"
}

func errUpstreamUnavailable() error {
	return &svc.UpstreamUnavailableError{
		Code:    "upstream_unavailable",
		Message: "Registration is temporarily unavailable. Try again.",
	}
}
