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
}

// WithEventConfig sets the configuration behind GetEventSettings; without
// one every event is not found.
func (s *Service) WithEventConfig(c EventConfig) *Service {
	s.events = c
	return s
}

// GetEventSettings says which registration features the service offers for
// the event. It reads only the configuration and what the service was started
// with: no Cvent call, so no rate limit, and nothing about the caller, so an
// impersonated session may read it.
func (s *Service) GetEventSettings(ctx context.Context, p *svc.GetEventSettingsPayload) (*svc.EventSettings, error) {
	if _, ok := auth.PrincipalFrom(ctx); !ok {
		return nil, errUnauthorized()
	}
	if s.events == nil || !s.events.Configured(p.EventUID) {
		return nil, &svc.NotFoundError{Code: "not_found", Message: "The event is not configured for registration."}
	}
	// The form is served only when the service started with native
	// registration on, and only for an enabled event.
	_, err := s.events.Native(p.EventUID)
	native := s.forms != nil && err == nil
	// The lookup is wired only when Cvent can be read.
	_, mapped := s.events.CventEventID(p.EventUID)
	lookup := s.registrations != nil && mapped
	return &svc.EventSettings{NativeRegistration: native, RegistrationLookup: lookup}, nil
}
