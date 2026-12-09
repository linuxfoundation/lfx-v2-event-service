// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

// lookupFake is Cvent as a lookup sees it.
type lookupFake struct {
	bySource  []cvent.Contact
	byEmail   []cvent.Contact
	attendees map[string][]cvent.Attendee
	event     cvent.Event
	err       error
	// emailErr fails only the email lookup.
	emailErr error
	// checked are the contacts whose attendees were read, in order.
	checked     []string
	calls       int
	emailLookup bool
	slow        bool
}

func (f *lookupFake) GetEvent(context.Context, string) (*cvent.Event, error) {
	f.calls++
	e := f.event
	return &e, f.err
}

func (f *lookupFake) ListContactsBySourceID(_ context.Context, sourceID string) ([]cvent.Contact, error) {
	f.calls++
	if sourceID != lfid {
		return nil, nil
	}
	return f.bySource, f.err
}

func (f *lookupFake) ListContactsByEmail(_ context.Context, e string) ([]cvent.Contact, error) {
	f.calls++
	f.emailLookup = true
	if f.emailErr != nil {
		return nil, f.emailErr
	}
	if e != email {
		return nil, nil
	}
	return f.byEmail, f.err
}

func (f *lookupFake) ListAttendeesForContact(ctx context.Context, _, contactID string) ([]cvent.Attendee, error) {
	f.calls++
	if f.slow {
		// A slow Cvent: the read ends only with the caller's deadline.
		<-ctx.Done()
		return nil, ctx.Err()
	}
	f.checked = append(f.checked, contactID)
	return f.attendees[contactID], nil
}

func acceptedAttendee(contact string) cvent.Attendee {
	return cvent.Attendee{ID: attendee, EventID: cventEventID, ContactID: contact, Status: "Accepted",
		ConfirmationNumber: "CONF-1", AdmissionItemName: "General Admission", RegistrationTypeName: "Attendee",
		FirstName: "Jane", LastName: "Doe"}
}

// verified is the registrant with an email the identity provider verified.
var verified = Registrant{Principal: lfid, Email: email, EmailVerified: true}

func newLookup(t *testing.T, f *lookupFake) *Lookup {
	t.Helper()
	regs, err := config.ParseRegistrations(false, `{"`+eventUID+`": {"enabled": false, "cvent_event_id": "`+cventEventID+`"}}`)
	require.NoError(t, err)
	return NewLookup(regs, f)
}

func TestAcceptedRegistrationIsFoundByLFIDFirst(t *testing.T) {
	f := &lookupFake{
		bySource: []cvent.Contact{{ID: contactID, SourceID: lfid}},
		byEmail:  []cvent.Contact{{ID: otherID, Email: email}, {ID: contactID, Email: email}},
		attendees: map[string][]cvent.Attendee{
			contactID: {acceptedAttendee(contactID)},
			otherID:   {acceptedAttendee(otherID)},
		},
		event: cvent.Event{ID: cventEventID, Name: "Test Summit", StartDate: "2027-02-02T23:00:00.000Z",
			EndDate: "2027-02-03T03:00:00.000Z", Timezone: "America/New_York",
			Venue: cvent.Venue{Name: "Convention Center", City: "Austin", Address1: "1 Main St"}},
	}

	f.emailErr = errors.New("email lookup down")

	got, err := newLookup(t, f).Accepted(context.Background(), verified, eventUID)

	require.NoError(t, err)
	assert.Equal(t, []string{contactID}, f.checked, "the LFID's contact first")
	assert.False(t, f.emailLookup, "the email is not looked up once the LFID's contact has the registration, so its failure cannot hide it")
	assert.Equal(t, &Accepted{AttendeeID: attendee, ConfirmationNumber: "CONF-1", AttendeeName: "Jane Doe",
		TicketName: "General Admission", Event: f.event}, got)
}

func TestAcceptedRegistrationFallsBackToTheEmailNewestFirst(t *testing.T) {
	f := &lookupFake{
		byEmail: []cvent.Contact{
			{ID: contactID, Email: email, LastModified: "2026-01-01T00:00:00Z"},
			{ID: otherID, Email: email, LastModified: "2026-06-01T00:00:00Z"},
		},
		attendees: map[string][]cvent.Attendee{contactID: {acceptedAttendee(contactID)}},
		event:     cvent.Event{Name: "Test Summit"},
	}

	got, err := newLookup(t, f).Accepted(context.Background(), verified, eventUID)

	require.NoError(t, err)
	assert.Equal(t, []string{otherID, contactID}, f.checked, "the most recently modified contact first")
	assert.Equal(t, "CONF-1", got.ConfirmationNumber, "a registration made on Cvent's own site is found by the verified email")
}

func TestOnlyAnAcceptedRegistrationWithAConfirmationNumberCounts(t *testing.T) {
	for name, change := range map[string]func(*cvent.Attendee){
		"pending":                func(a *cvent.Attendee) { a.Status = "Pending" },
		"cancelled":              func(a *cvent.Attendee) { a.Status = "Cancelled" },
		"no confirmation number": func(a *cvent.Attendee) { a.ConfirmationNumber = "" },
		"another event's":        func(a *cvent.Attendee) { a.EventID = "e2e2e2e2-0000-4000-8000-000000000002" },
		"no event on the record": func(a *cvent.Attendee) { a.EventID = "" },
	} {
		t.Run(name, func(t *testing.T) {
			a := acceptedAttendee(contactID)
			change(&a)
			f := &lookupFake{bySource: []cvent.Contact{{ID: contactID, SourceID: lfid}},
				attendees: map[string][]cvent.Attendee{contactID: {a}}}

			_, err := newLookup(t, f).Accepted(context.Background(), who, eventUID)

			assert.ErrorIs(t, err, ErrNoAcceptedRegistration)
		})
	}
}

func TestTicketFallsBackToTheRegistrationType(t *testing.T) {
	a := acceptedAttendee(contactID)
	a.AdmissionItemName = ""
	f := &lookupFake{bySource: []cvent.Contact{{ID: contactID, SourceID: lfid}},
		attendees: map[string][]cvent.Attendee{contactID: {a}}}

	got, err := newLookup(t, f).Accepted(context.Background(), who, eventUID)

	require.NoError(t, err)
	assert.Equal(t, "Attendee", got.TicketName)
}

func TestLookupChecksAtMostFiveContacts(t *testing.T) {
	f := &lookupFake{attendees: map[string][]cvent.Attendee{}}
	for i := range 8 {
		f.byEmail = append(f.byEmail, cvent.Contact{ID: fmt.Sprintf("c%d", i), Email: email})
	}

	_, err := newLookup(t, f).Accepted(context.Background(), verified, eventUID)

	assert.ErrorIs(t, err, ErrNoAcceptedRegistration)
	assert.Len(t, f.checked, maxContactsChecked)
}

func TestUnconfiguredEventIsNotReadFromCvent(t *testing.T) {
	f := &lookupFake{}

	_, err := newLookup(t, f).Accepted(context.Background(), who, "other-event")

	assert.ErrorIs(t, err, config.ErrEventNotConfigured)
	assert.Zero(t, f.calls)
}

func TestCventFailureIsAnUpstreamError(t *testing.T) {
	f := &lookupFake{err: errors.New("down")}

	_, err := newLookup(t, f).Accepted(context.Background(), who, eventUID)

	var upstream *UpstreamError
	assert.ErrorAs(t, err, &upstream)
}

func TestNewestLFIDContactsAreCheckedFirst(t *testing.T) {
	f := &lookupFake{attendees: map[string][]cvent.Attendee{"newest": {acceptedAttendee("newest")}}}
	for i := range 6 {
		f.bySource = append(f.bySource, cvent.Contact{ID: fmt.Sprintf("old-%d", i), SourceID: lfid,
			LastModified: fmt.Sprintf("2026-01-0%dT00:00:00Z", i+1)})
	}
	f.bySource = append(f.bySource, cvent.Contact{ID: "newest", SourceID: lfid, LastModified: "2026-06-01T00:00:00Z"})

	got, err := newLookup(t, f).Accepted(context.Background(), who, eventUID)

	require.NoError(t, err, "the newest of more than five LFID contacts is not cut off")
	assert.Equal(t, "CONF-1", got.ConfirmationNumber)
	assert.Equal(t, []string{"newest"}, f.checked)
}

func TestUnverifiedEmailIsNeverMatched(t *testing.T) {
	f := &lookupFake{byEmail: []cvent.Contact{{ID: contactID, Email: email}},
		attendees: map[string][]cvent.Attendee{contactID: {acceptedAttendee(contactID)}}}

	_, err := newLookup(t, f).Accepted(context.Background(), who, eventUID)

	assert.ErrorIs(t, err, ErrNoAcceptedRegistration)
	assert.False(t, f.emailLookup, "an email the identity provider did not verify proves nothing")
}

func TestEmailFailureAfterAnLFIDMissIsAnUpstreamError(t *testing.T) {
	f := &lookupFake{bySource: []cvent.Contact{{ID: contactID, SourceID: lfid}}, emailErr: errors.New("down"),
		attendees: map[string][]cvent.Attendee{}}

	_, err := newLookup(t, f).Accepted(context.Background(), verified, eventUID)

	var upstream *UpstreamError
	assert.ErrorAs(t, err, &upstream, "a miss is only reported once every allowed source was read")
}

func TestContactsAreCheckedOnceAndAtMostFiveAcrossBothSources(t *testing.T) {
	at := func(day int) string { return fmt.Sprintf("2026-01-%02dT00:00:00Z", day) }
	f := &lookupFake{
		bySource: []cvent.Contact{{ID: "A", LastModified: at(20)}, {ID: "B", LastModified: at(19)}},
		byEmail: []cvent.Contact{{ID: "B", LastModified: at(19)}, {ID: "C", LastModified: at(18)},
			{ID: "D", LastModified: at(17)}, {ID: "E", LastModified: at(16)}, {ID: "F", LastModified: at(15)},
			{ID: "G", LastModified: at(14)}},
		attendees: map[string][]cvent.Attendee{"G": {acceptedAttendee("G")}},
	}

	_, err := newLookup(t, f).Accepted(context.Background(), verified, eventUID)

	assert.ErrorIs(t, err, ErrNoAcceptedRegistration, "G is the sixth contact")
	assert.Equal(t, []string{"A", "B", "C", "D", "E"}, f.checked, "B once, and five in all")
}

func TestEmailIsNotLookedUpOnceFiveLFIDContactsMissed(t *testing.T) {
	f := &lookupFake{emailErr: errors.New("down"), attendees: map[string][]cvent.Attendee{}}
	for i := range maxContactsChecked {
		f.bySource = append(f.bySource, cvent.Contact{ID: fmt.Sprintf("c%d", i), SourceID: lfid})
	}

	_, err := newLookup(t, f).Accepted(context.Background(), verified, eventUID)

	assert.ErrorIs(t, err, ErrNoAcceptedRegistration, "an email lookup no contact could be checked from is not made")
	assert.False(t, f.emailLookup)
}

func TestLookupEndsWithinItsTimeout(t *testing.T) {
	f := &lookupFake{bySource: []cvent.Contact{{ID: contactID, SourceID: lfid}}, slow: true}
	l := newLookup(t, f)
	l.timeout = 50 * time.Millisecond

	start := time.Now()
	_, err := l.Accepted(context.Background(), who, eventUID)

	var upstream *UpstreamError
	assert.ErrorAs(t, err, &upstream, "a slow Cvent is unavailable, answered in time")
	assert.Less(t, time.Since(start), 2*time.Second)
}
