// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"log/slog"

	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/auth"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// Registrations finds a person's accepted Cvent registration for an event.
type Registrations interface {
	Accepted(ctx context.Context, who registration.Registrant, eventUID string) (*registration.Accepted, error)
}

// WithRegistrations sets the lookup behind GetMyRegistration; without one it
// answers not found.
func (s *Service) WithRegistrations(r Registrations) *Service {
	s.registrations = r
	return s
}

// GetMyRegistration returns the signed-in user's accepted registration for
// the event, read from Cvent. The person comes from their token only. Every
// miss is the same not found, so nothing says whose registration exists.
// Reads share the per-principal limit of form reads, since both spend the
// Cvent budget.
func (s *Service) GetMyRegistration(ctx context.Context, p *svc.GetMyRegistrationPayload) (*svc.AcceptedRegistration, error) {
	principal, ok := auth.PrincipalFrom(ctx)
	if !ok {
		return nil, errUnauthorized()
	}
	if principal.Impersonated {
		return nil, errImpersonated(ctx, "get-my-registration")
	}
	if s.registrations == nil {
		return nil, errRegistrationNotFound()
	}
	// Someone not allowed to register for a restricted event has no
	// registration made here; the same not found keeps Cvent unread.
	if !s.admitted(ctx, p.EventUID, principal.Principal) {
		return nil, errRegistrationNotFound()
	}
	if allowed, retryAfter := s.formReads.allow(principal.Principal); !allowed {
		slog.InfoContext(ctx, "registration read rate limited", "event_uid", p.EventUID)
		return nil, &svc.RateLimitedError{
			Code:       "rate_limited",
			Message:    "Too many requests. Try again later.",
			RetryAfter: retryAfter,
		}
	}
	who := registration.Registrant{Principal: principal.Principal, Email: principal.Email,
		EmailVerified: principal.EmailVerified}
	a, err := s.registrations.Accepted(ctx, who, p.EventUID)
	var upstream *registration.UpstreamError
	switch {
	case errors.Is(err, registration.ErrNoAcceptedRegistration), errors.Is(err, config.ErrEventNotConfigured):
		return nil, errRegistrationNotFound()
	case errors.As(err, &upstream):
		cventFailed(ctx, "registration read unavailable: cvent read failed", err, "event_uid", p.EventUID)
		return nil, errUpstreamUnavailable()
	case err != nil:
		slog.ErrorContext(ctx, "registration read failed", "event_uid", p.EventUID, log.ErrKey, err)
		return nil, &svc.InternalServerError{Code: "internal_error", Message: "An unexpected error occurred."}
	}
	e := a.Event
	return &svc.AcceptedRegistration{
		Status:             "Accepted",
		ConfirmationNumber: a.ConfirmationNumber,
		AttendeeID:         a.AttendeeID,
		AttendeeName:       optional(a.AttendeeName),
		TicketName:         optional(a.TicketName),
		EventName:          e.Name,
		StartDate:          e.StartDate,
		EndDate:            e.EndDate,
		Timezone:           optional(e.Timezone),
		Venue:              optional(e.Venue.Name),
		VenueCity:          optional(e.Venue.City),
		VenueAddress:       optional(e.Venue.Address1),
	}, nil
}
