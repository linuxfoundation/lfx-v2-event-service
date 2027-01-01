// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/project"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

const (
	// publicTTL is how long an event's public content is served before it is
	// read again.
	publicTTL = 15 * time.Minute
	// publicMaxAge is how long content is served while it cannot be read
	// again, so a cancellation is not missed for good.
	publicMaxAge = 24 * time.Hour
	// opPublicEvent labels the Cvent requests of one public content read.
	opPublicEvent = "public_event"
)

// ErrPublicNotRead means an open event's content has not been read yet.
var ErrPublicNotRead = errors.New("public event content not read")

// PublicReader reads what Cvent says about one event and its tickets.
type PublicReader interface {
	GetEvent(ctx context.Context, eventID string) (*cvent.Event, error)
	ListRegistrationTypes(ctx context.Context, eventID string) ([]cvent.RegistrationType, error)
	ListFeeItems(ctx context.Context, eventID string) ([]cvent.FeeItem, error)
}

// HostReader reads the public face of an event's project, false when an
// anonymous visitor may not see it.
type HostReader interface {
	Host(ctx context.Context, projectUID string) (project.Host, bool)
}

// PublicEvent is what anyone may read about an open event. It holds nothing
// about people, registrations or codes. A field Cvent does not give is empty.
type PublicEvent struct {
	Name               string
	Start              string
	End                string
	Timezone           string
	City               string
	Country            string
	VenueName          string
	VenueAddress       string
	Description        string
	RegistrationCloses string
	WebsiteURL         string
	// Price is the lowest price of the public tickets open now; nil when
	// there is none or it is not certain.
	Price *Fee
	// Host is nil when the event names no project an anonymous visitor may see.
	Host *project.Host
	// RegistrationURL is the event's Cvent registration page, set only for an
	// event no one configured, which has no registration of its own here.
	RegistrationURL string
	// CoverURL, ShareImageURL and PreferredSlug come from the events
	// website, empty when it has no such event.
	CoverURL, ShareImageURL, PreferredSlug string
	// LogoURL is the website's white logo of the event, empty when it has
	// none.
	LogoURL string
	// MenuColor is the website's brand colour of the event, as #rrggbb,
	// empty when it has none.
	MenuColor string
	// OnWebsite says the events website has the event, images or not. It is
	// not part of the public answer.
	OnWebsite bool
}

// publicEntry is one event's content as last read; open is false when Cvent
// says the event is not Active, or has no such event.
type publicEntry struct {
	open  bool
	event PublicEvent
	// readAt is when Cvent was last read for it.
	readAt time.Time
	// priceReadAt is when the price was last read, which a failed price read
	// leaves behind readAt.
	priceReadAt time.Time
}

// ReadPublicWith reads open events' public content with reader, and their
// hosts with hosts, which may be nil. Without a reader it is never read.
func (r *Resolver) ReadPublicWith(reader PublicReader, hosts HostReader) *Resolver {
	r.publicReader, r.hosts = reader, hosts
	return r
}

// publicByKey is Public for a configured key, an LFX event ID or a link code,
// with the event's Cvent event ID.
func (r *Resolver) publicByKey(key string) (PublicEvent, string, error) {
	uid, configured, ok := r.events.Open(key)
	if !ok {
		if _, served := r.events.ServedAs(key); served {
			return PublicEvent{}, "", ErrEventNotServed
		}
		return r.publicPage(key)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.public[uid]
	switch {
	case !ok, entry.open && r.now().Sub(entry.readAt) > publicMaxAge:
		return PublicEvent{}, "", ErrPublicNotRead
	case !entry.open:
		return PublicEvent{}, "", ErrEventNotServed
	}
	event := entry.event
	if r.now().Sub(entry.priceReadAt) > publicMaxAge {
		event.Price = nil
	}
	return event, configured.CventEventID, nil
}

// RunPublic reads every open event's public content at once, then again as it
// falls due, until ctx ends. A failed read keeps the content read before and
// is tried again after retryAfter.
func (r *Resolver) RunPublic(ctx context.Context) {
	if r.publicReader == nil {
		return
	}
	ticker := time.NewTicker(linkCodeRetry)
	defer ticker.Stop()
	for {
		r.refreshPublic(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// refreshPublic reads the events that are due, one at a time.
func (r *Resolver) refreshPublic(ctx context.Context) {
	if r.publicReader == nil {
		return
	}
	for _, e := range r.events.CventEvents() {
		if ctx.Err() != nil {
			return
		}
		uid, event, ok := r.events.Open(e.EventUID)
		if !ok || uid != e.EventUID {
			continue
		}
		r.mu.Lock()
		due := !r.now().Before(r.publicDue[uid])
		r.mu.Unlock()
		if due {
			r.readPublic(ctx, uid, event)
		}
	}
}

func (r *Resolver) readPublic(ctx context.Context, uid string, configured config.EventRegistration) {
	callCtx, done := r.metrics.measure(ctx, opPublicEvent)
	defer done()
	cventID := configured.CventEventID
	read, cancel := context.WithTimeout(callCtx, r.readTimeout)
	event, err := r.publicReader.GetEvent(read, cventID)
	cancel()
	if ctx.Err() != nil {
		return
	}
	switch {
	case notFound(err), cvent.IsReason(err, cvent.ReasonInvalidInput):
		r.keepPublic(uid, publicEntry{}, publicTTL)
		return
	case err != nil:
		slog.WarnContext(ctx, "public event content not read", "cvent_event_id", cventID, log.ErrKey, err)
		r.keepThroughFailure(ctx, uid, configured, r.retryAfter(uid, err))
		return
	case event.Status != cvent.EventStatusActive:
		r.keepPublic(uid, publicEntry{}, publicTTL)
		return
	}

	content := publicContent(event)
	ttl := publicTTL
	price, err := r.lowestPrice(callCtx, configured)
	priceReadAt := r.now()
	if err != nil {
		slog.WarnContext(ctx, "public event price not read", "cvent_event_id", cventID, log.ErrKey, err)
		ttl = r.retryAfter(uid, err)
		r.mu.Lock()
		price, priceReadAt = r.public[uid].event.Price, r.public[uid].priceReadAt
		r.mu.Unlock()
	} else {
		r.mu.Lock()
		delete(r.publicWait, uid)
		r.mu.Unlock()
	}
	content.Price = price
	content.Host = r.host(ctx, configured)
	if ctx.Err() != nil {
		return
	}
	r.keepPublic(uid, publicEntry{open: true, event: content, priceReadAt: priceReadAt}, ttl)
}

// retryAfter is when an event's failed read is tried again: after two
// minutes, then twice as long each time up to publicTTL. A refusal or a
// response that cannot be read does not mend itself in minutes, so it waits
// publicTTL at once. Every try counts against the account's Cvent quota.
func (r *Resolver) retryAfter(uid string, err error) time.Duration {
	if AccessDenied(err) || cvent.IsReason(err, cvent.ReasonBadResponse) {
		return publicTTL
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	wait := min(2*max(r.publicWait[uid], linkCodeRetry), publicTTL)
	r.publicWait[uid] = wait
	return wait
}

// host reads the event's host; nil when there is none to show.
func (r *Resolver) host(ctx context.Context, configured config.EventRegistration) *project.Host {
	if r.hosts == nil || configured.ProjectUID == nil {
		return nil
	}
	host, ok := r.hosts.Host(ctx, *configured.ProjectUID)
	if !ok {
		return nil
	}
	return &host
}

// keepThroughFailure keeps the content read before, checking its host again:
// whether a project is public does not depend on Cvent.
func (r *Resolver) keepThroughFailure(ctx context.Context, uid string, configured config.EventRegistration,
	retry time.Duration) {
	r.mu.Lock()
	entry, ok := r.public[uid]
	r.mu.Unlock()
	if ok && entry.open {
		entry.event.Host = r.host(ctx, configured)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if ok {
		r.public[uid] = entry
	}
	r.publicDue[uid] = r.now().Add(retry)
}

func (r *Resolver) keepPublic(uid string, entry publicEntry, ttl time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry.readAt = r.now()
	r.public[uid] = entry
	r.publicDue[uid] = r.now().Add(ttl)
}

// lowestPrice is the lowest price among the public tickets whose registration
// type is open. It is nil when there is none, or when any one's price is
// unknown or in another currency, since the lowest is then not known.
func (r *Resolver) lowestPrice(ctx context.Context, configured config.EventRegistration) (*Fee, error) {
	ctx, cancel := context.WithTimeout(ctx, r.readTimeout)
	defer cancel()
	types, err := r.publicReader.ListRegistrationTypes(ctx, configured.CventEventID)
	if err != nil {
		return nil, err
	}
	fees, err := r.publicReader.ListFeeItems(ctx, configured.CventEventID)
	if err != nil {
		return nil, err
	}
	var lowest *Fee
	for _, ticket := range configured.Tickets {
		if ticket.Eligibility != config.EligibilityPublic || !slices.ContainsFunc(types, func(t cvent.RegistrationType) bool {
			return t.OpenForRegistration && cvent.SameID(t.ID, ticket.RegistrationTypeID)
		}) {
			continue
		}
		fee, ok := paidPrice(fees, ticket.AdmissionItemID, ticket.RegistrationTypeID)
		if !ok {
			free, reason := freeFee(fees, ticket.AdmissionItemID, ticket.RegistrationTypeID)
			if reason != "" {
				return nil, nil
			}
			fee = free
		}
		if lowest != nil && lowest.Currency != fee.Currency {
			return nil, nil
		}
		if lowest == nil || fee.AmountMinor < lowest.AmountMinor {
			lowest = &fee
		}
	}
	return lowest, nil
}

// Major is the fee in major units, such as 10.5 for 1050 US cents.
func (f Fee) Major() float64 {
	return float64(f.AmountMinor) / math.Pow10(isoMinorDigits[f.Currency])
}

// PublicContent is the public content of a Cvent event, for a caller that has
// read the event itself and must show its venue as the public page does.
func PublicContent(e *cvent.Event) PublicEvent { return publicContent(e) }

// publicContent copies the public fields of a Cvent event.
func publicContent(e *cvent.Event) PublicEvent {
	v := e.Venue
	content := PublicEvent{Name: e.Name, Start: e.StartDate, End: e.EndDate, Timezone: e.Timezone,
		City: v.City, Country: v.Country, VenueName: v.Name, Description: plainText(e.Description),
		RegistrationCloses: e.RegistrationCloses}
	// An address needs a street: a city alone is already shown as the city.
	if v.Address1 != "" {
		var parts []string
		for _, part := range []string{v.Address1, v.Address2, v.City,
			strings.TrimSpace(v.RegionCode + " " + v.PostalCode), v.Country} {
			if part = strings.TrimSpace(part); part != "" {
				parts = append(parts, part)
			}
		}
		content.VenueAddress = strings.Join(parts, ", ")
	}
	if u, err := url.Parse(e.SummaryURL); err == nil && u.Scheme == "https" && u.Host != "" {
		content.WebsiteURL = e.SummaryURL
	}
	return content
}
