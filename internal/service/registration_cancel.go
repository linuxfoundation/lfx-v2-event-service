// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"log/slog"

	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/auth"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// Canceller cancels a person's registration. It is nil while cancellation
// is off.
type Canceller interface {
	Cancel(ctx context.Context, principal, uid string) (*attempts.Attempt, error)
	FallbackURL(eventUID string) (string, bool)
}

// WithCancellation turns on DELETE /registrations/{registration_uid} (#14).
func (s *Service) WithCancellation(c Canceller) *Service {
	s.canceller = c
	return s
}

// CancelRegistration cancels the signed-in user's confirmed registration.
// It answers 200 once cancelled and 202 while Cvent's cancellation is read
// back.
func (s *Service) CancelRegistration(ctx context.Context, p *svc.CancelRegistrationPayload) (*svc.RegistrationStatus, error) {
	principal, ok := auth.PrincipalFrom(ctx)
	if !ok {
		return nil, errUnauthorized()
	}
	if principal.Impersonated {
		return nil, errImpersonated(ctx, "cancel-registration")
	}
	if s.canceller == nil {
		return nil, errRegistrationNotFound()
	}
	if allowed, retryAfter := s.submissions.allow(principal.Principal); !allowed {
		return nil, &svc.RateLimitedError{Code: "rate_limited", Message: "Too many requests. Try again later.",
			RetryAfter: retryAfter}
	}
	a, err := s.canceller.Cancel(ctx, principal.Principal, p.RegistrationUID)
	var (
		refused *registration.CancelError
		state   *registration.StateError
	)
	switch {
	case err == nil:
	case errors.Is(err, attempts.ErrNotFound):
		return nil, errRegistrationNotFound()
	case errors.Is(err, registration.ErrNotOwner):
		slog.WarnContext(ctx, "registration cancellation refused: not the owner", "registration_uid", p.RegistrationUID)
		return nil, &svc.ForbiddenError{Code: "forbidden", Message: "This registration is not yours."}
	case errors.As(err, &refused):
		return nil, s.errNotCancellable(refused)
	case errors.Is(err, attempts.ErrEditInProgress):
		return nil, errEditInProgress()
	case errors.Is(err, registration.ErrCancelUnconfirmed):
		return nil, &svc.UpstreamUnavailableError{Code: "cancellation_unconfirmed",
			Message: "The cancellation could not be confirmed yet. Check the registration's status, then try again."}
	case errors.As(err, &state):
		slog.ErrorContext(ctx, "registration cancellation failed: state store failed",
			"registration_uid", p.RegistrationUID, log.ErrKey, err)
		return nil, errUpstreamUnavailable()
	default:
		// Cvent could not be read, or refused the cancellation.
		cventFailed(ctx, "registration cancellation failed", err, "registration_uid", p.RegistrationUID)
		return nil, errUpstreamUnavailable()
	}
	action := actionNone
	if a.State != attempts.StateCancelled {
		// Cvent accepted it but did not show it within the request;
		// reconciliation reads it back.
		action = actionCheckStatus
	}
	return &svc.RegistrationStatus{
		RegistrationUID: a.UID,
		EventUID:        a.EventUID,
		Status:          string(a.State),
		NextAction:      action,
	}, nil
}

func (s *Service) errNotCancellable(refused *registration.CancelError) error {
	if refused.Code != registration.CodeCancelInCvent {
		return &svc.ConflictError{Code: "not_cancellable", Message: "Only a confirmed registration can be cancelled."}
	}
	e := &svc.ConflictError{Code: "cancel_in_cvent", Message: "This registration is cancelled through Cvent."}
	if url, ok := s.canceller.FallbackURL(refused.EventUID); ok {
		e.FallbackURL = &url
	}
	return e
}
