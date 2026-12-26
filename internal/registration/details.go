// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

const (
	// detailsTTL is how long an event's details are used before they are
	// read again.
	detailsTTL = 24 * time.Hour
	// detailsCheck is how often the details refresher looks for reads that
	// are due; a failed read is due again after linkCodeRetry.
	detailsCheck = linkCodeRetry
	// detailsLinkCodeGrace keeps a link code the refresher read current past
	// the next refresh, so requests do not read the event a second time.
	detailsLinkCodeGrace = time.Hour
)

// EventGetter reads one Cvent event.
type EventGetter interface {
	GetEvent(ctx context.Context, eventID string) (*cvent.Event, error)
}

// EventDetails is what Cvent says about an event, as last read. A field Cvent
// does not give is empty.
type EventDetails struct {
	Name      string
	StartDate string
	EndDate   string
	Timezone  string
	VenueName string
	VenueCity string
	Status    string
}

// ReadDetailsWith reads events' details with reader, such as a client paced
// apart from requests. Without a Cvent reader they are never read.
func (r *Resolver) ReadDetailsWith(reader EventGetter) *Resolver {
	if reader != nil && r.cvent != nil {
		r.detailsReader = reader
	}
	return r
}

// Details returns the event's details as the refresher last read them. It
// never calls Cvent; false means they have not been read.
func (r *Resolver) Details(cventEventID string) (EventDetails, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.details[strings.ToLower(cventEventID)]
	return d, ok
}

// RunDetails reads every configured event's details at once, then again each
// day, until ctx ends. A failed read keeps the details read before and is
// tried again after a minute.
func (r *Resolver) RunDetails(ctx context.Context) {
	if r.detailsReader == nil {
		return
	}
	ticker := time.NewTicker(detailsCheck)
	defer ticker.Stop()
	for {
		r.refreshDetails(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// refreshDetails reads the events that are due, one at a time.
func (r *Resolver) refreshDetails(ctx context.Context) {
	for _, e := range r.events.CventEvents() {
		if ctx.Err() != nil {
			return
		}
		key := strings.ToLower(e.CventEventID)
		r.mu.Lock()
		due := !r.now().Before(r.detailsDue[key])
		r.mu.Unlock()
		if due {
			r.readDetails(ctx, e.CventEventID)
		}
	}
}

// readDetails reads one event and keeps its details and link code.
func (r *Resolver) readDetails(ctx context.Context, cventEventID string) {
	readCtx, done := r.metrics.measure(ctx, opEventDetails)
	readCtx, cancel := context.WithTimeout(readCtx, r.readTimeout)
	defer cancel()
	event, err := r.detailsReader.GetEvent(readCtx, cventEventID)
	done()
	if ctx.Err() != nil {
		return
	}
	key := strings.ToLower(cventEventID)
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	switch {
	case err == nil:
		r.detailsDue[key] = now.Add(detailsTTL)
		r.details[key] = EventDetails{Name: event.Name, StartDate: event.StartDate, EndDate: event.EndDate,
			Timezone: event.Timezone, VenueName: event.Venue.Name, VenueCity: event.Venue.City, Status: event.Status}
		r.codes[key] = linkCodeEntry{code: event.LinkCode, read: true,
			next: now.Add(detailsTTL + detailsLinkCodeGrace), refreshes: r.codes[key].refreshes + 1}
	case notFound(err), cvent.IsReason(err, cvent.ReasonInvalidInput):
		// A configuration error, not an outage: details read before are
		// kept, and there is no use in asking again soon.
		r.detailsDue[key] = now.Add(detailsTTL)
		slog.WarnContext(ctx, "configured event is not a cvent event", "cvent_event_id", cventEventID)
	default:
		r.detailsDue[key] = now.Add(linkCodeRetry)
		level := slog.LevelWarn
		if AccessDenied(err) {
			level = slog.LevelError
		}
		slog.Log(ctx, level, "event details not read", "cvent_event_id", cventEventID, log.ErrKey, err)
	}
	// A link code read before stays current until past the next background
	// try, so requests do not retry alongside it. One never read is still
	// read on request.
	if entry := r.codes[key]; err != nil && entry.read {
		entry.next = r.detailsDue[key].Add(detailsLinkCodeGrace)
		r.codes[key] = entry
	}
}
