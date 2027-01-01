// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/website"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// ErrEventNotServed means no event this service serves matches.
var ErrEventNotServed = errors.New("event is not served")

// ErrEventAmbiguous means several events claim the key, so which one was
// meant cannot be told. It is ErrEventNotServed.
var ErrEventAmbiguous = fmt.Errorf("several events have the key: %w", ErrEventNotServed)

// InCventError means the event is one of the Cvent account's, but no event
// this service serves: the client sends the person to its Cvent
// registration page. It is ErrEventNotServed.
type InCventError struct {
	CventEventID string
	// RegistrationURL is the event's Cvent registration page, empty when
	// Cvent has none.
	RegistrationURL string
	// EventUID is the LFX event ID the platform's event table maps the
	// Cvent event to, empty when it maps none or the map is off.
	EventUID string
}

func (e *InCventError) Error() string { return ErrEventNotServed.Error() }

// Is makes an InCventError match ErrEventNotServed.
func (e *InCventError) Is(target error) bool { return target == ErrEventNotServed }

// opEventResolve labels the Cvent reads that learn events' link codes.
const opEventResolve = "event_resolve"

// opEventDetails labels the background Cvent reads of events' details.
const opEventDetails = "event_details"

const (
	// linkCodeTTL is how long an event's link code is used before it is read
	// again. Cvent keeps an event's links, so a day is plenty.
	linkCodeTTL = 24 * time.Hour
	// linkCodeRetry is how long a failed read waits before it is tried
	// again, so a Cvent outage costs at most one read a minute per event.
	linkCodeRetry = time.Minute
	// eventListTTL is how long the Cvent account's event list is used
	// before it is read again, so an event created in Cvent is found
	// within a quarter of an hour.
	eventListTTL = 15 * time.Minute
	// eventListReadTimeout bounds one read of the event list, every page
	// of it.
	eventListReadTimeout = time.Minute
)

// EventReader is the part of the Cvent client the resolver uses.
type EventReader interface {
	GetEvent(ctx context.Context, eventID string) (*cvent.Event, error)
	ListEvents(ctx context.Context) ([]cvent.EventListing, error)
}

// EventLister reads the Cvent account's event list.
type EventLister interface {
	ListEvents(ctx context.Context) ([]cvent.EventListing, error)
}

// Identity is how an event is served: the key the service serves it under
// and its Cvent event, empty when it has none.
type Identity struct {
	EventUID     string
	CventEventID string
}

// Resolver finds the event the service serves for a Cvent event ID, a Cvent
// web link code or a configured key, such as a slug kept as an alias. Only
// configured events are served; aliases resolve to the event they name. A
// Cvent event ID or link code no configured event has is looked up in the
// Cvent account's event list, so the client can send the person to the
// event's Cvent registration page.
type Resolver struct {
	events  *config.Registrations
	cvent   EventReader
	metrics *metrics
	// timeout bounds a request's wait for link codes, so it answers within
	// the server's write deadline.
	timeout time.Duration
	// readTimeout bounds one read of an event's link code.
	readTimeout time.Duration
	now         func() time.Time

	mu sync.Mutex
	// codes holds each configured Cvent event's link code, by lower-case
	// Cvent event ID.
	codes map[string]linkCodeEntry
	// reads are the link code reads in flight, by lower-case Cvent event ID.
	reads map[string]*linkCodeRead
	// lister reads the event list; the reader, unless ListWith set another.
	lister EventLister
	// listTimeout bounds one read of the event list.
	listTimeout time.Duration
	// list is the Cvent account's event list, as last read.
	list eventList
	// listRead is the event list read in flight.
	listRead *eventListRead
	// listLifetime ends the list reads when the background loop stops; nil
	// without the loop.
	listLifetime context.Context
	// eventMap is the platform's LFX to Cvent event mapping; nil when off.
	eventMap *EventMap
	// detailsReader reads events' details in the background; the reader,
	// unless ReadDetailsWith set another.
	detailsReader EventGetter
	// details holds each configured Cvent event's details as last read, and
	// detailsDue when it is read next, both by lower-case Cvent event ID.
	details    map[string]EventDetails
	detailsDue map[string]time.Time
	// publicReader reads public event content in the background, hosts the
	// events' projects; public holds each open event's content as last read,
	// publicDue when it is read next and publicWait how long the last failed
	// read waited, all by event UID.
	publicReader PublicReader
	hosts        HostReader
	public       map[string]publicEntry
	publicDue    map[string]time.Time
	publicWait   map[string]time.Duration
	// pageProjects finds the projects of events no one configured, when
	// every open event has a public page; pages holds each one's public
	// host, by LFX event ID, and pagesRead says they were looked for once.
	pageProjects PageProjects
	pages        map[string]pageHost
	pagesRead    bool
	// website reads the events website's list, when its slugs and images are
	// added to public pages. websiteCopy and websiteDue are RunWebsite's
	// alone; websiteEvents holds what the website adds, by Cvent event ID,
	// websiteSlugs the Cvent event each slug names, and websiteRead says a
	// copy of the list was matched.
	website       WebsiteReader
	websiteCopy   []website.Event
	websiteDue    time.Time
	websiteEvents map[string]websiteEvent
	websiteSlugs  map[string]string
	websiteStats  matchStats
	websiteRead   bool
	// noWebsiteDescriptions keeps Cvent's description; descriptions is the
	// count of sources last logged, RunWebsite's alone.
	noWebsiteDescriptions bool
	descriptions          descriptionStats
	websiteNoLogos        bool
}

// eventList is the Cvent account's event list, by lower-case event ID and
// by link code.
type eventList struct {
	byID   map[string]cvent.EventListing
	byCode map[string][]cvent.EventListing
	// read says the list was read at least once.
	read bool
	// readAt is when the list was last read whole.
	readAt time.Time
	// next is when the list is read again.
	next time.Time
}

// eventListRead is one read of the event list, joined by every request that
// needs it while it runs.
type eventListRead struct {
	done chan struct{}
	list eventList
	err  error
}

type linkCodeEntry struct {
	code string
	// read says Cvent was read for the event at least once; code may still
	// be empty, when the event has no web link.
	read bool
	// next is when the event is read again.
	next time.Time
	// refreshes counts the background reads stored here, so a request's
	// read that started before one does not overwrite it.
	refreshes int
}

// linkCodeRead is one read of an event's link code, joined by every request
// that needs it while it runs.
type linkCodeRead struct {
	done  chan struct{}
	entry linkCodeEntry
	err   error
}

// NewResolver returns a Resolver over the configuration. Without a Cvent
// reader, link codes are never resolved.
func NewResolver(events *config.Registrations, reader EventReader) *Resolver {
	r := &Resolver{events: events, cvent: reader, metrics: newMetrics(nil), timeout: formReadTimeout,
		readTimeout: formReadTimeout, now: time.Now, codes: map[string]linkCodeEntry{},
		reads: map[string]*linkCodeRead{}, public: map[string]publicEntry{}, publicDue: map[string]time.Time{},
		publicWait: map[string]time.Duration{}, pages: map[string]pageHost{}, listTimeout: eventListReadTimeout,
		details: map[string]EventDetails{}, detailsDue: map[string]time.Time{}}
	if reader != nil {
		r.lister = reader
		r.detailsReader = reader
	}
	return r
}

// ListWith reads the event list with lister, such as a client paced apart
// from requests, since the list is several requests. Without a Cvent
// reader the list is never read, lister or not.
func (r *Resolver) ListWith(lister EventLister) *Resolver {
	if lister != nil {
		r.lister = lister
	}
	return r
}

// MapEvents names the LFX event ID of an event not served, when the
// platform's event table, read from source, maps its Cvent event. It returns
// the map, to be refreshed by the caller: the resolver creates the map it
// uses, so a map that is read is always the one the resolver answers from.
func (r *Resolver) MapEvents(source EventMappingSource) *EventMap {
	r.eventMap = newEventMap(source)
	return r.eventMap
}

// ByCventEventID resolves a Cvent event ID, in either case, from the
// configuration. One no configured event has is looked up in the event
// list, and fails with an *InCventError when the account has it.
func (r *Resolver) ByCventEventID(ctx context.Context, cventEventID string) (Identity, error) {
	if uid, ok := r.events.EventForCvent(cventEventID); ok {
		return r.identity(uid), nil
	}
	// Configured, yet of no one event: several have it.
	if r.configured(cventEventID) {
		return Identity{}, ErrEventAmbiguous
	}
	if r.cvent == nil {
		return Identity{}, ErrEventNotServed
	}
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	list, read := r.eventList(ctx)
	key := strings.ToLower(cventEventID)
	listing, found, err := r.listed(ctx, list, read, func(l eventList) (cvent.EventListing, bool) {
		e, ok := l.byID[key]
		return e, ok
	})
	switch {
	case found:
		return r.fromList(listing)
	case err != nil:
		return Identity{}, &UpstreamError{Err: err}
	}
	return Identity{}, ErrEventNotServed
}

// ByKey resolves a configured key, such as an event's slug kept as an
// alias, to the event it is served as, or the event's slug on the events
// website, answered as its link code is. It reads only what is in memory.
func (r *Resolver) ByKey(key string) (Identity, error) {
	uid, ok := r.events.ServedAs(key)
	if ok {
		return r.identity(uid), nil
	}
	cventID, list, ok := r.aliased(key)
	listing, listed := list.byID[cventID]
	if !ok || !listed {
		return Identity{}, ErrEventNotServed
	}
	return r.fromList(listing)
}

func (r *Resolver) identity(uid string) Identity {
	cventEventID, _ := r.events.CventEventID(uid)
	return Identity{EventUID: uid, CventEventID: cventEventID}
}

// ByLinkCode resolves the code of an event's Cvent web link, the <code> of
// https://register.linuxfoundation.org/d/<code>, matched exactly, against
// the configured events' codes and the Cvent account's event list.
//
// Each configured event's code is read from Cvent once a day per replica,
// and a failed read is tried again after a minute, so the Cvent reads do not
// grow with requests: a read is never cancelled by a request, and its
// outcome is always kept. A code read before is matched at once, even while
// it is read again; the reads due run side by side, and a match ends the
// wait for the others.
//
// The event list is read alongside, at most every 15 minutes. A code only
// one event of the list has can be no other event's, so it is answered from
// the list at once, as last read or as soon as a due read ends, without
// waiting for the configured events' reads: the configured event that has
// it, or an *InCventError for an event no one configured.
//
// A code several events of the list have is not served, even when one of
// them is configured: which one the person meant cannot be told. A request
// answered from a configured code before the list was ever read cannot know.
//
// It fails with ErrEventNotServed when no event has the code, and with an
// *UpstreamError when an event whose code was never read, or the list, cannot
// be read now, or the request ends first.
func (r *Resolver) ByLinkCode(ctx context.Context, code string) (Identity, error) {
	if r.cvent == nil || !cvent.IsLinkCode(code) {
		return Identity{}, ErrEventNotServed
	}
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	find := func(l eventList) (cvent.EventListing, bool) {
		if events := l.byCode[code]; len(events) == 1 {
			return events[0], true
		}
		return cvent.EventListing{}, false
	}
	// shared says several events of the list have the code: which one the
	// person meant cannot be told, so none is served, a configured one
	// included, as with a Cvent event of several configured events.
	shared := func(l eventList) bool { return len(l.byCode[code]) > 1 }
	list, read := r.eventList(ctx)
	// latest is the list as last read, or as the due read left it once it
	// ended.
	latest := func() eventList {
		if read != nil {
			select {
			case <-read.done:
				return read.list
			default:
			}
		}
		return list
	}
	// A clash or a match in the list as last read is answered at once,
	// without waiting for the configured events' reads.
	if shared(list) {
		return Identity{}, ErrEventAmbiguous
	}
	if listing, ok := find(list); ok {
		return r.fromList(listing)
	}
	type outcome struct {
		id  Identity
		err error
	}
	configured := make(chan outcome, 1)
	go func() {
		id, err := r.byConfiguredLinkCode(ctx, code)
		configured <- outcome{id: id, err: err}
	}()
	var listRead <-chan struct{}
	if read != nil {
		listRead = read.done
	}
	for {
		select {
		case <-listRead:
			listRead = nil
			if shared(read.list) {
				return Identity{}, ErrEventAmbiguous
			}
			if listing, ok := find(read.list); ok {
				return r.fromList(listing)
			}
		case o := <-configured:
			if o.err == nil {
				if shared(latest()) {
					return Identity{}, ErrEventAmbiguous
				}
				return o.id, nil
			}
			listing, found, listErr := r.listed(ctx, list, read, find)
			switch {
			case found:
				return r.fromList(listing)
			case shared(latest()):
				return Identity{}, ErrEventAmbiguous
			case errors.Is(o.err, ErrEventNotServed) && listErr != nil:
				return Identity{}, &UpstreamError{Err: listErr}
			}
			return Identity{}, o.err
		}
	}
}

// byConfiguredLinkCode matches a link code against the configured events'
// codes, within ctx.
func (r *Resolver) byConfiguredLinkCode(ctx context.Context, code string) (Identity, error) {
	type pending struct {
		event config.CventEvent
		// known says a code was read before, so the event is not unread
		// if the request ends before the new read does.
		known bool
		read  *linkCodeRead
	}
	var waiting []pending
	var unread error
	for _, e := range r.events.CventEvents() {
		// Aliases share their event's Cvent event, and a Cvent event of
		// several events is served by none.
		if uid, ok := r.events.EventForCvent(e.CventEventID); !ok || uid != e.EventUID {
			continue
		}
		entry, read := r.linkCode(ctx, e.CventEventID)
		if entry.read && entry.code == code {
			return r.identity(e.EventUID), nil
		}
		switch {
		case read != nil:
			waiting = append(waiting, pending{event: e, known: entry.read, read: read})
		case !entry.read:
			unread = errLinkCodeUnread
		}
	}
	// Each read is taken as it ends, so a slow one does not hold up a match.
	finished := make(chan int, len(waiting))
	for i, p := range waiting {
		go func() {
			select {
			case <-p.read.done:
				finished <- i
			case <-ctx.Done():
			}
		}()
	}
	// take handles a read that ended: a match, or an event left unread.
	take := func(p pending) (Identity, bool) {
		entry := p.read.entry
		if entry.read && entry.code == code {
			return r.identity(p.event.EventUID), true
		}
		if !entry.read {
			unread = p.read.err
		}
		return Identity{}, false
	}
	taken := make([]bool, len(waiting))
	for range waiting {
		select {
		case i := <-finished:
			taken[i] = true
			if id, ok := take(waiting[i]); ok {
				return id, nil
			}
		case <-ctx.Done():
			// A read that ended as the request did still counts; one still
			// running leaves its event unread unless a code was read before.
			for i, p := range waiting {
				if taken[i] {
					continue
				}
				select {
				case <-p.read.done:
					if id, ok := take(p); ok {
						return id, nil
					}
				default:
					if !p.known {
						unread = ctx.Err()
					}
				}
			}
			return r.unmatched(unread)
		}
	}
	return r.unmatched(unread)
}

// unmatched is the outcome of a link code no event read has: unknown, or
// unavailable while an event's code could not be read.
func (r *Resolver) unmatched(unread error) (Identity, error) {
	if unread != nil {
		return Identity{}, &UpstreamError{Err: unread}
	}
	return Identity{}, ErrEventNotServed
}

// errLinkCodeUnread means an event's link code was never read and its last
// read failed less than linkCodeRetry ago.
var errLinkCodeUnread = errors.New("event link code not read yet")

// linkCode returns the Cvent event's link code entry, as last read, and,
// when it is due, the read that renews it: the one in flight, or a new one.
func (r *Resolver) linkCode(ctx context.Context, cventEventID string) (linkCodeEntry, *linkCodeRead) {
	key := strings.ToLower(cventEventID)
	r.mu.Lock()
	defer r.mu.Unlock()
	entry := r.codes[key]
	if r.now().Before(entry.next) {
		return entry, nil
	}
	if read, ok := r.reads[key]; ok {
		return entry, read
	}
	read := &linkCodeRead{done: make(chan struct{})}
	r.reads[key] = read
	refreshes := entry.refreshes
	// No request owns the read: it has its own deadline, so a request that
	// ends cannot make the next one read again.
	readCtx, done := r.metrics.measure(context.WithoutCancel(ctx), opEventResolve)
	readCtx, cancel := context.WithTimeout(readCtx, r.readTimeout)
	go func() {
		defer cancel()
		event, err := r.cvent.GetEvent(readCtx, cventEventID)
		done()
		r.mu.Lock()
		defer r.mu.Unlock()
		entry := r.codes[key]
		switch {
		case entry.refreshes != refreshes:
			// The background read stored this entry while this one ran:
			// its answer is kept.
			err = nil
		case err == nil:
			entry = linkCodeEntry{code: event.LinkCode, read: true, next: r.now().Add(linkCodeTTL)}
		case notFound(err):
			// A configured event Cvent does not have has no code; it is
			// a configuration error, not an outage.
			entry = linkCodeEntry{read: true, next: r.now().Add(linkCodeTTL)}
		default:
			// Any other failure, its own deadline included, is tried again
			// after a minute; a code read before is kept meanwhile.
			entry.next = r.now().Add(linkCodeRetry)
		}
		r.codes[key] = entry
		delete(r.reads, key)
		read.entry, read.err = entry, err
		close(read.done)
	}()
	return entry, read
}

// configured reports whether any configured event has the Cvent event.
func (r *Resolver) configured(cventEventID string) bool {
	for _, e := range r.events.CventEvents() {
		if strings.EqualFold(e.CventEventID, cventEventID) {
			return true
		}
	}
	return false
}

// fromList is the outcome of an event found in the event list: the
// configured event that has it, or an *InCventError for an Active event, the
// only status Cvent takes registrations in. A test event, an event not
// Active, or a Cvent event of several configured events, is not served.
func (r *Resolver) fromList(e cvent.EventListing) (Identity, error) {
	if uid, ok := r.events.EventForCvent(e.ID); ok {
		return r.identity(uid), nil
	}
	if r.configured(e.ID) {
		return Identity{}, ErrEventAmbiguous
	}
	if !r.openInCvent(e) {
		return Identity{}, ErrEventNotServed
	}
	uid, _ := r.eventMap.EventUID(e.ID)
	return Identity{}, &InCventError{CventEventID: e.ID, RegistrationURL: e.RegistrationURL, EventUID: uid}
}

// openInCvent says whether an event of the list no one configured takes
// registrations: Active, not a test event, and its Cvent event configured
// under no key.
func (r *Resolver) openInCvent(e cvent.EventListing) bool {
	return !e.Test && e.Status == activeEventStatus && !r.configured(e.ID)
}

// ActiveCventEvent returns the Cvent event of an LFX event that is not
// configured: the one the event map gives it, when the event list as last
// read has it, Active, not a test event and configured under no key. It reads
// only what is in memory and never calls Cvent: false until the map and the
// list are read.
func (r *Resolver) ActiveCventEvent(eventUID string) (string, bool) {
	cventEventID, ok := r.eventMap.CventEventID(eventUID)
	if !ok {
		return "", false
	}
	r.mu.Lock()
	e, ok := r.list.byID[cventEventID]
	// Which of the events sharing a link code a person means cannot be told,
	// so none of them is served, as by ByLinkCode.
	shared := len(r.list.byCode[e.LinkCode]) > 1
	r.mu.Unlock()
	if !ok || shared || !r.openInCvent(e) {
		return "", false
	}
	return e.ID, true
}

// RunEventList keeps the event list read, without a request asking for it,
// until ctx ends, so ActiveCventEvent has it. A failed read is tried again
// after two minutes, then twice as long each time up to eventListTTL. When ctx
// ends it cancels a list read in flight and waits for it, so none outlives
// the dependencies it uses.
func (r *Resolver) RunEventList(ctx context.Context) {
	if r.cvent == nil {
		return
	}
	r.mu.Lock()
	r.listLifetime = ctx
	r.mu.Unlock()
	defer r.drainEventList()
	wait := linkCodeRetry
	for {
		if r.refreshEventList(ctx) {
			wait = linkCodeRetry
		} else {
			wait = min(2*wait, eventListTTL)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// drainEventList waits for a list read in flight, one a request started
// included.
func (r *Resolver) drainEventList() {
	r.mu.Lock()
	read := r.listRead
	r.mu.Unlock()
	if read != nil {
		<-read.done
	}
}

// refreshEventList reads the event list if it is due, waits for the read and
// reports whether it did not fail.
func (r *Resolver) refreshEventList(ctx context.Context) bool {
	_, read := r.eventList(ctx)
	if read == nil {
		return true
	}
	select {
	case <-read.done:
	case <-ctx.Done():
		return true
	}
	if read.err == nil {
		return true
	}
	level := slog.LevelWarn
	if AccessDenied(read.err) {
		level = slog.LevelError
	}
	slog.Log(ctx, level, "event list not read: keeping the list read before", log.ErrKey, read.err)
	return false
}

// errEventListUnread means the event list was never read and its last read
// failed less than linkCodeRetry ago.
var errEventListUnread = errors.New("event list not read yet")

// listed finds an event in the event list with find. An event in the list
// as last read is found at once; otherwise a due read is waited for, within
// ctx. err is set when the list was never read and cannot be read now.
func (r *Resolver) listed(ctx context.Context, list eventList, read *eventListRead,
	find func(eventList) (cvent.EventListing, bool)) (cvent.EventListing, bool, error) {
	if e, ok := find(list); ok {
		return e, true, nil
	}
	if read == nil {
		if !list.read {
			return cvent.EventListing{}, false, errEventListUnread
		}
		return cvent.EventListing{}, false, nil
	}
	select {
	case <-read.done:
	case <-ctx.Done():
		// A read that ended as the request did still counts.
		select {
		case <-read.done:
		default:
			if !list.read {
				return cvent.EventListing{}, false, ctx.Err()
			}
			return cvent.EventListing{}, false, nil
		}
	}
	if !read.list.read {
		return cvent.EventListing{}, false, read.err
	}
	e, ok := find(read.list)
	return e, ok, nil
}

// eventList returns the event list, as last read, and, when it is due, the
// read that renews it: the one in flight, or a new one.
func (r *Resolver) eventList(ctx context.Context) (eventList, *eventListRead) {
	r.mu.Lock()
	defer r.mu.Unlock()
	list := r.list
	if r.now().Before(list.next) {
		return list, nil
	}
	if r.listRead != nil {
		return list, r.listRead
	}
	read := &eventListRead{done: make(chan struct{})}
	r.listRead = read
	// No request owns the read, as with link codes.
	readCtx, done := r.metrics.measure(context.WithoutCancel(ctx), opEventResolve)
	readCtx, cancel := context.WithTimeout(readCtx, r.listTimeout)
	// Only the service stopping cancels it, never a request.
	stop := func() bool { return false }
	if r.listLifetime != nil {
		stop = context.AfterFunc(r.listLifetime, cancel)
	}
	go func() {
		defer cancel()
		defer stop()
		events, err := r.lister.ListEvents(readCtx)
		done()
		r.mu.Lock()
		defer r.mu.Unlock()
		list := r.list
		switch {
		case err == nil:
			list = newEventList(events, r.now().Add(eventListTTL))
			list.readAt = r.now()
		case cvent.IsReason(err, cvent.ReasonBadResponse):
			// A list Cvent answers that cannot be read whole, such as one
			// past the page bound, would fail again at once: it waits as
			// long as a list read, keeping the list read before.
			list.next = r.now().Add(eventListTTL)
		default:
			// The list read before is kept, and the read is tried again
			// after a minute.
			list.next = r.now().Add(linkCodeRetry)
		}
		r.list = list
		r.listRead = nil
		read.list, read.err = list, err
		close(read.done)
	}()
	return list, read
}

func newEventList(events []cvent.EventListing, next time.Time) eventList {
	l := eventList{byID: make(map[string]cvent.EventListing, len(events)),
		byCode: make(map[string][]cvent.EventListing, len(events)), read: true, next: next}
	for _, e := range events {
		l.byID[strings.ToLower(e.ID)] = e
		if e.LinkCode != "" {
			l.byCode[e.LinkCode] = append(l.byCode[e.LinkCode], e)
		}
	}
	return l
}
