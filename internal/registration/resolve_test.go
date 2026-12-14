// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

const (
	resolveA = "aaaaaaaa-0000-4000-8000-000000000001"
	resolveB = "bbbbbbbb-0000-4000-8000-000000000002"
	sharedC  = "cccccccc-0000-4000-8000-000000000003"
)

// eventReader serves events' link codes, counting reads per event.
type eventReader struct {
	mu    sync.Mutex
	codes map[string]string
	errs  map[string]error
	reads map[string]int
	total atomic.Int32
	// gate, when set, holds every read until it is closed.
	gate chan struct{}
	// slow, when set, holds the reads of its events until it is closed.
	slow     chan struct{}
	slowOnes map[string]bool
}

func (f *eventReader) GetEvent(ctx context.Context, eventID string) (*cvent.Event, error) {
	f.total.Add(1)
	f.mu.Lock()
	gate := f.gate
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.mu.Lock()
	slow := f.slow != nil && f.slowOnes[eventID]
	f.mu.Unlock()
	if slow {
		<-f.slow
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads[eventID]++
	if err := f.errs[eventID]; err != nil {
		return nil, err
	}
	return &cvent.Event{ID: eventID, Name: "Event", Code: "CVENTCODE", LinkCode: f.codes[eventID]}, nil
}

func (f *eventReader) set(eventID, code string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.codes[eventID] = code
	f.errs[eventID] = err
}

// hold makes the reads that start from now on wait until the returned gate
// is closed.
func (f *eventReader) hold() chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gate = make(chan struct{})
	return f.gate
}

func (f *eventReader) readsOf(eventID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads[eventID]
}

type resolveHarness struct {
	r      *Resolver
	reader *eventReader
	clock  sync.Mutex
	now    time.Time
}

// advance moves the resolver's clock; reads still finishing may read it.
func (h *resolveHarness) advance(d time.Duration) {
	h.clock.Lock()
	defer h.clock.Unlock()
	h.now = h.now.Add(d)
}

func newResolveHarness(t *testing.T) *resolveHarness {
	t.Helper()
	regs, err := config.ParseRegistrations(true, `{
		"lfx-a": {"enabled": false, "cvent_event_id": "`+resolveA+`"},
		"a-slug": {"enabled": false, "cvent_event_id": "`+resolveA+`", "alias_of": "lfx-a"},
		"lfx-b": {"enabled": false, "cvent_event_id": "`+resolveB+`"},
		"lfx-shared-1": {"enabled": false, "cvent_event_id": "`+sharedC+`"},
		"lfx-shared-2": {"enabled": false, "cvent_event_id": "`+sharedC+`"},
		"lfx-no-cvent": {"enabled": false}}`)
	require.NoError(t, err)
	reader := &eventReader{codes: map[string]string{resolveA: "5czt8h", resolveB: "b0b0b0", sharedC: "c0c0c0"},
		errs: map[string]error{}, reads: map[string]int{}}
	h := &resolveHarness{reader: reader, now: time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)}
	h.r = NewResolver(regs, reader)
	h.r.now = func() time.Time {
		h.clock.Lock()
		defer h.clock.Unlock()
		return h.now
	}
	return h
}

func TestAnEventIsResolvedByItsCventEventIDFromTheConfigurationOnly(t *testing.T) {
	h := newResolveHarness(t)

	got, err := h.r.ByCventEventID("AAAAAAAA-0000-4000-8000-000000000001")
	require.NoError(t, err)
	assert.Equal(t, Identity{EventUID: "lfx-a", CventEventID: resolveA}, got,
		"in either case, as the event the alias names, with the configured Cvent ID")

	for _, id := range []string{sharedC, "dddddddd-0000-4000-8000-000000000004", ""} {
		_, err = h.r.ByCventEventID(id)
		assert.ErrorIs(t, err, ErrEventNotServed, "shared by two events, or not configured: %q", id)
	}
	assert.Zero(t, h.reader.total.Load(), "Cvent is never read")
}

func TestAnEventIsResolvedByAConfiguredKey(t *testing.T) {
	h := newResolveHarness(t)

	for key, want := range map[string]Identity{
		"a-slug":       {EventUID: "lfx-a", CventEventID: resolveA},
		"lfx-a":        {EventUID: "lfx-a", CventEventID: resolveA},
		"lfx-no-cvent": {EventUID: "lfx-no-cvent"},
	} {
		got, err := h.r.ByKey(key)
		require.NoError(t, err, key)
		assert.Equal(t, want, got, key)
	}
	_, err := h.r.ByKey("other-slug")
	assert.ErrorIs(t, err, ErrEventNotServed)
	assert.Zero(t, h.reader.total.Load(), "Cvent is never read")
}

func TestAnEventIsResolvedByTheCodeOfItsWebLink(t *testing.T) {
	h := newResolveHarness(t)
	ctx := context.Background()

	got, err := h.r.ByLinkCode(ctx, "5czt8h")
	require.NoError(t, err)
	assert.Equal(t, Identity{EventUID: "lfx-a", CventEventID: resolveA}, got)
	got, err = h.r.ByLinkCode(ctx, "b0b0b0")
	require.NoError(t, err)
	assert.Equal(t, "lfx-b", got.EventUID)

	for _, code := range []string{"c0c0c0", "5CZT8H", "zzzzzz", "5czt8h/4W", ""} {
		_, err = h.r.ByLinkCode(ctx, code)
		assert.ErrorIs(t, err, ErrEventNotServed, "a shared Cvent event's code, another case, unknown or malformed: %q", code)
	}
	assert.Equal(t, 1, h.reader.readsOf(resolveA), "each event is read once")
	assert.Equal(t, 1, h.reader.readsOf(resolveB))
	assert.Zero(t, h.reader.readsOf(sharedC), "a Cvent event no event is served for is never read")
}

func TestLinkCodesAreReadAgainDaily(t *testing.T) {
	h := newResolveHarness(t)
	ctx := context.Background()
	_, err := h.r.ByLinkCode(ctx, "5czt8h")
	require.NoError(t, err)

	h.reader.set(resolveA, "n3wc0d", nil)
	h.advance(linkCodeTTL - time.Second)
	_, err = h.r.ByLinkCode(ctx, "5czt8h")
	require.NoError(t, err, "the code read is used for a day")
	assert.Equal(t, 1, h.reader.readsOf(resolveA))

	h.advance(time.Second)
	_, err = h.r.ByLinkCode(ctx, "5czt8h")
	require.NoError(t, err, "then still matched while it is read again")
	got, err := h.r.ByLinkCode(ctx, "n3wc0d")
	require.NoError(t, err, "and, once read, the new code")
	assert.Equal(t, "lfx-a", got.EventUID)
	_, err = h.r.ByLinkCode(ctx, "5czt8h")
	assert.ErrorIs(t, err, ErrEventNotServed, "no longer the old one")
	assert.Equal(t, 2, h.reader.readsOf(resolveA))
}

func TestAnEventCventCannotReadIsRetriedAfterAMinute(t *testing.T) {
	h := newResolveHarness(t)
	ctx := context.Background()
	outage := &cvent.Error{Reason: cvent.ReasonServerError, Status: 503}
	h.reader.set(resolveB, "b0b0b0", outage)

	got, err := h.r.ByLinkCode(ctx, "5czt8h")
	require.NoError(t, err, "another event's code is still found")
	assert.Equal(t, "lfx-a", got.EventUID)
	_, err = h.r.ByLinkCode(ctx, "b0b0b0")
	var upstream *UpstreamError
	require.ErrorAs(t, err, &upstream, "a code that may be the unread event's is not called unknown")
	assert.Equal(t, 1, h.reader.readsOf(resolveB), "not read again within the minute")

	h.reader.set(resolveB, "b0b0b0", nil)
	h.advance(linkCodeRetry)
	got, err = h.r.ByLinkCode(ctx, "b0b0b0")
	require.NoError(t, err)
	assert.Equal(t, "lfx-b", got.EventUID)
	assert.Equal(t, 2, h.reader.readsOf(resolveB))
}

func TestAFailedReadKeepsTheCodeReadBefore(t *testing.T) {
	h := newResolveHarness(t)
	ctx := context.Background()
	_, err := h.r.ByLinkCode(ctx, "b0b0b0")
	require.NoError(t, err)

	h.reader.set(resolveB, "", &cvent.Error{Reason: cvent.ReasonServerError, Status: 503})
	h.advance(linkCodeTTL)
	got, err := h.r.ByLinkCode(ctx, "b0b0b0")
	require.NoError(t, err)
	assert.Equal(t, "lfx-b", got.EventUID)
	_, err = h.r.ByLinkCode(ctx, "zzzzzz")
	assert.ErrorIs(t, err, ErrEventNotServed, "every event has a code, so an unknown one is not served")
	assert.Equal(t, 2, h.reader.readsOf(resolveB), "retried after a minute, not on every request")
}

func TestAnEventCventDoesNotHaveHasNoCode(t *testing.T) {
	h := newResolveHarness(t)
	h.reader.set(resolveB, "", &cvent.Error{Reason: cvent.ReasonNotFound, Status: 404})

	_, err := h.r.ByLinkCode(context.Background(), "zzzzzz")
	assert.ErrorIs(t, err, ErrEventNotServed, "a configuration error, not an outage")
	_, err = h.r.ByLinkCode(context.Background(), "zzzzzz")
	assert.ErrorIs(t, err, ErrEventNotServed)
	assert.Equal(t, 1, h.reader.readsOf(resolveB), "read again only the next day")
}

func TestACallerGivingUpDoesNotCountAsAFailedRead(t *testing.T) {
	h := newResolveHarness(t)
	gate := h.reader.hold()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := h.r.ByLinkCode(ctx, "5czt8h")
	var upstream *UpstreamError
	require.ErrorAs(t, err, &upstream)

	close(gate)
	got, err := h.r.ByLinkCode(context.Background(), "5czt8h")
	require.NoError(t, err, "read at once, not after the retry wait")
	assert.Equal(t, "lfx-a", got.EventUID)
}

func TestConcurrentRequestsShareOneReadOfEachEventMadeSideBySide(t *testing.T) {
	h := newResolveHarness(t)
	gate := h.reader.hold()
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := h.r.ByLinkCode(context.Background(), "b0b0b0")
			assert.NoError(t, err)
		}()
	}
	assert.Eventually(t, func() bool { return h.reader.total.Load() == 2 }, time.Second, time.Millisecond,
		"both events are read at once, not one after the other")
	close(gate)
	wg.Wait()

	assert.EqualValues(t, 2, h.reader.total.Load(), "one read per event, however many requests")
}

func TestAKnownCodeIsMatchedWhileItIsReadAgain(t *testing.T) {
	h := newResolveHarness(t)
	ctx := context.Background()
	// An unknown code waits for every event's read.
	_, err := h.r.ByLinkCode(ctx, "zzzzzz")
	require.ErrorIs(t, err, ErrEventNotServed)

	h.advance(linkCodeTTL)
	h.r.timeout = 50 * time.Millisecond
	defer close(h.reader.hold())
	for code, uid := range map[string]string{"5czt8h": "lfx-a", "b0b0b0": "lfx-b"} {
		got, err := h.r.ByLinkCode(ctx, code)
		require.NoError(t, err, "matched at once, while Cvent is slow to read it again")
		assert.Equal(t, uid, got.EventUID)
	}
	_, err = h.r.ByLinkCode(ctx, "zzzzzz")
	assert.ErrorIs(t, err, ErrEventNotServed, "every event's code is known, so an unknown one is not served")
}

func TestASlowReadDoesNotHoldUpAMatch(t *testing.T) {
	h := newResolveHarness(t)
	h.reader.slow = make(chan struct{})
	h.reader.slowOnes = map[string]bool{resolveA: true}
	defer close(h.reader.slow)

	done := make(chan Identity, 1)
	go func() {
		got, err := h.r.ByLinkCode(context.Background(), "b0b0b0")
		assert.NoError(t, err)
		done <- got
	}()
	select {
	case got := <-done:
		assert.Equal(t, "lfx-b", got.EventUID)
	case <-time.After(5 * time.Second):
		t.Fatal("the match waited for the slow read of another event")
	}
}

func TestARequestThatEndsLeavesTheReadToTheOthers(t *testing.T) {
	h := newResolveHarness(t)
	gate := h.reader.hold()
	first, cancel := context.WithCancel(context.Background())
	failed := make(chan error, 1)
	go func() {
		_, err := h.r.ByLinkCode(first, "5czt8h")
		failed <- err
	}()
	assert.Eventually(t, func() bool { return h.reader.total.Load() == 2 }, time.Second, time.Millisecond)
	waiter := make(chan error, 1)
	go func() {
		got, err := h.r.ByLinkCode(context.Background(), "5czt8h")
		if err == nil && got.EventUID != "lfx-a" {
			err = ErrEventNotServed
		}
		waiter <- err
	}()

	cancel()
	var upstream *UpstreamError
	assert.ErrorAs(t, <-failed, &upstream, "the request that ended")
	close(gate)
	assert.NoError(t, <-waiter, "the other request still gets the read")
	assert.EqualValues(t, 2, h.reader.total.Load())
}

func TestAbortedRequestsDoNotReadCventAgain(t *testing.T) {
	h := newResolveHarness(t)
	gate := h.reader.hold()
	for range 10 {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := h.r.ByLinkCode(ctx, "5czt8h")
		var upstream *UpstreamError
		require.ErrorAs(t, err, &upstream)
	}
	close(gate)
	_, err := h.r.ByLinkCode(context.Background(), "5czt8h")
	require.NoError(t, err)
	assert.EqualValues(t, 2, h.reader.total.Load(), "one read per event")
}

func TestAReadThatRunsOutOfTimeIsRetriedAfterAMinute(t *testing.T) {
	h := newResolveHarness(t)
	h.r.readTimeout = 10 * time.Millisecond
	gate := h.reader.hold()
	defer close(gate)

	_, err := h.r.ByLinkCode(context.Background(), "5czt8h")
	var upstream *UpstreamError
	require.ErrorAs(t, err, &upstream)
	_, err = h.r.ByLinkCode(context.Background(), "5czt8h")
	require.ErrorAs(t, err, &upstream)
	assert.EqualValues(t, 2, h.reader.total.Load(), "not read again within the minute")
}

func TestWithoutCventLinkCodesAreNotServed(t *testing.T) {
	regs, err := config.ParseRegistrations(true, `{"lfx-a": {"enabled": false, "cvent_event_id": "`+resolveA+`"}}`)
	require.NoError(t, err)
	r := NewResolver(regs, nil)

	_, err = r.ByLinkCode(context.Background(), "5czt8h")
	assert.ErrorIs(t, err, ErrEventNotServed)
	got, err := r.ByCventEventID(resolveA)
	require.NoError(t, err)
	assert.Equal(t, "lfx-a", got.EventUID)
}

func TestAReadThatFailsAsTheRequestEndsLeavesItsEventUnread(t *testing.T) {
	h := newResolveHarness(t)
	_, err := h.r.ByLinkCode(context.Background(), "zzzzzz")
	require.ErrorIs(t, err, ErrEventNotServed)
	outage := &cvent.Error{Reason: cvent.ReasonServerError, Status: 503}
	for range 50 {
		// Event A was never read, and its read has just failed; the request
		// has already ended, so either branch may take the read.
		failed := &linkCodeRead{done: make(chan struct{}), err: outage}
		close(failed.done)
		h.r.mu.Lock()
		h.r.codes[resolveA] = linkCodeEntry{}
		h.r.reads[resolveA] = failed
		h.r.mu.Unlock()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := h.r.ByLinkCode(ctx, "zzzzzz")
		var upstream *UpstreamError
		require.ErrorAs(t, err, &upstream, "unavailable, not taken for an unknown code")
	}
}
