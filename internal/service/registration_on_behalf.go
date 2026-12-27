// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"log/slog"
	"net/mail"
	"strings"

	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/auth"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/profile"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// onBehalfBurst is how many registrations of others one principal can send at
// once; the refill is that of submissions. Every request counts, replays
// included, since each one looks an email up.
const onBehalfBurst = 5

// Directory finds the LFID of the account holding an email, verified. It
// fails with profile.ErrNoAccount when none does.
type Directory interface {
	Username(ctx context.Context, email string) (string, error)
}

// WithDirectory lets signed-in people register others.
func (s *Service) WithDirectory(d Directory) *Service {
	s.directory = d
	return s
}

// Registrars says who may register other people.
type Registrars interface {
	MayRegisterOthers(principal string) bool
}

// WithRegistrars sets who may register others; without one, no one may.
func (s *Service) WithRegistrars(r Registrars) *Service {
	s.registrars = r
	return s
}

// authorizeOnBehalf says whether the principal may register others for the
// event: for now, one named on the configured list, whatever the event. A role
// check (team:events, ED, OSPO; #90) replaces the list here.
func (s *Service) authorizeOnBehalf(ctx context.Context, principal, eventUID string) error {
	if s.registrars != nil && s.registrars.MayRegisterOthers(principal) {
		return nil
	}
	// The principal is an LFID: it is not logged.
	slog.InfoContext(ctx, "registration on behalf refused: the caller is not allowed", "event_uid", eventUID)
	return &svc.ForbiddenError{Code: "not_allowed", Message: "You may not register other people."}
}

// CreateRegistrationOnBehalf registers the holder of an email, for the
// signed-in user. The registration is the attendee's; the caller learns only
// whether they were registered, already were, have no account or cannot be
// registered here.
func (s *Service) CreateRegistrationOnBehalf(ctx context.Context,
	p *svc.CreateRegistrationOnBehalfPayload) (*svc.RegistrationAttempt, error) {
	principal, ok := auth.PrincipalFrom(ctx)
	if !ok {
		return nil, errUnauthorized()
	}
	if principal.Impersonated {
		return nil, errImpersonated(ctx, "create-registration-on-behalf")
	}
	if s.registrar == nil || s.directory == nil {
		return nil, errNotFound()
	}
	if err := s.authorizeOnBehalf(ctx, principal.Principal, p.EventUID); err != nil {
		return nil, err
	}
	answers, err := submittedAnswers(p.Answers)
	if err != nil {
		return nil, err
	}
	email := strings.ToLower(strings.TrimSpace(p.AttendeeEmail))
	// The format check also passes "Name <address>", which is not an address.
	if parsed, err := mail.ParseAddress(email); err != nil || parsed.Address != email {
		return nil, &svc.BadRequestError{Code: "invalid_request", Message: "attendee_email must be an email address."}
	}
	// Before the lookup, so accounts cannot be probed for without limit.
	if allowed, retryAfter := s.onBehalf.allow(principal.Principal); !allowed {
		slog.InfoContext(ctx, "registration on behalf rate limited", "event_uid", p.EventUID)
		return nil, &svc.RateLimitedError{Code: "rate_limited", Message: "Too many requests. Try again later.",
			RetryAfter: retryAfter}
	}
	attendee, err := s.directory.Username(ctx, email)
	switch {
	case errors.Is(err, profile.ErrNoAccount):
		return nil, &svc.NotFoundError{Code: "attendee_not_found", Message: "No LFX account holds this email."}
	case err != nil:
		slog.WarnContext(ctx, "registration on behalf unavailable: email lookup failed",
			"event_uid", p.EventUID, log.ErrKey, err)
		return nil, errUpstreamUnavailable()
	case attendee == principal.Principal:
		return nil, &svc.BadRequestError{Code: "invalid_request",
			Message: "This is your own email. Register yourself instead."}
	}
	attempt, err := s.registrar.Register(ctx,
		registration.Registrant{Principal: attendee, Email: email, RegisteredBy: principal.Principal,
			RegisteredByEmail: principal.Email},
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
				s.redeemed(ctx, a, code, email)
			},
			Contact: contactDetails(p.Contact),
			// A restricted event restricts who attends.
			Admit: func() error {
				if !s.admitted(ctx, p.EventUID, attendee) {
					return notAdmittedError{}
				}
				return nil
			},
		})
	if err != nil {
		return nil, s.createError(ctx, p.EventUID, err)
	}
	slog.InfoContext(ctx, "registration attempt on behalf", "event_uid", p.EventUID,
		"registration_uid", attempt.UID, "state", attempt.State, "error_code", attempt.ErrorCode)
	if attempt.State == attempts.StateCancelled {
		// A replay of a registration cancelled since: no longer the caller's
		// to see.
		return nil, errRegistrationNotFound()
	}
	view := s.registrarStatus(attempt)
	if attempt.State == attempts.StateRejected {
		switch deref(view.ErrorCode) {
		case registration.CodeAlreadyRegistered:
			return nil, errAlreadyRegistered()
		case codeRegistrationUnavailable:
			return nil, &svc.ConflictError{Code: codeRegistrationUnavailable,
				Message: "Native registration is not available for this person.", FallbackURL: view.FallbackURL}
		}
		return nil, &svc.RegistrationRejectedError{
			Code:            "registration_rejected",
			Message:         "The registration was not created.",
			RegistrationUID: attempt.UID,
			Status:          string(attempt.State),
			ErrorCode:       deref(view.ErrorCode),
			NextAction:      view.NextAction,
			FallbackURL:     view.FallbackURL,
		}
	}
	return &svc.RegistrationAttempt{
		RegistrationUID: view.RegistrationUID,
		Status:          view.Status,
		ErrorCode:       view.ErrorCode,
		NextAction:      view.NextAction,
		FallbackURL:     view.FallbackURL,
	}, nil
}

const codeRegistrationUnavailable = "registration_unavailable"

func errAlreadyRegistered() error {
	return &svc.ConflictError{Code: registration.CodeAlreadyRegistered,
		Message: "This person is already registered for the event."}
}

// registrarStatus is what the person who registered someone else may see of
// the attempt: never the confirmation number, and no reason that says
// something about the attendee's records.
func (s *Service) registrarStatus(a *attempts.Attempt) *svc.RegistrationStatus {
	status := &svc.RegistrationStatus{
		RegistrationUID: a.UID,
		EventUID:        a.EventUID,
		Status:          string(a.State),
		NextAction:      nextAction(a),
	}
	code := ""
	switch {
	case a.ErrorCode == registration.CodeAlreadyRegistered:
		code, status.NextAction = a.ErrorCode, actionNone
	case a.ErrorCode == registration.CodeUpstreamUnavailable, a.ErrorCode == attempts.ErrorAbandonedBeforeCreate:
		code = a.ErrorCode
	case a.ErrorCode == registration.CodeContactOutcomeUnknown, a.ErrorCode == registration.CodeCventRejected:
		// A refused write may pass on another try, as an item Cvent
		// throttled does; create tells its own caller to submit again too.
		code = registration.CodeUpstreamUnavailable
	case a.State == attempts.StateRejected:
		code, status.NextAction = codeRegistrationUnavailable, actionUseFallback
		if url, ok := s.registrar.FallbackURL(a.EventUID); ok {
			status.FallbackURL = &url
		}
	}
	status.ErrorCode = optional(code)
	return status
}
