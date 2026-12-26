// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"

	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/auth"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
)

// EventConfig reads the events' registration configuration.
type EventConfig interface {
	Configured(eventUID string) bool
	Native(eventUID string) (config.EventRegistration, error)
	CventEventID(eventUID string) (string, bool)
	ProjectEvents(projectUID string) []config.ListedEvent
}

// WithEventConfig sets the configuration behind GetEventSettings; without
// one every event is not found.
func (s *Service) WithEventConfig(c EventConfig) *Service {
	s.events = c
	return s
}

// GetEventSettings says which registration features the service offers for
// the event. It reads only the configuration, the details cache and what the
// service was started with: no Cvent call, so no rate limit, and nothing about the caller, so an
// impersonated session may read it.
func (s *Service) GetEventSettings(ctx context.Context, p *svc.GetEventSettingsPayload) (*svc.EventSettings, error) {
	if _, ok := auth.PrincipalFrom(ctx); !ok {
		return nil, errUnauthorized()
	}
	if s.events == nil || !s.events.Configured(p.EventUID) {
		return nil, &svc.NotFoundError{Code: "not_found", Message: "The event is not configured for registration."}
	}
	// The lookup is wired only when Cvent can be read.
	cventEventID, mapped := s.events.CventEventID(p.EventUID)
	lookup := s.registrations != nil && mapped
	return &svc.EventSettings{NativeRegistration: s.nativeRegistration(p.EventUID), RegistrationLookup: lookup,
		Details: s.eventDetails(cventEventID)}, nil
}

// nativeRegistration reports whether the event's form is served: only when
// the service started with native registration on, and only for an enabled
// event.
func (s *Service) nativeRegistration(eventUID string) bool {
	_, err := s.events.Native(eventUID)
	return s.forms != nil && err == nil
}
