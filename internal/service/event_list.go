// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"

	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/auth"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
)

// EventDetails reads events' details as last read from Cvent. It must not
// call Cvent: it is used on request paths.
type EventDetails interface {
	Details(cventEventID string) (registration.EventDetails, bool)
}

// WithEventDetails sets the cache behind the events' details; without one
// none are given.
func (s *Service) WithEventDetails(d EventDetails) *Service {
	s.details = d
	return s
}

// ListEvents lists a project's configured, enabled events. A restricted one
// is listed only to a principal allowed to register for it. Like
// GetEventSettings it calls no Cvent.
func (s *Service) ListEvents(ctx context.Context, p *svc.ListEventsPayload) (*svc.EventList, error) {
	principal, ok := auth.PrincipalFrom(ctx)
	if !ok {
		return nil, errUnauthorized()
	}
	out := &svc.EventList{Events: []*svc.ListedEvent{}}
	if s.events == nil {
		return out, nil
	}
	for _, e := range s.events.ProjectEvents(p.ProjectUID) {
		// Not admitted(), which logs a refused registration.
		if s.audience != nil && !s.audience.Admits(e.EventUID, principal.Principal) {
			continue
		}
		out.Events = append(out.Events, &svc.ListedEvent{
			EventUID:           e.EventUID,
			Keys:               append([]string{}, e.Keys...),
			CventEventID:       e.CventEventID,
			Details:            s.eventDetails(e.CventEventID),
			NativeRegistration: s.nativeRegistration(e.EventUID),
			CompanyCodes:       s.companyCodes != nil,
		})
	}
	return out, nil
}

// eventDetails returns the event's cached details, or nil when there are
// none.
func (s *Service) eventDetails(cventEventID string) *svc.EventDetails {
	if s.details == nil || cventEventID == "" {
		return nil
	}
	d, ok := s.details.Details(cventEventID)
	if !ok {
		return nil
	}
	return &svc.EventDetails{
		Name:      optional(d.Name),
		StartDate: optional(d.StartDate),
		EndDate:   optional(d.EndDate),
		Timezone:  optional(d.Timezone),
		VenueName: optional(d.VenueName),
		VenueCity: optional(d.VenueCity),
		Status:    optional(d.Status),
	}
}
