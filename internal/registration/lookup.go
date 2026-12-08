// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"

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
}

// NewLookup returns a Lookup reading the given configuration and Cvent.
func NewLookup(events *config.Registrations, reader LookupReader) *Lookup {
	return &Lookup{events: events, cvent: reader, metrics: newMetrics(nil)}
}

// Accepted returns the person's accepted registration for the event. The
// person is matched by their LFID on a contact's sourceId first, then by the
// email in their token (Dec 8 decision; this match is for reading only).
// Only an Accepted attendee with a confirmation number counts. It fails with
// config.ErrEventNotConfigured for an event without a Cvent event,
// ErrNoAcceptedRegistration when nothing matches, and an *UpstreamError when
// Cvent cannot be read.
func (l *Lookup) Accepted(ctx context.Context, who Registrant, eventUID string) (*Accepted, error) {
	cventEventID, ok := l.events.CventEventID(eventUID)
	if !ok {
		return nil, config.ErrEventNotConfigured
	}
	ctx, done := l.metrics.measure(ctx, opRegistrationRead)
	defer done()

	contacts, err := l.candidates(ctx, who)
	if err != nil {
		return nil, &UpstreamError{Err: err}
	}
	for _, c := range contacts {
		attendees, err := l.cvent.ListAttendeesForContact(ctx, cventEventID, c.contact.ID)
		if err != nil {
			return nil, &UpstreamError{Err: err}
		}
		i := slices.IndexFunc(attendees, func(a cvent.Attendee) bool {
			return strings.EqualFold(a.Status, acceptedStatus) && a.ConfirmationNumber != "" &&
				cvent.SameID(a.EventID, cventEventID)
		})
		if i < 0 {
			continue
		}
		event, err := l.cvent.GetEvent(ctx, cventEventID)
		if err != nil {
			return nil, &UpstreamError{Err: err}
		}
		slog.InfoContext(ctx, "accepted registration found", "event_uid", eventUID, "matched_by", c.rule,
			"contacts_found", len(contacts))
		return accepted(attendees[i], event), nil
	}
	slog.InfoContext(ctx, "no accepted registration", "event_uid", eventUID, "contacts_found", len(contacts))
	return nil, ErrNoAcceptedRegistration
}

type candidate struct {
	contact cvent.Contact
	// rule is how the contact was matched, safe to log.
	rule string
}

// candidates lists the contacts carrying the LFID, then those with the email,
// most recently modified first, without repeats and at most
// maxContactsChecked.
func (l *Lookup) candidates(ctx context.Context, who Registrant) ([]candidate, error) {
	var out []candidate
	add := func(contacts []cvent.Contact, rule string) {
		for _, c := range contacts {
			if !slices.ContainsFunc(out, func(o candidate) bool { return cvent.SameID(o.contact.ID, c.ID) }) {
				out = append(out, candidate{contact: c, rule: rule})
			}
		}
	}
	if who.Principal != "" {
		bySource, err := l.cvent.ListContactsBySourceID(ctx, who.Principal)
		if err != nil {
			return nil, err
		}
		add(bySource, "source_id")
	}
	if strings.TrimSpace(who.Email) != "" {
		byEmail, err := l.cvent.ListContactsByEmail(ctx, who.Email)
		if err != nil {
			return nil, err
		}
		slices.SortStableFunc(byEmail, func(a, b cvent.Contact) int { return strings.Compare(b.LastModified, a.LastModified) })
		add(byEmail, "email")
	}
	if len(out) > maxContactsChecked {
		out = out[:maxContactsChecked]
	}
	return out, nil
}

func accepted(a cvent.Attendee, event *cvent.Event) *Accepted {
	ticket := a.AdmissionItemName
	if ticket == "" {
		ticket = a.RegistrationTypeName
	}
	return &Accepted{
		ConfirmationNumber: a.ConfirmationNumber,
		AttendeeName:       strings.TrimSpace(strings.TrimSpace(a.FirstName) + " " + strings.TrimSpace(a.LastName)),
		TicketName:         ticket,
		Event:              *event,
	}
}
