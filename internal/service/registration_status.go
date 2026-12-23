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

// What the client should do about an attempt.
const (
	actionNone        = "none"
	actionCheckStatus = "check_status"
	actionSubmitAgain = "submit_again"
	actionRetryLater  = "retry_later"
	actionUseFallback = "use_fallback"
)

// GetRegistrationStatus returns the signed-in user's own attempt, or one they
// made for someone else, without that person's confirmation number. It reads
// the attempt store only, so polling it does not spend the Cvent budget.
func (s *Service) GetRegistrationStatus(ctx context.Context, p *svc.GetRegistrationStatusPayload) (*svc.RegistrationStatus, error) {
	principal, ok := auth.PrincipalFrom(ctx)
	if !ok {
		return nil, errUnauthorized()
	}
	if principal.Impersonated {
		return nil, errImpersonated(ctx, "get-registration-status")
	}
	if s.registrar == nil {
		return nil, errRegistrationNotFound()
	}
	a, registrar, err := s.registrar.StatusFor(ctx, principal.Principal, p.RegistrationUID)
	var state *registration.StateError
	switch {
	case errors.Is(err, attempts.ErrNotFound):
		return nil, errRegistrationNotFound()
	case errors.Is(err, registration.ErrNotOwner):
		slog.WarnContext(ctx, "registration status refused: not the owner", "registration_uid", p.RegistrationUID)
		return nil, &svc.ForbiddenError{Code: "forbidden", Message: "This registration is not yours."}
	case errors.As(err, &state):
		slog.ErrorContext(ctx, "registration status unavailable: state store failed",
			"registration_uid", p.RegistrationUID, log.ErrKey, err)
		return nil, errUpstreamUnavailable()
	case err != nil:
		slog.ErrorContext(ctx, "registration status failed", "registration_uid", p.RegistrationUID, log.ErrKey, err)
		return nil, &svc.InternalServerError{Code: "internal_error", Message: "An unexpected error occurred."}
	}
	if registrar {
		return s.registrarStatus(a), nil
	}
	action, fallback := s.guidance(a)
	if a.State == attempts.StateConfirmed && a.Progress.CancelSent() {
		// Its cancellation is read back from Cvent until Cvent shows it.
		action = actionCheckStatus
	}
	status := &svc.RegistrationStatus{
		RegistrationUID: a.UID,
		EventUID:        a.EventUID,
		Status:          string(a.State),
		ErrorCode:       optional(a.ErrorCode),
		NextAction:      action,
		FallbackURL:     fallback,
	}
	if a.State == attempts.StateConfirmed {
		status.ConfirmationNumber = optional(a.ConfirmationNumber)
	}
	return status, nil
}

// guidance tells the client what to do about an attempt, with the event's
// fallback page when it should use Cvent instead.
func (s *Service) guidance(a *attempts.Attempt) (string, *string) {
	action := nextAction(a)
	if action != actionUseFallback {
		return action, nil
	}
	if url, ok := s.registrar.FallbackURL(a.EventUID); ok {
		return action, &url
	}
	return action, nil
}

func nextAction(a *attempts.Attempt) string {
	switch a.State {
	case attempts.StateConfirmed, attempts.StateCancelled:
		return actionNone
	case attempts.StateRejected:
		switch a.ErrorCode {
		case registration.CodeAlreadyRegistered:
			// A registration exists in Cvent that is not linked to the person.
			return actionUseFallback
		case registration.CodeProfileIncomplete, registration.CodeContactIncomplete:
			// Cvent needs a name LFX cannot supply; its own form asks for it.
			return actionUseFallback
		case registration.CodeContactUnlinked, registration.CodeReregistrationRefused:
			// Cvent holds a contact with the email that is not linked to the
			// person and refuses another, or refuses to register the person's
			// cancelled attendee again with these values: its own form can.
			return actionUseFallback
		case registration.CodeCventAccessDenied:
			// Cvent refuses the service's credentials: until an operator
			// fixes them, the person can only register on Cvent.
			return actionUseFallback
		case registration.CodeContactOutcomeUnknown:
			// New submissions are refused until the contact create resolves.
			return actionRetryLater
		}
		return actionSubmitAgain
	}
	// Pending, uncertain or with an operator: the status will change.
	return actionCheckStatus
}

func errRegistrationNotFound() error {
	return &svc.NotFoundError{Code: "not_found", Message: "The registration was not found."}
}
