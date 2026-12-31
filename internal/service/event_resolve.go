// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"

	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/auth"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// EventResolver finds the event the service serves for a Cvent event ID, a
// Cvent web link code or a configured key.
type EventResolver interface {
	ByCventEventID(ctx context.Context, cventEventID string) (registration.Identity, error)
	ByLinkCode(ctx context.Context, code string) (registration.Identity, error)
	ByKey(key string) (registration.Identity, error)
}

// WithEventResolver sets the resolver behind ResolveEvent; without one every
// event is not found.
func (s *Service) WithEventResolver(r EventResolver) *Service {
	s.resolver = r
	return s
}

// ResolveEvent returns the event the service serves for exactly one of a
// Cvent event ID, a Cvent web link code or a configured key. It says nothing
// about the caller, so an impersonated session may use it, and it is not
// rate-limited: its Cvent reads are bounded by the resolver's cache, not by
// requests.
func (s *Service) ResolveEvent(ctx context.Context, p *svc.ResolveEventPayload) (*svc.EventIdentity, error) {
	if _, ok := auth.PrincipalFrom(ctx); !ok {
		return nil, errUnauthorized()
	}
	given := 0
	for _, v := range []*string{p.CventEventID, p.LinkCode, p.Slug} {
		if v != nil {
			given++
		}
	}
	if given != 1 {
		return nil, &svc.BadRequestError{Code: "invalid_request",
			Message: "Give exactly one of cvent_event_id, link_code and slug."}
	}
	// Which of the three was asked for; its value is not logged.
	lookup := "slug"
	switch {
	case p.CventEventID != nil:
		lookup = "cvent_event_id"
	case p.LinkCode != nil:
		lookup = "link_code"
	}
	if s.resolver == nil {
		logNotServed(ctx, slog.LevelInfo, "events are not resolved here", lookup)
		return nil, errEventNotServed()
	}
	var id registration.Identity
	var err error
	switch {
	case p.CventEventID != nil:
		id, err = s.resolver.ByCventEventID(ctx, *p.CventEventID)
	case p.LinkCode != nil:
		id, err = s.resolver.ByLinkCode(ctx, *p.LinkCode)
	default:
		id, err = s.resolver.ByKey(*p.Slug)
	}
	var upstream *registration.UpstreamError
	var inCvent *registration.InCventError
	switch {
	case errors.As(err, &inCvent):
		logNotServed(ctx, slog.LevelDebug, "the event is in Cvent but not served here", lookup)
		return nil, &svc.EventNotServedError{Code: "not_served",
			Message:         "The event is not served here. Register on Cvent.",
			CventEventID:    optional(inCvent.CventEventID),
			RegistrationURL: optional(inCvent.RegistrationURL),
			EventUID:        optional(inCvent.EventUID)}
	case errors.Is(err, registration.ErrEventAmbiguous):
		logNotServed(ctx, slog.LevelInfo, "several events have the key", lookup)
		return nil, errEventNotServed()
	case errors.Is(err, registration.ErrEventNotServed):
		logNotServed(ctx, slog.LevelDebug, "no served event matches", lookup)
		return nil, errEventNotServed()
	case errors.As(err, &upstream):
		cventFailed(ctx, "event not resolved: cvent read failed", err)
		return nil, &svc.UpstreamUnavailableError{Code: "upstream_unavailable",
			Message: "The event cannot be found right now. Try again."}
	case err != nil:
		slog.ErrorContext(ctx, "event resolve failed", log.ErrKey, err)
		return nil, &svc.InternalServerError{Code: "internal_error", Message: "An unexpected error occurred."}
	}
	return &svc.EventIdentity{EventUID: id.EventUID, CventEventID: optional(id.CventEventID),
		Details: s.eventDetails(id.CventEventID)}, nil
}

// logNotServed records why a lookup found no event. An expected miss is at
// debug, since a client listing events asks about many that are not served.
func logNotServed(ctx context.Context, level slog.Level, reason, lookup string) {
	slog.Log(ctx, level, "event not resolved", "reason", reason, "lookup", lookup)
}

func errEventNotServed() error {
	return &svc.EventNotServedError{Code: "not_found", Message: "The event is not served."}
}

// resolveNames are the query parameters of ResolveEvent.
var resolveNames = []string{"cvent_event_id", "link_code", "slug"}

// StrictResolveQuery wraps the ResolveEvent handler. It refuses a request
// whose query cannot be decoded, or that gives one of the names empty or
// more than once, before Goa decodes it: Goa takes an empty value for none and keeps the first of repeated
// ones, so it would answer for a name the caller did not mean.
func StrictResolveQuery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// URL.Query drops a pair it cannot decode, which could hide a
		// repeated name, so an undecodable query is refused.
		q, err := url.ParseQuery(r.URL.RawQuery)
		valid := err == nil
		for _, name := range resolveNames {
			if values, ok := q[name]; ok && (len(values) != 1 || values[0] == "") {
				valid = false
			}
		}
		if !valid {
			body, _ := designedBody(&svc.BadRequestError{Code: "invalid_request",
				Message: "Give exactly one of cvent_event_id, link_code and slug, once and not empty."})
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(body)
			return
		}
		next.ServeHTTP(w, r)
	})
}
