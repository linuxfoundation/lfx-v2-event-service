// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

// ErrNoAcceptedRegistration means the person has no accepted registration
// with a confirmation number for the event.
var ErrNoAcceptedRegistration = errors.New("no accepted registration")

// maxContactsChecked bounds the contacts whose attendees are read for one
// lookup, so a widely shared email cannot make it read Cvent without end.
const maxContactsChecked = 5

// opRegistrationRead labels the Cvent calls of a lookup.
const opRegistrationRead = "registration_read"

// LookupReader is the part of the Cvent client a lookup uses.
type LookupReader interface {
	GetEvent(ctx context.Context, eventID string) (*cvent.Event, error)
	ListContactsBySourceID(ctx context.Context, sourceID string) ([]cvent.Contact, error)
	ListContactsByEmail(ctx context.Context, email string) ([]cvent.Contact, error)
	ListAttendeesForContact(ctx context.Context, eventID, contactID string) ([]cvent.Attendee, error)
}

// Accepted is a person's accepted Cvent registration for an event. The
// confirmation number admits them at check-in and the name is personal data:
// neither is logged or stored.
type Accepted struct {
	AttendeeID         string
	ConfirmationNumber string
	AttendeeName       string
	TicketName         string
	Event              cvent.Event
}

// Lookup finds a person's accepted registration for an event in Cvent,
// wherever it was made: natively or on Cvent's own site.
type Lookup struct {
	events  *config.Registrations
	cvent   LookupReader
	metrics *metrics
	// timeout bounds a whole lookup, its Cvent reads made one after another,
	// so it ends early enough to answer within the server's write deadline.
	timeout time.Duration
}

// NewLookup returns a Lookup reading the given configuration and Cvent.
func NewLookup(events *config.Registrations, reader LookupReader) *Lookup {
	return &Lookup{events: events, cvent: reader, metrics: newMetrics(nil), timeout: formReadTimeout}
}

// Accepted returns the person's accepted registration for the event. The
// person is matched by their LFID on a contact's sourceId first; only if
// none of those contacts has one, by their token's email, and only when the
// identity provider verified it (Dec 8 decision; this match is for reading
// only). Contacts are checked newest first, at most maxContactsChecked in
// all. Only an Accepted attendee with a confirmation number counts. It fails
// with config.ErrEventNotConfigured for an event without a Cvent event,
// ErrNoAcceptedRegistration when nothing matches, and an *UpstreamError when
// Cvent cannot be read.
func (l *Lookup) Accepted(ctx context.Context, who Registrant, eventUID string) (*Accepted, error) {
	cventEventID, ok := l.events.CventEventID(eventUID)
	if !ok {
		return nil, config.ErrEventNotConfigured
	}
	ctx, cancel := context.WithTimeout(ctx, l.timeout)
	defer cancel()
	ctx, done := l.metrics.measure(ctx, opRegistrationRead)
	defer done()

	m := &match{l: l, eventID: cventEventID}
	type source struct {
		rule string
		list func() ([]cvent.Contact, error)
	}
	sources := []source{{"source_id", func() ([]cvent.Contact, error) {
		if who.Principal == "" {
			return nil, nil
		}
		return l.cvent.ListContactsBySourceID(ctx, who.Principal)
	}}}
	if who.EmailVerified && strings.TrimSpace(who.Email) != "" {
		sources = append(sources, source{"email", func() ([]cvent.Contact, error) {
			return l.cvent.ListContactsByEmail(ctx, who.Email)
		}})
	}
	// The email is looked up only once the LFID's contacts have no
	// registration, so its failure cannot hide one they have.
	for _, src := range sources {
		if len(m.checked) >= maxContactsChecked {
			// No contact could be checked, so the lookup is not made.
			break
		}
		contacts, err := src.list()
		if err != nil {
			return nil, &UpstreamError{Err: err}
		}
		found, err := m.check(ctx, contacts)
		if err != nil {
			return nil, &UpstreamError{Err: err}
		}
		if found == nil {
			continue
		}
		event, err := l.cvent.GetEvent(ctx, cventEventID)
		if err != nil {
			return nil, &UpstreamError{Err: err}
		}
		slog.InfoContext(ctx, "accepted registration found", "event_uid", eventUID, "matched_by", src.rule,
			"contacts_checked", len(m.checked))
		return accepted(*found, event), nil
	}
	slog.InfoContext(ctx, "no accepted registration", "event_uid", eventUID, "contacts_checked", len(m.checked))
	return nil, ErrNoAcceptedRegistration
}

// match checks contacts for an accepted registration on the event, each
// contact once and at most maxContactsChecked in all.
type match struct {
	l       *Lookup
	eventID string
	checked []string
}

// check reads the attendees of the contacts not checked yet, most recently
// modified first, and returns the first accepted one.
func (m *match) check(ctx context.Context, contacts []cvent.Contact) (*cvent.Attendee, error) {
	contacts = slices.Clone(contacts)
	slices.SortStableFunc(contacts, func(a, b cvent.Contact) int { return strings.Compare(b.LastModified, a.LastModified) })
	for _, c := range contacts {
		if len(m.checked) >= maxContactsChecked {
			return nil, nil
		}
		if slices.ContainsFunc(m.checked, func(id string) bool { return cvent.SameID(id, c.ID) }) {
			continue
		}
		m.checked = append(m.checked, c.ID)
		attendees, err := m.l.cvent.ListAttendeesForContact(ctx, m.eventID, c.ID)
		if err != nil {
			return nil, err
		}
		for _, a := range attendees {
			if strings.EqualFold(a.Status, acceptedStatus) && a.ConfirmationNumber != "" &&
				cvent.SameID(a.EventID, m.eventID) {
				return &a, nil
			}
		}
	}
	return nil, nil
}

func accepted(a cvent.Attendee, event *cvent.Event) *Accepted {
	ticket := a.AdmissionItemName
	if ticket == "" {
		ticket = a.RegistrationTypeName
	}
	return &Accepted{
		AttendeeID:         a.ID,
		ConfirmationNumber: a.ConfirmationNumber,
		AttendeeName:       strings.TrimSpace(strings.TrimSpace(a.FirstName) + " " + strings.TrimSpace(a.LastName)),
		TicketName:         ticket,
		Event:              *event,
	}
}
