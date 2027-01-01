// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// publicCacheControl lets a browser or proxy reuse a public event briefly.
const publicCacheControl = "public, max-age=60"

// PublicEvents reads the public content of open events.
type PublicEvents interface {
	Public(key string) (registration.PublicEvent, error)
}

// WithPublicEvents sets the content behind GetPublicEvent; without it every
// event is not found.
func (s *Service) WithPublicEvents(p PublicEvents) *Service {
	s.publicEvents = p
	return s
}

// GetPublicEvent returns what anyone may read about an open event. It has no
// principal, and only the slug is logged.
func (s *Service) GetPublicEvent(ctx context.Context, p *svc.GetPublicEventPayload) (*svc.PublicEvent, error) {
	err := registration.ErrEventNotServed
	var event registration.PublicEvent
	if s.publicEvents != nil {
		event, err = s.publicEvents.Public(p.Slug)
	}
	switch {
	case errors.Is(err, registration.ErrEventNotServed):
		slog.InfoContext(ctx, "public event not served", "slug", p.Slug)
		return nil, &svc.NotFoundError{Code: "not_found", Message: "The event is not served."}
	case errors.Is(err, registration.ErrPublicNotRead):
		slog.InfoContext(ctx, "public event not read yet", "slug", p.Slug)
		return nil, &svc.UpstreamUnavailableError{Code: "upstream_unavailable",
			Message: "The event cannot be read right now. Try again."}
	case err != nil:
		slog.ErrorContext(ctx, "public event read failed", "slug", p.Slug, log.ErrKey, err)
		return nil, &svc.InternalServerError{Code: "internal_error", Message: "An unexpected error occurred."}
	}
	result := &svc.PublicEvent{
		Slug:               p.Slug,
		Name:               event.Name,
		Start:              optional(event.Start),
		End:                optional(event.End),
		Timezone:           optional(event.Timezone),
		City:               optional(event.City),
		Country:            optional(event.Country),
		VenueName:          optional(event.VenueName),
		VenueAddress:       optional(event.VenueAddress),
		Description:        optional(event.Description),
		RegistrationCloses: optional(event.RegistrationCloses),
		WebsiteURL:         optional(event.WebsiteURL),
		RegistrationURL:    optional(event.RegistrationURL),
		CoverURL:           optional(event.CoverURL),
		ShareImageURL:      optional(event.ShareImageURL),
		LogoURL:            optional(event.LogoURL),
		MenuColor:          optional(event.MenuColor),
		PreferredSlug:      optional(event.PreferredSlug),
	}
	if event.Price != nil {
		amount := event.Price.Major()
		result.PriceFrom, result.Currency = &amount, optional(event.Price.Currency)
	}
	if host := event.Host; host != nil {
		result.Host = &svc.PublicEventHost{Name: host.Name, LogoURL: optional(host.LogoURL), Parent: optional(host.Parent)}
	}
	return result, nil
}

// PublicCache wraps the GetPublicEvent handler: a found event may be reused
// briefly. Every other answer keeps no-store.
func PublicCache(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(&publicCacheWriter{ResponseWriter: w}, r)
	})
}

type publicCacheWriter struct{ http.ResponseWriter }

func (w *publicCacheWriter) WriteHeader(status int) {
	if status == http.StatusOK {
		w.Header().Set("Cache-Control", publicCacheControl)
		// The encoding follows Accept, so a shared cache must too.
		w.Header().Add("Vary", "Accept")
	}
	w.ResponseWriter.WriteHeader(status)
}

// Unwrap lets http.ResponseController reach the writer underneath.
func (w *publicCacheWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
