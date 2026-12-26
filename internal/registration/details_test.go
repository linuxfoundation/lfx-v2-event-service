// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

// detailsReader answers one event's read with event or err.
type detailsReader struct {
	event cvent.Event
	err   error
	reads int
}

func (f *detailsReader) GetEvent(context.Context, string) (*cvent.Event, error) {
	f.reads++
	if f.err != nil {
		return nil, f.err
	}
	e := f.event
	return &e, nil
}

func (f *detailsReader) ListEvents(context.Context) ([]cvent.EventListing, error) { return nil, nil }

// detailsResolver is a resolver over one event and its alias, on a clock the
// test moves.
func detailsResolver(t *testing.T, reader EventReader) (*Resolver, *time.Time) {
	t.Helper()
	regs, err := config.ParseRegistrations(true, `{
		"event": {"enabled": false, "cvent_event_id": "`+resolveA+`"},
		"slug": {"enabled": false, "cvent_event_id": "`+resolveA+`", "alias_of": "event"}
	}`)
	require.NoError(t, err)
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	r := NewResolver(regs, reader)
	r.now = func() time.Time { return now }
	return r, &now
}

func TestDetailsAreReadOnceADayAndKeptThroughFailures(t *testing.T) {
	reader := &detailsReader{event: cvent.Event{Name: "Event", StartDate: "s", EndDate: "e", Timezone: "UTC",
		Status: "Active", LinkCode: "abc123", Venue: cvent.Venue{Name: "Hall", City: "Oslo"}}}
	r, now := detailsResolver(t, reader)
	ctx := context.Background()
	want := EventDetails{Name: "Event", StartDate: "s", EndDate: "e", Timezone: "UTC", Status: "Active",
		VenueName: "Hall", VenueCity: "Oslo"}

	_, ok := r.Details(resolveA)
	assert.False(t, ok)
	r.refreshDetails(ctx)
	got, ok := r.Details(resolveA)
	require.True(t, ok)
	assert.Equal(t, want, got)
	assert.Equal(t, 1, reader.reads, "one read for the event and its alias")

	// The link code came with the details: no request reads the event, even
	// as the next refresh falls due.
	*now = now.Add(detailsTTL)
	id, err := r.ByLinkCode(ctx, "abc123")
	require.NoError(t, err)
	assert.Equal(t, "event", id.EventUID)
	assert.Equal(t, 1, reader.reads)

	reader.err = errors.New("cvent is down")
	r.refreshDetails(ctx)
	assert.Equal(t, 2, reader.reads)
	got, _ = r.Details(resolveA)
	assert.Equal(t, want, got, "a failed read keeps the last good details")

	r.refreshDetails(ctx)
	assert.Equal(t, 2, reader.reads, "not tried again at once")
	*now = now.Add(linkCodeRetry)
	reader.err = &cvent.Error{Reason: cvent.ReasonNotFound}
	r.refreshDetails(ctx)
	assert.Equal(t, 3, reader.reads)
	got, _ = r.Details(resolveA)
	assert.Equal(t, want, got)

	*now = now.Add(linkCodeRetry)
	r.refreshDetails(ctx)
	assert.Equal(t, 3, reader.reads, "an event Cvent does not have waits a day")
}

func TestDetailsNeverReadStayMissing(t *testing.T) {
	r, _ := detailsResolver(t, &detailsReader{err: errors.New("cvent is down")})
	r.refreshDetails(context.Background())
	_, ok := r.Details(resolveA)
	assert.False(t, ok)
}

func TestRunDetailsReadsAtOnceAndStops(t *testing.T) {
	r, _ := detailsResolver(t, &detailsReader{event: cvent.Event{Name: "Event"}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.RunDetails(ctx) }()
	require.Eventually(t, func() bool { _, ok := r.Details(resolveA); return ok }, time.Second, time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("RunDetails did not stop")
	}
}

// A request's read that started before the background one, and ends after it,
// does not put its older link code back.
func TestAnOlderRequestReadDoesNotOverwriteTheRefresh(t *testing.T) {
	for name, older := range map[string]error{"older answer": nil, "older failure": errors.New("cvent is down")} {
		t.Run(name, func(t *testing.T) {
			requests := &eventReader{codes: map[string]string{resolveA: "old111"},
				errs: map[string]error{resolveA: older}, reads: map[string]int{}}
			gate := requests.hold()
			r, _ := detailsResolver(t, requests)
			r.ReadDetailsWith(&detailsReader{event: cvent.Event{Name: "Event", LinkCode: "new222"}})
			ctx := context.Background()

			_, read := r.linkCode(ctx, resolveA)
			require.NotNil(t, read)
			r.refreshDetails(ctx)
			close(gate)
			<-read.done

			assert.Equal(t, "new222", read.entry.code)
			entry, again := r.linkCode(ctx, resolveA)
			assert.Equal(t, "new222", entry.code)
			assert.Nil(t, again)
		})
	}
}

// While the background read keeps failing, a link code read before is served
// without requests reading the event alongside it.
func TestFailingRefreshesKeepTheLinkCodeOffTheRequestPath(t *testing.T) {
	reader := &detailsReader{event: cvent.Event{Name: "Event", LinkCode: "abc123"}}
	r, now := detailsResolver(t, reader)
	ctx := context.Background()
	r.refreshDetails(ctx)

	reader.err = errors.New("cvent is down")
	*now = now.Add(detailsTTL)
	for range 3 {
		r.refreshDetails(ctx)
		*now = now.Add(2 * detailsLinkCodeGrace)
		r.refreshDetails(ctx)
		entry, read := r.linkCode(ctx, resolveA)
		assert.Equal(t, "abc123", entry.code)
		assert.Nil(t, read)
	}
}
