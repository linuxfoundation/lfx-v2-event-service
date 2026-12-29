// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package companycodes

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/snowflake"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
)

// Cvent events of the account's list.
const (
	openID       = "aaaaaaaa-0000-4000-8000-000000000001"
	testID       = "aaaaaaaa-0000-4000-8000-000000000002"
	closedID     = "aaaaaaaa-0000-4000-8000-000000000003"
	tableTestID  = "aaaaaaaa-0000-4000-8000-000000000004"
	twoClaimsID  = "aaaaaaaa-0000-4000-8000-000000000005"
	twoEventsAID = "aaaaaaaa-0000-4000-8000-000000000006"
	twoEventsBID = "aaaaaaaa-0000-4000-8000-000000000007"
	unlistedID   = "aaaaaaaa-0000-4000-8000-000000000008"
	open2ID      = "aaaaaaaa-0000-4000-8000-000000000009"
	sharedAID    = "aaaaaaaa-0000-4000-8000-00000000000a"
	sharedBID    = "aaaaaaaa-0000-4000-8000-00000000000b"
)

// accountCvent is a fakeCvent with the account's event list, counting reads.
type accountCvent struct {
	*fakeCvent
	list  []cvent.EventListing
	reads atomic.Int32
}

func (a *accountCvent) ListEvents(context.Context) ([]cvent.EventListing, error) {
	a.reads.Add(1)
	return a.list, nil
}

type eventTable []snowflake.EventMapping

func (e eventTable) EventMappings(context.Context) ([]snowflake.EventMapping, error) { return e, nil }

type platformFixture struct {
	*fixture
	account  *accountCvent
	resolver *registration.Resolver
	eventMap *registration.EventMap
}

// newPlatformFixture has a configured test event, "configured", and the
// platform's event table and the account's event list, neither read yet.
func newPlatformFixture(t *testing.T) *platformFixture {
	t.Helper()
	regs, err := config.ParseRegistrations(true, `{
		"configured": {"enabled": false, "cvent_event_id": "`+cventID+`"},
		"configuredNoCvent": {"enabled": false}}`)
	require.NoError(t, err)
	f := newFixture(t)
	f.cvent.status = "Active"
	account := &accountCvent{fakeCvent: f.cvent, list: []cvent.EventListing{
		{ID: cventID, Status: "Active", Test: true},
		{ID: openID, Status: "Active"},
		{ID: testID, Status: "Active", Test: true},
		{ID: closedID, Status: "Completed"},
		{ID: tableTestID, Status: "Active"},
		{ID: twoClaimsID, Status: "Active"},
		{ID: twoEventsAID, Status: "Active"},
		{ID: twoEventsBID, Status: "Completed"},
		{ID: open2ID, Status: "Active"},
		{ID: sharedAID, Status: "Active", LinkCode: "f0f0f0"},
		{ID: sharedBID, Status: "Active", LinkCode: "f0f0f0"},
	}}
	resolver := registration.NewResolver(regs, account)
	eventMap := resolver.MapEvents(eventTable{
		{EventUID: "lfOpen", CventEventID: openID},
		{EventUID: "lfTest", CventEventID: testID},
		{EventUID: "lfClosed", CventEventID: closedID},
		{EventUID: "lfTableTest", CventEventID: tableTestID, Test: true},
		{EventUID: "lfClaim1", CventEventID: twoClaimsID},
		{EventUID: "lfClaim2", CventEventID: twoClaimsID},
		{EventUID: "lfTwoEvents", CventEventID: twoEventsAID},
		{EventUID: "lfTwoEvents", CventEventID: twoEventsBID},
		{EventUID: "lfUnlisted", CventEventID: unlistedID},
		{EventUID: "lfSharedLink", CventEventID: sharedAID},
		// The configured Cvent event under another LFX ID.
		{EventUID: "lfOtherName", CventEventID: cventID},
		// The table does not outrank the configuration.
		{EventUID: "configuredNoCvent", CventEventID: open2ID},
	})
	f.codes = New(f.codes.store, regs, account).WithPlatformEvents(resolver)
	f.codes.now = func() time.Time { return f.now }
	return &platformFixture{fixture: f, account: account, resolver: resolver, eventMap: eventMap}
}

// load reads the table and the list, as the background loops do.
func (f *platformFixture) load(t *testing.T) {
	t.Helper()
	require.NoError(t, f.eventMap.Refresh(t.Context()))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); f.resolver.RunEventList(ctx) }()
	require.Eventually(t, func() bool {
		_, ok := f.resolver.ActiveCventEvent("lfOpen")
		return ok
	}, 5*time.Second, 10*time.Millisecond)
	cancel()
	<-done
}

func requestFor(event, key string) Request {
	r := request(key)
	r.EventUID = event
	return r
}

func TestCodesForAnEventThePlatformMapsToAnActiveCventEvent(t *testing.T) {
	f := newPlatformFixture(t)
	f.load(t)
	ctx := context.Background()

	bad := requestFor("lfUnmapped", "bad")
	bad.Value = 0
	_, err := f.codes.Create(ctx, bad)
	assert.ErrorIs(t, err, ErrNotAvailable, "404 before the body is judged")

	code := f.create(t, requestFor("lfOpen", "k1"))
	assert.Equal(t, openID, f.cvent.created[0].EventID)
	codes, err := f.codes.List(ctx, "lfOpen")
	require.NoError(t, err)
	require.Len(t, codes, 1)
	got, err := f.codes.Get(ctx, "lfOpen", company, code.UID)
	require.NoError(t, err)
	assert.Equal(t, code.Code, got.Code)

	empty := newPlatformFixture(t)
	empty.load(t)
	codes, err = empty.codes.List(ctx, "lfOpen")
	require.NoError(t, err)
	assert.Empty(t, codes)
	assert.EqualValues(t, 1, f.account.reads.Load(), "no request read the list")
}

func TestNoCodesForAnEventThePlatformCannotName(t *testing.T) {
	f := newPlatformFixture(t)
	f.load(t)
	ctx := context.Background()
	for _, event := range []string{"lfTest", "lfClosed", "lfTableTest", "lfClaim1", "lfClaim2",
		"lfTwoEvents", "lfUnlisted", "lfUnmapped", "lfOtherName", "lfopen", "lfSharedLink"} {
		_, err := f.codes.Create(ctx, requestFor(event, "k1"))
		assert.ErrorIs(t, err, ErrNotAvailable, event)
		_, err = f.codes.List(ctx, event)
		assert.ErrorIs(t, err, ErrNotAvailable, event)
		_, err = f.codes.Get(ctx, event, company, "0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b")
		assert.ErrorIs(t, err, ErrNotFound, event)
	}
	// A configured event without a Cvent event stays unavailable, whatever
	// the table says.
	_, err := f.codes.Create(ctx, requestFor("configuredNoCvent", "k1"))
	assert.ErrorIs(t, err, ErrNotAvailable)
	_, err = f.codes.List(ctx, "configuredNoCvent")
	assert.ErrorIs(t, err, ErrNotAvailable)
	assert.Empty(t, f.cvent.created)
	assert.Empty(t, f.cvent.linked)
	assert.EqualValues(t, 1, f.account.reads.Load())
}

func TestAConfiguredEventIsUnchangedByThePlatform(t *testing.T) {
	f := newPlatformFixture(t)
	// Served before anything is read, though Cvent marks it a test event.
	f.create(t, requestFor("configured", "k1"))
	assert.Equal(t, cventID, f.cvent.created[0].EventID)
	assert.Zero(t, f.account.reads.Load())
}

func TestARequestNeverReadsTheEventList(t *testing.T) {
	f := newPlatformFixture(t)
	require.NoError(t, f.eventMap.Refresh(t.Context()))

	_, err := f.codes.Create(context.Background(), requestFor("lfOpen", "k1"))
	assert.ErrorIs(t, err, ErrNotAvailable, "nothing until the list is read")
	_, err = f.codes.List(context.Background(), "lfOpen")
	assert.ErrorIs(t, err, ErrNotAvailable)
	assert.Zero(t, f.account.reads.Load())
}

func TestCodesAreStillReadOnceTheEventIsNoLongerIssuedFor(t *testing.T) {
	f := newPlatformFixture(t)
	f.load(t)
	ctx := context.Background()
	code := f.create(t, requestFor("lfOpen", "k1"))

	// A restart after the event closed, or before the list is read again.
	f.codes.platform = nil

	codes, err := f.codes.List(ctx, "lfOpen")
	require.NoError(t, err)
	assert.Len(t, codes, 1)
	_, err = f.codes.Get(ctx, "lfOpen", company, code.UID)
	require.NoError(t, err)
	assert.Equal(t, code.Code, f.create(t, requestFor("lfOpen", "k1")).Code, "a replay")
	changed := requestFor("lfOpen", "k1")
	changed.Capacity = 6
	_, err = f.codes.Create(ctx, changed)
	assert.ErrorIs(t, err, ErrConflict)
	_, err = f.codes.Create(ctx, requestFor("lfOpen", "k2"))
	assert.ErrorIs(t, err, ErrNotAvailable)
	assert.Len(t, f.cvent.created, 1)
}

func TestNoCodeForAnEventCventSaysHasClosedSinceTheListWasRead(t *testing.T) {
	f := newPlatformFixture(t)
	f.load(t)
	f.cvent.status = "Completed"

	_, err := f.codes.Create(context.Background(), requestFor("lfOpen", "k1"))

	assert.ErrorIs(t, err, ErrNotAvailable)
	assert.Empty(t, f.cvent.created)
	assert.Empty(t, f.cvent.linked)
}

func TestAPendingCodeIsNotFinishedByARequestOnceTheEventIsNoLongerIssuedFor(t *testing.T) {
	f := newPlatformFixture(t)
	f.load(t)
	req := requestFor("lfOpen", "k1")
	req.AdmissionItemIDs = []string{itemA}
	f.cvent.linkErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	_, err := f.codes.Create(context.Background(), req)
	require.ErrorIs(t, err, ErrUnavailable)

	f.codes.platform, f.cvent.linkErr = nil, nil
	_, err = f.codes.Create(context.Background(), req)

	assert.ErrorIs(t, err, ErrUnavailable)
	assert.Len(t, f.cvent.linked, 1, "nothing more written to Cvent")
}

func TestAPendingCodeIsNotFinishedAfterARemapOrAClose(t *testing.T) {
	for name, change := range map[string]func(*platformFixture){
		"remapped": func(f *platformFixture) { f.codes.platform = remapped(open2ID) },
		"closed":   func(f *platformFixture) { f.cvent.status = "Completed" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newPlatformFixture(t)
			f.load(t)
			req := requestFor("lfOpen", "k1")
			req.AdmissionItemIDs = []string{itemA}
			f.cvent.linkErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
			_, err := f.codes.Create(context.Background(), req)
			require.ErrorIs(t, err, ErrUnavailable)

			f.cvent.linkErr = nil
			change(f)
			_, err = f.codes.Create(context.Background(), req)

			assert.ErrorIs(t, err, ErrUnavailable)
			assert.Len(t, f.cvent.linked, 1, "nothing more written to Cvent")
		})
	}
}

// remapped names one Cvent event for every event.
type remapped string

func (r remapped) ActiveCventEvent(string) (string, bool) { return string(r), true }

// statesRead records which Cvent events' discounts are read.
type statesRead struct {
	*fakeCvent
	events []string
}

func (s *statesRead) ListDiscountStates(ctx context.Context, eventID string) ([]cvent.DiscountState, error) {
	s.events = append(s.events, eventID)
	return s.fakeCvent.ListDiscountStates(ctx, eventID)
}

func TestARemappedEventsCodesAreCountedOnTheirOwnCventEvent(t *testing.T) {
	f := newFixture(t)
	f.cvent.status = "Active"
	counted := &statesRead{fakeCvent: f.cvent}
	f.codes.cvent = counted
	for i, id := range []string{openID, closedID} {
		f.codes.platform = remapped(id)
		req := requestFor("lfMoved", []string{"k1", "k2"}[i])
		req.CompanyUID = []string{company, other}[i]
		f.create(t, req)
	}

	require.NoError(t, f.codes.Count(context.Background()))

	assert.ElementsMatch(t, []string{openID, closedID}, counted.events)
}
