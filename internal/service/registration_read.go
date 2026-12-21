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
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// Registrations finds a person's accepted Cvent registration for an event.
type Registrations interface {
	Accepted(ctx context.Context, who registration.Registrant, eventUID string) (*registration.Accepted, error)
}

// MadeHere finds the person's confirmed registration made here that recorded
// a Cvent attendee, reading the state store only.
type MadeHere interface {
	MadeHere(ctx context.Context, principal, eventUID, attendeeID string) (*attempts.Attempt, error)
}

// WithRegistrationUIDs gives GetMyRegistration the UID of a registration made
// here, so the person can cancel or edit it.
func (s *Service) WithRegistrationUIDs(m MadeHere) *Service {
	s.madeHere = m
	return s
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
	out := &svc.AcceptedRegistration{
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
	}
	if !s.addRegistrationUID(ctx, out, principal.Principal, p.EventUID) {
		// Cvent shows the attendee Accepted, at full price, while its discount
		// is not settled: that is not a confirmed registration yet.
		return nil, errRegistrationNotFound()
	}
	return out, nil
}

// addRegistrationUID adds the UID of the person's registration when it was
// made here, and whether it can be cancelled here: not when cancellation is
// off, nor for a registration made in Cvent, which is cancelled there, nor
// while a cancellation already sent is read back. A
// paid registration is found only when cancelled, which would cost a Cvent
// read on every view. The state store alone is read: when it fails, the
// registration is returned without them. It reports false for a registration
// made here whose discount is not settled, which is not returned.
func (s *Service) addRegistrationUID(ctx context.Context, out *svc.AcceptedRegistration, principal, eventUID string) bool {
	if s.madeHere == nil {
		return true
	}
	a, err := s.madeHere.MadeHere(ctx, principal, eventUID, out.AttendeeID)
	switch {
	case errors.Is(err, registration.ErrDiscountUnsettled):
		return false
	case errors.Is(err, registration.ErrNotMadeHere):
		return true
	case err != nil:
		slog.WarnContext(ctx, "registration read without its uid: state store failed", "event_uid", eventUID, log.ErrKey, err)
		return true
	}
	out.RegistrationUID = &a.UID
	// A cancellation already sent is being read back: it is not offered again.
	canCancel := s.canceller != nil && a.Origin != attempts.OriginCvent && !a.Progress.CancelSent()
	out.CanCancel = &canCancel
	return true
}
