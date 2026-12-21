// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
)

func TestTheConfirmedRegistrationMadeHereIsFoundByItsAttendee(t *testing.T) {
	h := newHarness(t)
	a := h.confirmedRegistration(t)
	require.NotEmpty(t, a.AttendeeID)
	calls := h.writer.calls.Load()

	got, err := h.r.MadeHere(context.Background(), lfid, a.EventUID, a.AttendeeID)
	require.NoError(t, err)
	assert.Equal(t, a.UID, got.UID)

	got, err = h.r.MadeHere(context.Background(), lfid, a.EventUID, strings.ToUpper(a.AttendeeID))
	require.NoError(t, err, "Cvent writes IDs in either case")
	assert.Equal(t, a.UID, got.UID)
	assert.Equal(t, calls, h.writer.calls.Load(), "Cvent is not read")
}

func TestNoRegistrationIsFoundThatIsNotTheConfirmedOneOfThePerson(t *testing.T) {
	h := newHarness(t)
	a := h.confirmedRegistration(t)
	for name, tc := range map[string]struct{ principal, eventUID, attendeeID string }{
		"another person":            {"someone-else", a.EventUID, a.AttendeeID},
		"no person":                 {"", a.EventUID, a.AttendeeID},
		"another event":             {lfid, "another-event", a.AttendeeID},
		"an attendee not made here": {lfid, a.EventUID, "0f0e0d0c-0b0a-4908-8706-050403020100"},
		"no attendee":               {lfid, a.EventUID, " "},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := h.r.MadeHere(context.Background(), tc.principal, tc.eventUID, tc.attendeeID)
			assert.ErrorIs(t, err, ErrNotMadeHere)
			assert.Nil(t, got)
		})
	}
}

func TestARegistrationNotConfirmedHereIsNotFound(t *testing.T) {
	h := newHarness(t)
	a := h.confirmedRegistration(t)
	h.writer.cancelLag = true
	_, err := h.cancel(t, a.UID)
	require.NoError(t, err)
	_, err = h.r.MadeHere(context.Background(), lfid, a.EventUID, a.AttendeeID)
	require.NoError(t, err, "still confirmed while Cvent does not show the cancellation")
	h.writer.showCancellation(a.AttendeeID)
	h.advance(attempts.CancelRecheck)
	require.NoError(t, h.r.ReconcileUnsettled(context.Background()))
	require.Equal(t, attempts.StateCancelled, h.attempt(t, a.UID).State)

	_, err = h.r.MadeHere(context.Background(), lfid, a.EventUID, a.AttendeeID)

	assert.ErrorIs(t, err, ErrNotMadeHere, "a cancelled registration has nothing to cancel")
}

func TestARegistrationStillAwaitingCventIsNotFound(t *testing.T) {
	h := newHarness(t)
	a := h.register(t, "key-1")
	a = h.attempt(t, a.UID)
	require.NotEqual(t, attempts.StateConfirmed, a.State)
	require.NotEmpty(t, a.AttendeeID, "the attendee is recorded before Cvent shows it")

	_, err := h.r.MadeHere(context.Background(), lfid, a.EventUID, a.AttendeeID)

	assert.ErrorIs(t, err, ErrNotMadeHere)
}

func TestARegistrationIsFoundThroughAnotherKeyOfItsCventEvent(t *testing.T) {
	h := newHarness(t)
	a := h.confirmedRegistration(t)
	regs, err := config.ParseRegistrations(false, `{
		"`+eventUID+`": {"enabled": false, "cvent_event_id": "`+cventEventID+`"},
		"lfx-event-slug": {"enabled": false, "cvent_event_id": "`+strings.ToUpper(cventEventID)+`", "alias_of": "`+eventUID+`"},
		"another-event": {"enabled": false, "cvent_event_id": "0f0e0d0c-0b0a-4908-8706-050403020100"}}`)
	require.NoError(t, err)
	r := NewRegistrar(NewTickets(regs, h.reader), h.writer, h.store)

	got, err := r.MadeHere(context.Background(), lfid, "lfx-event-slug", a.AttendeeID)
	require.NoError(t, err, "the slug and the event ID are keys of one Cvent event")
	assert.Equal(t, a.UID, got.UID)

	_, err = r.MadeHere(context.Background(), lfid, "another-event", a.AttendeeID)
	assert.ErrorIs(t, err, ErrNotMadeHere)
	_, err = r.MadeHere(context.Background(), lfid, "not-configured", a.AttendeeID)
	assert.ErrorIs(t, err, ErrNotMadeHere)
}

func TestTwoKeysWithoutACventEventAreNotTheSameEvent(t *testing.T) {
	h := newHarness(t)
	a := h.confirmedRegistration(t)
	// The registration's event is no longer configured, and neither is the one asked for.
	regs, err := config.ParseRegistrations(false, `{"another-event": {"enabled": false, "cvent_event_id": "0f0e0d0c-0b0a-4908-8706-050403020100"}}`)
	require.NoError(t, err)
	r := NewRegistrar(NewTickets(regs, h.reader), h.writer, h.store)

	_, err = r.MadeHere(context.Background(), lfid, "not-configured", a.AttendeeID)

	assert.ErrorIs(t, err, ErrNotMadeHere)
}
