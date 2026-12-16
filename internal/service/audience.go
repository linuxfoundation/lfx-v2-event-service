// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"log/slog"

	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
)

// Audience says whether a principal may register for an event: an event can
// be restricted to named principals, as for a dry run or a soft launch.
type Audience interface {
	Admits(eventUID, principal string) bool
}

// WithAudience sets who may register for restricted events; without one,
// everyone may.
func (s *Service) WithAudience(a Audience) *Service {
	s.audience = a
	return s
}

// admitted reports whether the principal may register for the event. It is
// checked before Cvent is read, so a refused principal spends none of the
// account's quota.
func (s *Service) admitted(ctx context.Context, eventUID, principal string) bool {
	if s.audience == nil || s.audience.Admits(eventUID, principal) {
		return true
	}
	// The principal is an LFID: it is not logged.
	slog.InfoContext(ctx, "registration refused: the event is restricted to named principals", "event_uid", eventUID)
	return false
}

// notAdmittedError refuses a submission from a principal not allowed to
// register for a restricted event.
type notAdmittedError struct{}

func (notAdmittedError) Error() string { return "the event is restricted to named principals" }

// Refusals answer as an event with no eligible ticket does, which clients
// already handle, but without the event's fallback_url: a restricted event's
// Cvent page is no more for everyone than its native registration.
func refusedForm() error {
	return &svc.RegistrationUnavailableError{
		Code:    "registration_unavailable",
		Message: "Native registration is not available for this event.",
		Reason:  string(registration.ReasonNoEligibleTicket),
	}
}

func refusedSubmission() error {
	reason := string(registration.ReasonNoEligibleTicket)
	return &svc.ConflictError{
		Code:    "registration_unavailable",
		Message: "Native registration is not available for this event or ticket.",
		Reason:  &reason,
	}
}
