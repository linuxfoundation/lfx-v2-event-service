// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

// eventLister serves the fake Cvent's accepted attendees of an event, each
// with its contact's sourceId, as Cvent's event attendee list does.
type eventLister struct {
	w     *fakeWriter
	calls atomic.Int32
	// events are the Cvent events listed, in order.
	events []string
	err    error
	// listed runs after the list is read.
	listed func()
}

func (l *eventLister) ListEventAttendees(_ context.Context, eventID string) ([]cvent.Attendee, error) {
	l.calls.Add(1)
	l.events = append(l.events, eventID)
	if l.err != nil {
		return nil, l.err
	}
	if l.listed != nil {
		defer l.listed()
	}
	l.w.mu.Lock()
	defer l.w.mu.Unlock()
	var out []cvent.Attendee
	for _, a := range l.w.byID {
		if !strings.EqualFold(a.EventID, eventID) || a.Status != "Accepted" {
			continue
		}
		for _, c := range l.w.contacts {
			if c.ID == a.ContactID {
				a.ContactSourceID = c.SourceID
			}
		}
		out = append(out, a)
	}
	slices.SortFunc(out, func(a, b cvent.Attendee) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

// withSync turns on the daily sync, with the harness's store sharing claims.
func (h *harness) withSync() *eventLister {
	l := &eventLister{w: h.writer}
	h.r.attendees, h.r.syncClaims = l, h.store
	return l
}

func TestTheSyncLinksARegistrationWhoseWebhookWasMissed(t *testing.T) {
	h := newHarness(t)
	l := h.withSync()
	h.madeInCventFor(someoneElse, nil)
	calls := h.writer.calls.Load()

	require.NoError(t, h.r.SyncCventRegistrations(context.Background()))

	assert.EqualValues(t, 1, l.calls.Load(), "the event's attendees are listed once")
	assert.Equal(t, calls+2, h.writer.calls.Load(), "then the attendee and its contact are read, as for a webhook")
	assert.Equal(t, 0, h.writer.creates(), "nothing is written to Cvent")
	a, err := h.store.ByAttendee(context.Background(), madeInCvent)
	require.NoError(t, err)
	assert.Equal(t, attempts.OriginCvent, a.Origin)
	assert.Equal(t, someoneElse, a.Principal)
	assert.Equal(t, attempts.StateConfirmed, a.State)
}

func TestTheSyncLinksARegistrationToTheEventAnAliasNames(t *testing.T) {
	h := newHarness(t)
	// The alias sorts first, so the sync reaches it first.
	regs, err := config.ParseRegistrations(false, `{
		"a-event-slug": {"enabled": false, "cvent_event_id": "`+cventEventID+`", "alias_of": "lfx-id"},
		"lfx-id": {"enabled": false, "cvent_event_id": "`+cventEventID+`"}}`)
	require.NoError(t, err)
	l := &eventLister{w: h.writer}
	r := NewRegistrar(NewTickets(regs, h.reader), h.writer, h.store, WithCventSync(l, h.store))
	h.madeInCventFor(someoneElse, nil)

	require.NoError(t, r.SyncCventRegistrations(context.Background()))

	assert.EqualValues(t, 1, l.calls.Load(), "the Cvent event is listed once")
	a, err := h.store.ByAttendee(context.Background(), madeInCvent)
	require.NoError(t, err)
	assert.Equal(t, "lfx-id", a.EventUID, "not the alias")

	h.advance(syncClaimInterval)
	l.err = errors.New("boom")
	assert.EqualError(t, r.SyncCventRegistrations(context.Background()), "syncing event lfx-id: boom",
		"reported under the event the alias names")
}

func TestAnEventIsSyncedOnceADayWhicheverReplicaRuns(t *testing.T) {
	h := newHarness(t)
	l := h.withSync()
	other := NewRegistrar(h.r.tickets, h.writer, h.store, WithCventSync(l, h.store))
	ctx := context.Background()

	require.NoError(t, h.r.SyncCventRegistrations(ctx))
	require.NoError(t, other.SyncCventRegistrations(ctx))
	require.NoError(t, h.r.SyncCventRegistrations(ctx))
	assert.EqualValues(t, 1, l.calls.Load(), "claimed by the first replica for the day")

	h.advance(syncClaimInterval)
	require.NoError(t, other.SyncCventRegistrations(ctx))
	assert.EqualValues(t, 2, l.calls.Load(), "due again the next day")
}

func TestTheSyncReadsNothingForAttendeesItCannotOrNeedNotLink(t *testing.T) {
	h := newHarness(t)
	h.withSync()
	// Already held here: a registration made through LFX.
	h.register(t, "key-1")
	h.inCvent(nil)
	// Not linkable: contacts without an LFID, or whose sourceId cannot be one.
	for i, sourceID := range []string{"", "has space", "a:b"} {
		id := "e" + strings.Repeat("0", 7) + "-0000-4000-8000-00000000000" + string(rune('1'+i))
		contact := "c" + strings.Repeat("0", 7) + "-0000-4000-8000-00000000000" + string(rune('1'+i))
		h.inCvent(func(a *cvent.Attendee) { a.ID, a.ContactID, a.ReferenceID = id, contact, "" })
		h.writer.mu.Lock()
		h.writer.contacts = append(h.writer.contacts, cvent.Contact{ID: contact, SourceID: sourceID})
		h.writer.mu.Unlock()
	}
	calls := h.writer.calls.Load()

	require.NoError(t, h.r.SyncCventRegistrations(context.Background()))

	assert.Equal(t, calls, h.writer.calls.Load(), "only the list was read")
}

func TestTheSyncSkipsALinkedRegistrationAndRelinksAReinstatedOne(t *testing.T) {
	h := newHarness(t)
	h.withSync()
	ctx := context.Background()
	h.madeInCventFor(someoneElse, nil)
	require.Equal(t, WebhookLinked, h.external(t, "InviteeOrGuestAccepted"))
	first, err := h.store.ByAttendee(ctx, madeInCvent)
	require.NoError(t, err)
	calls := h.writer.calls.Load()

	require.NoError(t, h.r.SyncCventRegistrations(ctx))
	assert.Equal(t, calls, h.writer.calls.Load(), "a linked registration is held here")

	h.inCvent(func(at *cvent.Attendee) { at.ID, at.ContactID, at.Status = madeInCvent, cventOnly, "Cancelled" })
	require.Equal(t, WebhookReconciled, h.external(t, "InviteeOrGuestCancelled"))
	h.inCvent(func(at *cvent.Attendee) { at.ID, at.ContactID, at.ReferenceID = madeInCvent, cventOnly, "" })
	h.advance(syncClaimInterval)

	require.NoError(t, h.r.SyncCventRegistrations(ctx))

	again, err := h.store.ByAttendee(ctx, madeInCvent)
	require.NoError(t, err)
	assert.NotEqual(t, first.UID, again.UID, "reinstated in Cvent with its webhook missed: linked again")
	assert.Equal(t, attempts.StateConfirmed, again.State)
}

func TestTheSyncLeavesADuplicateToTheEventsTeam(t *testing.T) {
	h := newHarness(t)
	h.withSync()
	h.register(t, "key-1")
	h.madeInCventFor(lfid, nil)

	require.NoError(t, h.r.SyncCventRegistrations(context.Background()))

	_, err := h.store.ByAttendee(context.Background(), madeInCvent)
	assert.ErrorIs(t, err, attempts.ErrNotFound, "the person already holds a registration for the event")
}

func TestTheSyncStopsAWeekAfterTheEventEnds(t *testing.T) {
	h := newHarness(t)
	l := h.withSync()
	h.madeInCventFor(someoneElse, nil)
	h.reader.event.EndDate = time.Now().Add(-confirmedCheckAfterEnd - time.Hour).UTC().Format(time.RFC3339)

	require.NoError(t, h.r.SyncCventRegistrations(context.Background()))

	assert.Zero(t, l.calls.Load())
	h.reader.event.EndDate = time.Now().Add(-confirmedCheckAfterEnd + time.Hour).UTC().Format(time.RFC3339)
	h.r.rs.ended = map[string]eventEnd{}
	h.advance(syncClaimInterval)
	require.NoError(t, h.r.SyncCventRegistrations(context.Background()))
	assert.EqualValues(t, 1, l.calls.Load(), "still synced in the week after the end")
}

func TestTheSyncCoversEveryEventWithItsOwnCventEvent(t *testing.T) {
	h := newHarness(t)
	const lookupOnly, shared, own, aliased = "b1b1b1b1-0000-4000-8000-000000000001", "b2b2b2b2-0000-4000-8000-000000000002",
		"b3b3b3b3-0000-4000-8000-000000000003", "b4b4b4b4-0000-4000-8000-000000000004"
	regs, err := config.ParseRegistrations(false, `{
		"lfx-lookup-only": {"enabled": false, "cvent_event_id": "`+lookupOnly+`"},
		"lfx-shared-a": {"enabled": false, "cvent_event_id": "`+shared+`"},
		"lfx-shared-b": {"enabled": false, "cvent_event_id": "`+shared+`"},
		"lfx-own": {"enabled": false, "cvent_event_id": "`+own+`"},
		"lfx-aliased": {"enabled": false, "cvent_event_id": "`+aliased+`"},
		"lfx-aliased-slug": {"enabled": false, "cvent_event_id": "`+aliased+`", "alias_of": "lfx-aliased"},
		"lfx-no-cvent": {"enabled": false}}`)
	require.NoError(t, err)
	l := &eventLister{w: h.writer}
	r := NewRegistrar(NewTickets(regs, h.reader), h.writer, h.store, WithCventSync(l, h.store))

	require.NoError(t, r.SyncCventRegistrations(context.Background()))

	assert.Equal(t, []string{aliased, lookupOnly, own}, l.events,
		"native registration on or not; a Cvent event shared by two LFX events cannot be linked; "+
			"one with an alias is listed once")
}

func TestTheSyncIsOffWithoutWebhooksAndWhileTheQuotaIsPaused(t *testing.T) {
	h := newHarness(t)
	h.madeInCventFor(someoneElse, nil)
	ctx := context.Background()
	require.NoError(t, h.r.SyncCventRegistrations(ctx), "not turned on: nothing to do")

	l := h.withSync()
	h.r.quota.Pause(ctx, time.Now().Add(time.Hour))
	require.NoError(t, h.r.SyncCventRegistrations(ctx))
	assert.Zero(t, l.calls.Load())
	_, err := h.store.ByAttendee(ctx, madeInCvent)
	assert.ErrorIs(t, err, attempts.ErrNotFound)
}

func TestASyncThatHitsTheQuotaPausesBackgroundReads(t *testing.T) {
	h := newHarness(t)
	l := h.withSync()
	l.err = &cvent.Error{Reason: cvent.ReasonQuotaExhausted, Status: 429}

	err := h.r.SyncCventRegistrations(context.Background())

	assert.NoError(t, err, "the quota is not a failure to report")
	assert.True(t, h.r.paused())
}

func TestAFailedListIsReportedAndRetriedTheNextDay(t *testing.T) {
	h := newHarness(t)
	l := h.withSync()
	l.err = errors.New("boom")
	ctx := context.Background()

	err := h.r.SyncCventRegistrations(ctx)

	assert.ErrorContains(t, err, "syncing event "+eventUID)
	l.err = nil
	require.NoError(t, h.r.SyncCventRegistrations(ctx))
	assert.EqualValues(t, 1, l.calls.Load(), "the claim is kept: not retried within the day")
}

func TestTheSyncStopsAfterFailedLinksInARow(t *testing.T) {
	h := newHarness(t)
	h.withSync()
	h.linkable(reconcileMaxFailures + 1)
	h.writer.readErr = errors.New("cvent down")
	calls := h.writer.calls.Load()

	err := h.r.SyncCventRegistrations(context.Background())

	assert.ErrorContains(t, err, "sync stopped after 3 failed links in a row")
	assert.Equal(t, calls+reconcileMaxFailures, h.writer.calls.Load(), "one failed read each, then it stops")
}

// failingReads fails reading the given attendees, each read counted.
type failingReads struct {
	*fakeWriter
	fail map[string]bool
}

func (f failingReads) GetAttendee(ctx context.Context, id string) (*cvent.Attendee, error) {
	if f.fail[id] {
		f.calls.Add(1)
		return nil, errors.New("cvent down")
	}
	return f.fakeWriter.GetAttendee(ctx, id)
}

// linkable adds attendees made in Cvent, each with its own contact carrying
// an LFID, and returns their IDs in the order the list gives them.
func (h *harness) linkable(n int) []string {
	var ids []string
	for i := range n {
		id := "f" + strings.Repeat("0", 7) + "-0000-4000-8000-00000000000" + string(rune('1'+i))
		contact := "d" + strings.Repeat("0", 7) + "-0000-4000-8000-00000000000" + string(rune('1'+i))
		h.inCvent(func(a *cvent.Attendee) { a.ID, a.ContactID, a.ReferenceID = id, contact, "" })
		h.writer.mu.Lock()
		h.writer.contacts = append(h.writer.contacts, cvent.Contact{ID: contact, SourceID: someoneElse})
		h.writer.mu.Unlock()
		ids = append(ids, id)
	}
	return ids
}

func TestALinkBetweenFailuresRestartsTheCount(t *testing.T) {
	h := newHarness(t)
	ids := h.linkable(5)
	fail := map[string]bool{ids[0]: true, ids[1]: true, ids[3]: true, ids[4]: true}
	l := &eventLister{w: h.writer}
	r := NewRegistrar(h.r.tickets, failingReads{h.writer, fail}, h.store, WithCventSync(l, h.store))

	require.NoError(t, r.SyncCventRegistrations(context.Background()), "never 3 failed links in a row")

	a, err := h.store.ByAttendee(context.Background(), ids[2])
	require.NoError(t, err)
	assert.Equal(t, attempts.StateConfirmed, a.State)
}

func TestTheQuotaRunningOutMidSyncStopsItQuietly(t *testing.T) {
	h := newHarness(t)
	h.withSync()
	h.linkable(3)
	h.writer.readErr = &cvent.Error{Reason: cvent.ReasonQuotaExhausted, Status: 429}
	calls := h.writer.calls.Load()

	err := h.r.SyncCventRegistrations(context.Background())

	assert.NoError(t, err, "the quota is not a failure to report")
	assert.True(t, h.r.paused())
	assert.Equal(t, calls+1, h.writer.calls.Load(), "no read after the quota ran out")
}

func TestReconciliationRunsTheSync(t *testing.T) {
	h := newHarness(t)
	h.withSync()
	h.madeInCventFor(someoneElse, nil)
	h.r.rs.interval, h.r.rs.startDelay = 10*time.Millisecond, 0
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.r.RunReconciliation(ctx); close(done) }()

	assert.Eventually(t, func() bool {
		_, err := h.store.ByAttendee(context.Background(), madeInCvent)
		return err == nil
	}, 5*time.Second, 10*time.Millisecond, "the scan at start syncs the missed registration")
	cancel()
	<-done
}

func TestAQuotaPausedByAnotherReplicaMidSyncStopsItQuietly(t *testing.T) {
	h := newHarness(t)
	l := h.withSync()
	h.linkable(2)
	ctx := context.Background()
	l.listed = func() { h.r.quota.Pause(ctx, time.Now().Add(time.Hour)) }
	calls := h.writer.calls.Load()

	err := h.r.SyncCventRegistrations(ctx)

	assert.NoError(t, err, "the quota is not a failure to report")
	assert.Equal(t, calls, h.writer.calls.Load(), "no read while the quota is paused")
}

func TestACventEventThatIsGoneIsNotAFailure(t *testing.T) {
	h := newHarness(t)
	l := h.withSync()
	h.reader.eventErr = &cvent.Error{Reason: cvent.ReasonNotFound, Status: 404}

	require.NoError(t, h.r.SyncCventRegistrations(context.Background()))

	assert.Zero(t, l.calls.Load())
}

func TestADuplicateIsReadAgainEachDay(t *testing.T) {
	h := newHarness(t)
	h.withSync()
	h.register(t, "key-1")
	h.madeInCventFor(lfid, nil)
	require.NoError(t, h.r.SyncCventRegistrations(context.Background()))
	h.advance(syncClaimInterval)
	calls := h.writer.calls.Load()

	require.NoError(t, h.r.SyncCventRegistrations(context.Background()))

	assert.Equal(t, calls+2, h.writer.calls.Load(), "nothing records it, so its attendee and contact are read again")
}

func TestTheSyncNeverLinksAGuest(t *testing.T) {
	h := newHarness(t)
	h.withSync()
	// As if Cvent listed the guest's contact with its sourceId, which it does not.
	h.madeInCventFor(someoneElse, func(a *cvent.Attendee) { a.Guest = true })
	calls := h.writer.calls.Load()

	require.NoError(t, h.r.SyncCventRegistrations(context.Background()))

	assert.Equal(t, calls, h.writer.calls.Load(), "a guest costs no read")
	_, err := h.store.ByAttendee(context.Background(), madeInCvent)
	assert.ErrorIs(t, err, attempts.ErrNotFound)
}
