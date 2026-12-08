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

	a, recorded, err := s.recordExternal(ctx, external("A1B2C3D4-0000-4000-8000-000000000009"))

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
	first, _, err := s.recordExternal(ctx, external("a1b2c3d4-0000-4000-8000-000000000009"))
	require.NoError(t, err)
	messages := b.messages(t)

	again, recorded, err := s.recordExternal(ctx, external("A1B2C3D4-0000-4000-8000-000000000009"))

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

	_, _, err := s.recordExternal(ctx, external("a1b2c3d4-0000-4000-8000-000000000009"))

	require.ErrorIs(t, err, ErrReservationHeld)
	assert.Equal(t, messages, b.messages(t), "nothing written, no pointer left behind")

	cancel(t, s, native.UID)
	a, recorded, err := s.recordExternal(ctx, external("a1b2c3d4-0000-4000-8000-000000000009"))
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
		_, _, err := s.recordExternal(context.Background(), e)
		assert.ErrorIs(t, err, ErrInvalidRequest, name)
	}
}

func TestARegistrationReinstatedInCventIsLinkedAgain(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)
	first, _, err := s.recordExternal(ctx, external("a1b2c3d4-0000-4000-8000-000000000009"))
	require.NoError(t, err)
	_, err = s.MarkCancelled(ctx, first.UID)
	require.NoError(t, err)

	again, recorded, err := s.recordExternal(ctx, external("a1b2c3d4-0000-4000-8000-000000000009"))

	require.NoError(t, err)
	assert.True(t, recorded)
	assert.NotEqual(t, first.UID, again.UID)
	assert.Equal(t, StateConfirmed, again.State)
	found, err := s.ByAttendee(ctx, "a1b2c3d4-0000-4000-8000-000000000009")
	require.NoError(t, err)
	assert.Equal(t, again.UID, found.UID, "later webhooks find the new attempt")
}

func TestLinkingAgainRepairsWhatAFailureLeftOut(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)
	a, _, err := s.recordExternal(ctx, external("a1b2c3d4-0000-4000-8000-000000000009"))
	require.NoError(t, err)
	require.NoError(t, s.forgetPointer(ctx, s.attendeeKey("a1b2c3d4-0000-4000-8000-000000000009")))
	require.NoError(t, s.forgetPointer(ctx, publishPrefix+a.UID))

	_, recorded, err := s.recordExternal(ctx, external("a1b2c3d4-0000-4000-8000-000000000009"))

	require.NoError(t, err)
	assert.False(t, recorded)
	found, err := s.ByAttendee(ctx, "a1b2c3d4-0000-4000-8000-000000000009")
	require.NoError(t, err)
	assert.Equal(t, a.UID, found.UID, "indexed again")
	assert.Equal(t, []string{a.UID}, s.marked(t, publishPrefix), "marked for publication again")
}

func TestALinkWaitsForAnAttemptOnTheSameContactToRecordItsAttendee(t *testing.T) {
	ctx := context.Background()
	b := newBucket(t)()
	s := newStore(t, b, nil)
	creating(t, s, "key-1")
	messages := b.messages(t)
	e := external("a1b2c3d4-0000-4000-8000-000000000009")

	e.ContactID = "CONTACT-1"
	_, _, err := s.recordExternal(ctx, e)
	require.ErrorIs(t, err, ErrAttendeePending, "the registration may be that attempt's own")

	e.ContactID = "contact-2"
	_, _, err = s.recordExternal(ctx, e)
	require.ErrorIs(t, err, ErrReservationHeld, "on another contact it is a second registration")
	assert.Equal(t, messages, b.messages(t), "nothing written")
}

func TestALinkOnTheContactOfAnAttemptThatRecordedItsAttendeeIsADuplicate(t *testing.T) {
	s := newStore(t, newBucket(t)(), nil)
	awaiting(t, s, "key-1", "attendee-1")
	e := external("a1b2c3d4-0000-4000-8000-000000000009")
	e.ContactID = "contact-1"

	_, _, err := s.recordExternal(context.Background(), e)

	require.ErrorIs(t, err, ErrReservationHeld, "that attempt's attendee is another one")
}

// recordExternal links e as a webhook does, having seen the attendee just
// before.
func (s *Store) recordExternal(ctx context.Context, e External) (*Attempt, bool, error) {
	seen, err := s.SeenAttendee(ctx, e.AttendeeID)
	if err != nil {
		return nil, false, err
	}
	return s.RecordExternal(ctx, e, seen)
}

func TestAnUnlinkedRegistrationLeavesNothingWithThePerson(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	s := newStore(t, newBucket(t)(), c)
	a, _, err := s.recordExternal(ctx, external("a1b2c3d4-0000-4000-8000-000000000009"))
	require.NoError(t, err)
	published(t, s, a.UID)

	require.NoError(t, s.Unlink(ctx, a.UID))

	_, err = s.Get(ctx, a.UID)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = s.ByAttendee(ctx, "a1b2c3d4-0000-4000-8000-000000000009")
	require.ErrorIs(t, err, ErrNotFound, "the attendee can be linked to the person now on its contact")
	exported, err := s.Export(ctx, principal, "lfx-event")
	require.NoError(t, err)
	assert.Empty(t, exported)
	assert.Empty(t, s.marked(t, publishPrefix))
	c.Advance(PublishLease)
	due, err := s.claimDue(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{a.UID}, due, "its document and access are deleted")
	_, err = s.Claim(ctx, request("key-1"))
	require.NoError(t, err, "the reservation is released")

	require.NoError(t, s.Unlink(ctx, a.UID), "unlinking again changes nothing")
	assert.Empty(t, s.indexed(t), "its attendee index entry is gone")
}

func TestAnUnlinkedRegistrationIsNotPublished(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)
	a, _, err := s.recordExternal(ctx, external("a1b2c3d4-0000-4000-8000-000000000009"))
	require.NoError(t, err)
	require.Equal(t, []string{a.UID}, s.marked(t, publishPrefix))

	require.NoError(t, s.Unlink(ctx, a.UID))

	assert.Empty(t, s.marked(t, publishPrefix))
	assert.Empty(t, s.marked(t, unpublishPrefix), "nothing was sent")
}

func TestOnlyARegistrationMadeInCventIsUnlinked(t *testing.T) {
	s := newStore(t, newBucket(t)(), nil)
	a := awaiting(t, s, "key-1", "attendee-1")

	require.ErrorIs(t, s.Unlink(context.Background(), a.UID), ErrInvalidTransition)

	_, err := s.Get(context.Background(), a.UID)
	require.NoError(t, err)
}

func TestALinkFromReadsMadeBeforeAChangeIsRefused(t *testing.T) {
	ctx := context.Background()
	const id = "a1b2c3d4-0000-4000-8000-000000000009"
	t.Run("the registration was cancelled meanwhile", func(t *testing.T) {
		b := newBucket(t)()
		s := newStore(t, b, nil)
		a, _, err := s.recordExternal(ctx, external(id))
		require.NoError(t, err)
		_, err = s.MarkCancelled(ctx, a.UID)
		require.NoError(t, err)
		seen, err := s.SeenAttendee(ctx, id)
		require.NoError(t, err)
		// Another replica records something for the attendee while this
		// one reads Cvent.
		_, err = s.MarkCancelled(ctx, a.UID)
		require.NoError(t, err)
		_, err = s.RecordReconciliation(ctx, a.UID)
		require.NoError(t, err)
		messages := b.messages(t)

		_, _, err = s.RecordExternal(ctx, external(id), seen)

		require.ErrorIs(t, err, ErrStaleRead, "not reinstated from reads that may predate the cancellation")
		assert.Equal(t, messages, b.messages(t), "nothing written")
	})
	t.Run("another person's link was cancelled meanwhile", func(t *testing.T) {
		b := newBucket(t)()
		s := newStore(t, b, nil)
		other := external(id)
		other.Principal = "asmith"
		first, _, err := s.recordExternal(ctx, other)
		require.NoError(t, err)
		seen, err := s.SeenAttendee(ctx, id)
		require.NoError(t, err)
		_, err = s.MarkCancelled(ctx, first.UID)
		require.NoError(t, err)

		_, _, err = s.RecordExternal(ctx, external(id), seen)

		require.ErrorIs(t, err, ErrStaleRead, "Cvent may since show the attendee cancelled")
	})
	t.Run("another replica linked it meanwhile", func(t *testing.T) {
		b := newBucket(t)()
		s := newStore(t, b, nil)
		seen, err := s.SeenAttendee(ctx, id)
		require.NoError(t, err)
		other := external(id)
		other.Principal = "asmith"
		_, _, err = s.recordExternal(ctx, other)
		require.NoError(t, err)
		messages := b.messages(t)

		_, _, err = s.RecordExternal(ctx, external(id), seen)

		require.ErrorIs(t, err, ErrStaleRead)
		assert.Equal(t, messages, b.messages(t))
	})
}

func TestAnAttendeeLinkedToSomeoneElseIsNotLinkedAgain(t *testing.T) {
	ctx := context.Background()
	const id = "a1b2c3d4-0000-4000-8000-000000000009"
	s := newStore(t, newBucket(t)(), nil)
	other := external(id)
	other.Principal = "asmith"
	first, _, err := s.recordExternal(ctx, other)
	require.NoError(t, err)

	_, _, err = s.recordExternal(ctx, external(id))
	require.ErrorIs(t, err, ErrLinkedElsewhere, "until reconciliation finds it no longer theirs")

	_, err = s.MarkCancelled(ctx, first.UID)
	require.NoError(t, err)
	a, recorded, err := s.recordExternal(ctx, external(id))
	require.NoError(t, err)
	assert.True(t, recorded)
	assert.Equal(t, principal, a.Principal)
}

func TestUnlinkingRemovesTheEarlierLinksOfTheAttendeeToo(t *testing.T) {
	ctx := context.Background()
	c := &clock{now: retentionStart}
	s := newStore(t, newBucket(t)(), c)
	const id = "a1b2c3d4-0000-4000-8000-000000000009"
	native := confirmed(t, s, "key-1", "lfx-event")
	_, err := s.MarkCancelled(ctx, native.UID)
	require.NoError(t, err)
	first, _, err := s.recordExternal(ctx, external(id))
	require.NoError(t, err)
	published(t, s, first.UID)
	_, err = s.MarkCancelled(ctx, first.UID)
	require.NoError(t, err)
	reinstated, recorded, err := s.recordExternal(ctx, external(id))
	require.NoError(t, err)
	require.True(t, recorded)
	published(t, s, reinstated.UID)

	require.NoError(t, s.Unlink(ctx, reinstated.UID))

	for _, uid := range []string{first.UID, reinstated.UID} {
		_, err = s.Get(ctx, uid)
		require.ErrorIs(t, err, ErrNotFound, "no link of the attendee is kept for them")
	}
	exported, err := s.Export(ctx, principal, "lfx-event")
	require.NoError(t, err)
	require.Len(t, exported, 1)
	assert.Equal(t, native.UID, exported[0].UID, "their own history stays")
	c.Advance(PublishLease)
	due, err := s.claimDue(ctx)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{first.UID, reinstated.UID}, due, "both documents and accesses are deleted")
}
