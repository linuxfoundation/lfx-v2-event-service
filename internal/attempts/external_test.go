// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package attempts

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func external(attendeeID string) External {
	return External{Principal: principal, EventUID: "lfx-event", AttendeeID: attendeeID,
		ContactID: "contact-9", AdmissionItemID: "item-9", ConfirmationNumber: "CVENT123"}
}

func TestARegistrationMadeInCventIsLinkedToItsRegistrant(t *testing.T) {
	ctx := context.Background()
	b := newBucket(t)()
	s := newStore(t, b, nil)

	a, recorded, err := s.RecordExternal(ctx, external("A1B2C3D4-0000-4000-8000-000000000009"))

	require.NoError(t, err)
	assert.True(t, recorded)
	assert.Equal(t, StateConfirmed, a.State)
	assert.Equal(t, OriginCvent, a.Origin)
	assert.Equal(t, principal, a.Principal)
	assert.Equal(t, "lfx-event", a.EventUID)
	assert.Equal(t, "item-9", a.AdmissionItemID)
	assert.Equal(t, "contact-9", a.ContactID)
	assert.Equal(t, "a1b2c3d4-0000-4000-8000-000000000009", a.AttendeeID, "as webhooks name it")
	assert.Equal(t, "CVENT123", a.ConfirmationNumber)

	found, err := s.ByAttendee(ctx, "a1b2c3d4-0000-4000-8000-000000000009")
	require.NoError(t, err)
	assert.Equal(t, a.UID, found.UID, "later webhooks find it")
	assert.Equal(t, []string{a.UID}, s.marked(t, publishPrefix), "published for the registrant")
	_, err = s.Claim(ctx, request("key-1"))
	var busy *BusyError
	require.ErrorAs(t, err, &busy, "it holds the reservation: no second registration here")
	assert.Equal(t, a.UID, busy.Attempt.UID)
	exported, err := s.Export(ctx, principal, "lfx-event")
	require.NoError(t, err)
	require.Len(t, exported, 1)
	assert.Equal(t, OriginCvent, exported[0].Origin)

	raw, err := b.Get(ctx, s.recordKey(principal, "lfx-event"))
	require.NoError(t, err)
	assert.NotContains(t, string(raw.Value()), "CVENT123", "the confirmation number is sealed")
	assert.NotContains(t, string(raw.Value()), principal)
}

func TestLinkingTheSameAttendeeAgainChangesNothing(t *testing.T) {
	ctx := context.Background()
	b := newBucket(t)()
	s := newStore(t, b, nil)
	first, _, err := s.RecordExternal(ctx, external("a1b2c3d4-0000-4000-8000-000000000009"))
	require.NoError(t, err)
	messages := b.messages(t)

	again, recorded, err := s.RecordExternal(ctx, external("A1B2C3D4-0000-4000-8000-000000000009"))

	require.NoError(t, err)
	assert.False(t, recorded)
	assert.Equal(t, first.UID, again.UID)
	assert.Equal(t, messages, b.messages(t), "nothing written")
}

func TestARegistrationMadeInCventIsNotLinkedWhileAnotherHoldsTheReservation(t *testing.T) {
	ctx := context.Background()
	b := newBucket(t)()
	s := newStore(t, b, nil)
	native := awaiting(t, s, "key-1", "attendee-1")
	messages := b.messages(t)

	_, _, err := s.RecordExternal(ctx, external("a1b2c3d4-0000-4000-8000-000000000009"))

	require.ErrorIs(t, err, ErrReservationHeld)
	assert.Equal(t, messages, b.messages(t), "nothing written, no pointer left behind")

	cancel(t, s, native.UID)
	a, recorded, err := s.RecordExternal(ctx, external("a1b2c3d4-0000-4000-8000-000000000009"))
	require.NoError(t, err)
	assert.True(t, recorded, "a released registration does not block it")
	assert.NotEqual(t, native.UID, a.UID)
}

func TestAnIncompleteExternalRegistrationIsRefused(t *testing.T) {
	s := newStore(t, newBucket(t)(), nil)
	for name, change := range map[string]func(*External){
		"principal":    func(e *External) { e.Principal = " " },
		"event":        func(e *External) { e.EventUID = "" },
		"attendee":     func(e *External) { e.AttendeeID = "" },
		"confirmation": func(e *External) { e.ConfirmationNumber = "" },
	} {
		e := external("a1b2c3d4-0000-4000-8000-000000000009")
		change(&e)
		_, _, err := s.RecordExternal(context.Background(), e)
		assert.ErrorIs(t, err, ErrInvalidRequest, name)
	}
}
