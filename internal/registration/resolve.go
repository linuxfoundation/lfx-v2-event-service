// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

// ErrEventNotServed means no event this service serves matches.
var ErrEventNotServed = errors.New("event is not served")

// opEventResolve labels the Cvent reads that learn events' link codes.
const opEventResolve = "event_resolve"

const (
	// linkCodeTTL is how long an event's link code is used before it is read
	// again. Cvent keeps an event's links, so a day is plenty.
	linkCodeTTL = 24 * time.Hour
	// linkCodeRetry is how long a failed read waits before it is tried
	// again, so a Cvent outage costs at most one read a minute per event.
	linkCodeRetry = time.Minute
)

// EventReader is the part of the Cvent client the resolver uses.
type EventReader interface {
	GetEvent(ctx context.Context, eventID string) (*cvent.Event, error)
}

// Identity is how an event is served: the key the service serves it under
// and its Cvent event, empty when it has none.
type Identity struct {
	EventUID     string
	CventEventID string
}

// Resolver finds the event the service serves for a Cvent event ID, a Cvent
// web link code or a configured key, such as a slug kept as an alias. Only
// configured events are served; aliases resolve to the event they name.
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
}

type linkCodeEntry struct {
	code string
	// read says Cvent was read for the event at least once; code may still
	// be empty, when the event has no web link.
	read bool
	// next is when the event is read again.
	next time.Time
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
	return &Resolver{events: events, cvent: reader, metrics: newMetrics(nil), timeout: formReadTimeout,
		readTimeout: formReadTimeout, now: time.Now, codes: map[string]linkCodeEntry{},
		reads: map[string]*linkCodeRead{}}
}

// ByCventEventID resolves a Cvent event ID, in either case. It reads only
// the configuration.
func (r *Resolver) ByCventEventID(cventEventID string) (Identity, error) {
	uid, ok := r.events.EventForCvent(cventEventID)
	if !ok {
		return Identity{}, ErrEventNotServed
	}
	return r.identity(uid), nil
}

// ByKey resolves a configured key, such as an event's slug kept as an
// alias, to the event it is served as. It reads only the configuration.
func (r *Resolver) ByKey(key string) (Identity, error) {
	uid, ok := r.events.ServedAs(key)
	if !ok {
		return Identity{}, ErrEventNotServed
	}
	return r.identity(uid), nil
}

func (r *Resolver) identity(uid string) Identity {
	cventEventID, _ := r.events.CventEventID(uid)
	return Identity{EventUID: uid, CventEventID: cventEventID}
}

// ByLinkCode resolves the code of an event's Cvent web link, the <code> of
// https://register.linuxfoundation.org/d/<code>, matched exactly. Each
// configured event's code is read from Cvent once a day per replica, and a
// failed read is tried again after a minute, so the Cvent reads do not grow
// with requests: a read is never cancelled by a request, and its outcome is
// always kept. The events due are read side by side. It fails with
// ErrEventNotServed when no configured event has the code, and with an
// *UpstreamError when an event whose code was never read cannot be read now,
// or the request ends first.
func (r *Resolver) ByLinkCode(ctx context.Context, code string) (Identity, error) {
	if r.cvent == nil || !cvent.IsLinkCode(code) {
		return Identity{}, ErrEventNotServed
	}
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	type pending struct {
		event config.CventEvent
		entry linkCodeEntry
		read  *linkCodeRead
	}
	var all []pending
	for _, e := range r.events.CventEvents() {
		// Aliases share their event's Cvent event, and a Cvent event of
		// several events is served by none.
		if uid, ok := r.events.EventForCvent(e.CventEventID); !ok || uid != e.EventUID {
			continue
		}
		entry, read := r.linkCode(ctx, e.CventEventID)
		all = append(all, pending{event: e, entry: entry, read: read})
	}
	var unread error
	for _, p := range all {
		entry := p.entry
		if p.read != nil {
			select {
			case <-p.read.done:
				entry = p.read.entry
				if !entry.read {
					unread = p.read.err
				}
			case <-ctx.Done():
				unread = ctx.Err()
				continue
			}
		} else if !entry.read {
			unread = errLinkCodeUnread
		}
		if entry.read && entry.code == code {
			return r.identity(p.event.EventUID), nil
		}
	}
	if unread != nil {
		return Identity{}, &UpstreamError{Err: unread}
	}
	return Identity{}, ErrEventNotServed
}

// errLinkCodeUnread means an event's link code was never read and its last
// read failed less than linkCodeRetry ago.
var errLinkCodeUnread = errors.New("event link code not read yet")

// linkCode returns the Cvent event's link code entry while it is current,
// or else the read that renews it: the one in flight, or a new one.
func (r *Resolver) linkCode(ctx context.Context, cventEventID string) (linkCodeEntry, *linkCodeRead) {
	key := strings.ToLower(cventEventID)
	r.mu.Lock()
	defer r.mu.Unlock()
	if entry, ok := r.codes[key]; ok && r.now().Before(entry.next) {
		return entry, nil
	}
	if read, ok := r.reads[key]; ok {
		return linkCodeEntry{}, read
	}
	read := &linkCodeRead{done: make(chan struct{})}
	r.reads[key] = read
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
	return linkCodeEntry{}, read
}
