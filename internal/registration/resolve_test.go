// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/snowflake"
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
	// list is the account's event list; listErr fails its reads, and
	// listGate, when set, holds them until it is closed.
	list      []cvent.EventListing
	listErr   error
	listGate  chan struct{}
	listReads atomic.Int32
}

func (f *eventReader) ListEvents(ctx context.Context) ([]cvent.EventListing, error) {
	f.listReads.Add(1)
	f.mu.Lock()
	gate := f.listGate
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	return append([]cvent.EventListing(nil), f.list...), nil
}

func (f *eventReader) setList(list []cvent.EventListing, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.list, f.listErr = list, err
}

// holdList makes the list reads that start from now on wait until the
// returned gate is closed.
func (f *eventReader) holdList() chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listGate = make(chan struct{})
	return f.listGate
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

	got, err := h.r.ByCventEventID(context.Background(), "AAAAAAAA-0000-4000-8000-000000000001")
	require.NoError(t, err)
	assert.Equal(t, Identity{EventUID: "lfx-a", CventEventID: resolveA}, got,
		"in either case, as the event the alias names, with the configured Cvent ID")

	for _, id := range []string{sharedC, "dddddddd-0000-4000-8000-000000000004", ""} {
		_, err = h.r.ByCventEventID(context.Background(), id)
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
	got, err := r.ByCventEventID(context.Background(), resolveA)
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

const (
	unservedD2 = "d2d2d2d2-0000-4000-8000-00000000000c"
	unservedD  = "dddddddd-0000-4000-8000-000000000004"
	testE      = "eeeeeeee-0000-4000-8000-000000000005"
	dupF       = "ffffffff-0000-4000-8000-000000000006"
	dupG       = "abababab-0000-4000-8000-000000000007"
	pendingH   = "cdcdcdcd-0000-4000-8000-00000000000a"
	completedI = "efefefef-0000-4000-8000-00000000000b"
)

// accountEvents is the Cvent account's event list: the configured events, an
// event no one configured, a test event, and two events sharing a code.
func accountEvents() []cvent.EventListing {
	return []cvent.EventListing{
		{ID: resolveA, LinkCode: "5czt8h"},
		{ID: resolveB, LinkCode: "b0b0b0"},
		{ID: sharedC, LinkCode: "c0c0c0", RegistrationURL: "https://register.linuxfoundation.org/d/c0c0c0/4W"},
		{ID: unservedD, Status: "Active", LinkCode: "d0d0d0", RegistrationURL: "https://register.linuxfoundation.org/d/d0d0d0/4W"},
		{ID: testE, Status: "Active", LinkCode: "e0e0e0", RegistrationURL: "https://register.linuxfoundation.org/d/e0e0e0/4W", Test: true},
		{ID: dupF, Status: "Active", LinkCode: "f0f0f0"},
		{ID: dupG, Status: "Active", LinkCode: "f0f0f0"},
		{ID: pendingH, Status: "Pending", LinkCode: "h0h0h0", RegistrationURL: "https://register.linuxfoundation.org/d/h0h0h0/4W"},
		{ID: completedI, Status: "Completed", LinkCode: "i0i0i0", RegistrationURL: "https://register.linuxfoundation.org/d/i0i0i0/4W"},
	}
}

func TestAnEventOfTheAccountNoOneConfiguredIsInCvent(t *testing.T) {
	h := newResolveHarness(t)
	h.reader.setList(accountEvents(), nil)
	want := &InCventError{CventEventID: unservedD, RegistrationURL: "https://register.linuxfoundation.org/d/d0d0d0/4W"}
	ctx := context.Background()

	_, err := h.r.ByCventEventID(ctx, "DDDDDDDD-0000-4000-8000-000000000004")
	var inCvent *InCventError
	require.ErrorAs(t, err, &inCvent, "in either case")
	assert.Equal(t, want, inCvent)
	assert.ErrorIs(t, err, ErrEventNotServed, "it is still not served")

	_, err = h.r.ByLinkCode(ctx, "d0d0d0")
	require.ErrorAs(t, err, &inCvent)
	assert.Equal(t, want, inCvent)
	assert.EqualValues(t, 1, h.reader.listReads.Load(), "one list read serves both")
}

func TestAnEventTheListCannotServeIsNotFound(t *testing.T) {
	h := newResolveHarness(t)
	h.reader.setList(accountEvents(), nil)
	ctx := context.Background()
	for name, id := range map[string]string{
		"a test event":            testE,
		"not launched":            pendingH,
		"no longer taking places": completedI,
		"not in Cvent":            "12121212-0000-4000-8000-000000000008",
	} {
		_, err := h.r.ByCventEventID(ctx, id)
		assert.ErrorIs(t, err, ErrEventNotServed, name)
		var inCvent *InCventError
		assert.NotErrorAs(t, err, &inCvent, name)
	}
	for name, code := range map[string]string{
		"a test event":                       "e0e0e0",
		"not launched":                       "h0h0h0",
		"not in Cvent":                       "zzzzzz",
		"two events":                         "f0f0f0",
		"a Cvent event of configured events": "c0c0c0",
	} {
		_, err := h.r.ByLinkCode(ctx, code)
		assert.ErrorIs(t, err, ErrEventNotServed, name)
		var inCvent *InCventError
		assert.NotErrorAs(t, err, &inCvent, name)
	}
}

func TestAConfiguredCventEventIDNeverReadsTheList(t *testing.T) {
	h := newResolveHarness(t)
	h.reader.setList(accountEvents(), nil)
	for _, id := range []string{resolveA, sharedC} {
		_, _ = h.r.ByCventEventID(context.Background(), id)
	}
	_, err := h.r.ByCventEventID(context.Background(), sharedC)
	assert.ErrorIs(t, err, ErrEventNotServed, "shared by two events")
	var inCvent *InCventError
	assert.NotErrorAs(t, err, &inCvent, "configured, so not sent to Cvent")
	assert.Zero(t, h.reader.listReads.Load())
	assert.Zero(t, h.reader.total.Load())
}

func TestAConfiguredCodeIsMatchedReadingTheListAtMostEveryQuarterHour(t *testing.T) {
	h := newResolveHarness(t)
	h.reader.setList(accountEvents(), nil)
	for range 5 {
		got, err := h.r.ByLinkCode(context.Background(), "b0b0b0")
		require.NoError(t, err)
		assert.Equal(t, Identity{EventUID: "lfx-b", CventEventID: resolveB}, got)
	}
	// The list read starts with the first request but may be counted after
	// a configured match answers it.
	assert.Eventually(t, func() bool { return h.reader.listReads.Load() == 1 }, time.Second, time.Millisecond)
	assert.EqualValues(t, 1, h.reader.listReads.Load(), "and only once")
}

// stalled holds every configured event's link code read until the test
// ends, as a Cvent that does not answer.
func stalled(t *testing.T, h *resolveHarness) {
	t.Helper()
	gate := h.reader.hold()
	t.Cleanup(func() { close(gate) })
}

// within fails the test unless f returns within a second, well under the
// request's wait for Cvent.
func within(t *testing.T, f func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		return err
	case <-time.After(time.Second):
		t.Fatal("waited for a stalled read of a configured event")
		return nil
	}
}

func TestAStalledConfiguredReadDoesNotHoldUpTheList(t *testing.T) {
	for name, warm := range map[string]bool{"list read before": true, "list never read": false} {
		t.Run(name, func(t *testing.T) {
			h := newResolveHarness(t)
			h.reader.setList(accountEvents(), nil)
			if warm {
				_, err := h.r.ByCventEventID(context.Background(), unservedD)
				require.ErrorIs(t, err, ErrEventNotServed)
			}
			stalled(t, h)

			var inCvent *InCventError
			err := within(t, func() error {
				_, err := h.r.ByLinkCode(context.Background(), "d0d0d0")
				return err
			})
			assert.ErrorAs(t, err, &inCvent, "an event no one configured")
			err = within(t, func() error {
				got, err := h.r.ByLinkCode(context.Background(), "b0b0b0")
				if err == nil && got.EventUID != "lfx-b" {
					err = ErrEventNotServed
				}
				return err
			})
			assert.NoError(t, err, "a configured event, from the list")
		})
	}
}

func TestTheListServesAConfiguredEventWhoseCodeCannotBeRead(t *testing.T) {
	h := newResolveHarness(t)
	h.reader.setList(accountEvents(), nil)
	h.reader.set(resolveB, "", &cvent.Error{Reason: cvent.ReasonServerError, Status: 503})

	got, err := h.r.ByLinkCode(context.Background(), "b0b0b0")
	require.NoError(t, err)
	assert.Equal(t, Identity{EventUID: "lfx-b", CventEventID: resolveB}, got)
}

func TestTheListIsReadAgainAfterAQuarterOfAnHour(t *testing.T) {
	h := newResolveHarness(t)
	h.reader.setList(accountEvents(), nil)
	ctx := context.Background()
	for range 5 {
		_, err := h.r.ByCventEventID(ctx, unservedD)
		require.ErrorIs(t, err, ErrEventNotServed)
		_, err = h.r.ByLinkCode(ctx, "zzzzzz")
		require.ErrorIs(t, err, ErrEventNotServed)
	}
	assert.EqualValues(t, 1, h.reader.listReads.Load())

	newEvent := "13131313-0000-4000-8000-000000000009"
	h.reader.setList(append(accountEvents(), cvent.EventListing{ID: newEvent, Status: "Active"}), nil)
	h.advance(eventListTTL - time.Second)
	_, err := h.r.ByCventEventID(ctx, newEvent)
	var inCvent *InCventError
	assert.NotErrorAs(t, err, &inCvent, "not read again yet")
	h.advance(time.Second)
	_, err = h.r.ByCventEventID(ctx, newEvent)
	assert.ErrorAs(t, err, &inCvent, "a new event is found once the list is read again")
	assert.EqualValues(t, 2, h.reader.listReads.Load())
}

func TestAListNeverReadIsUnavailableAndRetriedAfterAMinute(t *testing.T) {
	h := newResolveHarness(t)
	h.reader.setList(nil, &cvent.Error{Reason: cvent.ReasonServerError, Status: 503})
	ctx := context.Background()

	var upstream *UpstreamError
	_, err := h.r.ByCventEventID(ctx, unservedD)
	require.ErrorAs(t, err, &upstream)
	_, err = h.r.ByLinkCode(ctx, "d0d0d0")
	require.ErrorAs(t, err, &upstream, "the configured codes are read, the list is not")
	assert.EqualValues(t, 1, h.reader.listReads.Load(), "not read again within the minute")

	h.reader.setList(accountEvents(), nil)
	h.advance(linkCodeRetry)
	_, err = h.r.ByCventEventID(ctx, unservedD)
	var inCvent *InCventError
	assert.ErrorAs(t, err, &inCvent)
	assert.EqualValues(t, 2, h.reader.listReads.Load())
}

func TestAFailedListReadKeepsTheListReadBefore(t *testing.T) {
	h := newResolveHarness(t)
	h.reader.setList(accountEvents(), nil)
	ctx := context.Background()
	_, err := h.r.ByCventEventID(ctx, unservedD)
	require.ErrorIs(t, err, ErrEventNotServed)

	h.reader.setList(nil, &cvent.Error{Reason: cvent.ReasonServerError, Status: 503})
	h.advance(eventListTTL)
	_, err = h.r.ByCventEventID(ctx, "12121212-0000-4000-8000-000000000008")
	assert.NotErrorAs(t, err, new(*UpstreamError), "an event not in the list read before is not found")
	assert.ErrorIs(t, err, ErrEventNotServed)
	var inCvent *InCventError
	_, err = h.r.ByCventEventID(ctx, unservedD)
	assert.ErrorAs(t, err, &inCvent, "the list read before is kept")
	assert.EqualValues(t, 2, h.reader.listReads.Load(), "not read again within the minute")
}

func TestAnEventInTheListIsFoundWhileItIsReadAgain(t *testing.T) {
	h := newResolveHarness(t)
	h.reader.setList(accountEvents(), nil)
	ctx := context.Background()
	_, err := h.r.ByCventEventID(ctx, unservedD)
	require.ErrorIs(t, err, ErrEventNotServed)

	h.advance(eventListTTL)
	gate := h.reader.holdList()
	var inCvent *InCventError
	_, err = h.r.ByCventEventID(ctx, unservedD)
	assert.ErrorAs(t, err, &inCvent, "found at once, while Cvent is slow to list again")

	newEvent := "13131313-0000-4000-8000-000000000009"
	h.reader.setList(append(accountEvents(), cvent.EventListing{ID: newEvent, Status: "Active"}), nil)
	found := make(chan error, 1)
	go func() {
		_, err := h.r.ByCventEventID(ctx, newEvent)
		found <- err
	}()
	select {
	case err := <-found:
		t.Fatalf("an event not in the list was answered before the read in flight ended: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(gate)
	assert.ErrorAs(t, <-found, &inCvent, "an event not in the list waits for the read in flight")
	assert.EqualValues(t, 2, h.reader.listReads.Load(), "the read in flight is shared")
}

func TestARequestThatEndsLeavesTheListReadToTheOthers(t *testing.T) {
	h := newResolveHarness(t)
	h.reader.setList(accountEvents(), nil)
	gate := h.reader.holdList()
	first, cancel := context.WithCancel(context.Background())
	failed := make(chan error, 1)
	go func() {
		_, err := h.r.ByCventEventID(first, unservedD)
		failed <- err
	}()
	assert.Eventually(t, func() bool { return h.reader.listReads.Load() == 1 }, time.Second, time.Millisecond)
	cancel()
	var upstream *UpstreamError
	assert.ErrorAs(t, <-failed, &upstream, "the list was never read")
	close(gate)

	var inCvent *InCventError
	_, err := h.r.ByCventEventID(context.Background(), unservedD)
	assert.ErrorAs(t, err, &inCvent, "the read the request left is kept")
	assert.EqualValues(t, 1, h.reader.listReads.Load())
}

func TestAListReadThatRunsOutOfTimeIsRetriedAfterAMinute(t *testing.T) {
	h := newResolveHarness(t)
	h.r.listTimeout = 10 * time.Millisecond
	defer close(h.reader.holdList())

	var upstream *UpstreamError
	_, err := h.r.ByCventEventID(context.Background(), unservedD)
	require.ErrorAs(t, err, &upstream)
	_, err = h.r.ByCventEventID(context.Background(), unservedD)
	require.ErrorAs(t, err, &upstream)
	assert.EqualValues(t, 1, h.reader.listReads.Load(), "not read again within the minute")
}

func TestWithoutCventTheListIsNeverRead(t *testing.T) {
	regs, err := config.ParseRegistrations(true, `{"lfx-a": {"enabled": false, "cvent_event_id": "`+resolveA+`"}}`)
	require.NoError(t, err)
	_, err = NewResolver(regs, nil).ByCventEventID(context.Background(), unservedD)
	assert.ErrorIs(t, err, ErrEventNotServed)
	var inCvent *InCventError
	assert.NotErrorAs(t, err, &inCvent)
}

func TestTheListIsMatchedInEitherCase(t *testing.T) {
	h := newResolveHarness(t)
	upper := "13131313-AAAA-4000-8000-000000000009"
	h.reader.setList([]cvent.EventListing{{ID: upper, Status: "Active"}}, nil)
	_, err := h.r.ByCventEventID(context.Background(), "13131313-aaaa-4000-8000-000000000009")
	var inCvent *InCventError
	require.ErrorAs(t, err, &inCvent, "Cvent writes its IDs in either case")
	assert.Equal(t, upper, inCvent.CventEventID)
}

func TestAnEventListedNotWholeWaitsAQuarterOfAnHour(t *testing.T) {
	h := newResolveHarness(t)
	h.reader.setList(nil, &cvent.Error{Reason: cvent.ReasonBadResponse})
	ctx := context.Background()
	var upstream *UpstreamError
	_, err := h.r.ByCventEventID(ctx, unservedD)
	require.ErrorAs(t, err, &upstream)
	h.advance(eventListTTL - time.Second)
	_, err = h.r.ByCventEventID(ctx, unservedD)
	require.ErrorAs(t, err, &upstream)
	assert.EqualValues(t, 1, h.reader.listReads.Load(), "not read again within the quarter hour")
	h.advance(time.Second)
	_, _ = h.r.ByCventEventID(ctx, unservedD)
	assert.EqualValues(t, 2, h.reader.listReads.Load())
}

func TestAConfiguredCodeUnreadIsUnavailableWhenTheListHasNoMatch(t *testing.T) {
	h := newResolveHarness(t)
	h.reader.setList(accountEvents(), nil)
	h.reader.set(resolveB, "", &cvent.Error{Reason: cvent.ReasonServerError, Status: 503})
	_, err := h.r.ByLinkCode(context.Background(), "zzzzzz")
	var upstream *UpstreamError
	assert.ErrorAs(t, err, &upstream, "an event's code was never read")
}

// lister counts the list reads made apart from the reader.
type lister struct{ reads atomic.Int32 }

func (l *lister) ListEvents(context.Context) ([]cvent.EventListing, error) {
	l.reads.Add(1)
	return accountEvents(), nil
}

func TestTheListIsReadWithTheListerSet(t *testing.T) {
	h := newResolveHarness(t)
	other := &lister{}
	h.r.ListWith(other)
	var inCvent *InCventError
	_, err := h.r.ByCventEventID(context.Background(), unservedD)
	require.ErrorAs(t, err, &inCvent)
	assert.EqualValues(t, 1, other.reads.Load())
	assert.Zero(t, h.reader.listReads.Load(), "not with the reader")

	regs, err := config.ParseRegistrations(true, `{}`)
	require.NoError(t, err)
	_, err = NewResolver(regs, nil).ListWith(other).ByCventEventID(context.Background(), unservedD)
	assert.NotErrorAs(t, err, &inCvent, "without Cvent, a lister alone does not turn the fallback on")
}

func TestACodeSharedWithAConfiguredEventIsNotServed(t *testing.T) {
	// A configured event's code that an event no one configured also has.
	clash := append(accountEvents(), cvent.EventListing{ID: unservedD2, Status: "Active", LinkCode: "5czt8h"})
	t.Run("list read before", func(t *testing.T) {
		h := newResolveHarness(t)
		h.reader.setList(clash, nil)
		_, err := h.r.ByCventEventID(context.Background(), unservedD)
		require.ErrorIs(t, err, ErrEventNotServed)

		_, err = h.r.ByLinkCode(context.Background(), "5czt8h")
		assert.ErrorIs(t, err, ErrEventNotServed, "the configured match is not taken")
		var inCvent *InCventError
		assert.NotErrorAs(t, err, &inCvent, "which event was meant cannot be told")
	})
	t.Run("configured code that cannot be read", func(t *testing.T) {
		h := newResolveHarness(t)
		h.reader.setList(clash, nil)
		_, err := h.r.ByCventEventID(context.Background(), unservedD)
		require.ErrorIs(t, err, ErrEventNotServed)
		h.reader.set(resolveA, "", &cvent.Error{Reason: cvent.ReasonServerError, Status: 503})

		_, err = h.r.ByLinkCode(context.Background(), "5czt8h")
		assert.ErrorIs(t, err, ErrEventNotServed, "the list already shows the clash, so Cvent is not needed")
		var upstream *UpstreamError
		assert.NotErrorAs(t, err, &upstream)
	})
	t.Run("list read before, with a stalled configured read", func(t *testing.T) {
		h := newResolveHarness(t)
		h.reader.setList(clash, nil)
		_, err := h.r.ByCventEventID(context.Background(), unservedD)
		require.ErrorIs(t, err, ErrEventNotServed)
		stalled(t, h)

		err = within(t, func() error {
			_, err := h.r.ByLinkCode(context.Background(), "5czt8h")
			return err
		})
		assert.ErrorIs(t, err, ErrEventNotServed, "the cached list already shows the clash")
		var upstream *UpstreamError
		assert.NotErrorAs(t, err, &upstream)
	})
	t.Run("list read alongside a stalled configured read", func(t *testing.T) {
		h := newResolveHarness(t)
		h.reader.setList(clash, nil)
		stalled(t, h)
		err := within(t, func() error {
			_, err := h.r.ByLinkCode(context.Background(), "5czt8h")
			return err
		})
		assert.ErrorIs(t, err, ErrEventNotServed, "answered once the list shows the clash")
		var upstream *UpstreamError
		assert.NotErrorAs(t, err, &upstream)
	})
}

func TestAnEventNotServedIsNamedByItsLFXEventIDWhenThePlatformMapsIt(t *testing.T) {
	h := newResolveHarness(t)
	h.reader.setList(accountEvents(), nil)
	mappedEvents(t, h.r, []snowflake.EventMapping{
		{EventUID: "lfUnservedD", CventEventID: "DDDDDDDD-0000-4000-8000-000000000004"},
		{EventUID: "lfA", CventEventID: resolveA},
		{EventUID: "lfTestE", CventEventID: testE},
	})
	ctx := context.Background()
	want := &InCventError{CventEventID: unservedD, RegistrationURL: "https://register.linuxfoundation.org/d/d0d0d0/4W",
		EventUID: "lfUnservedD"}

	_, err := h.r.ByCventEventID(ctx, unservedD)
	var inCvent *InCventError
	require.ErrorAs(t, err, &inCvent)
	assert.Equal(t, want, inCvent)
	_, err = h.r.ByLinkCode(ctx, "d0d0d0")
	require.ErrorAs(t, err, &inCvent)
	assert.Equal(t, want, inCvent)

	id, err := h.r.ByCventEventID(ctx, resolveA)
	require.NoError(t, err)
	assert.Equal(t, Identity{EventUID: "lfx-a", CventEventID: resolveA}, id,
		"a configured event keeps its configured key")
	_, err = h.r.ByCventEventID(ctx, testE)
	assert.NotErrorAs(t, err, &inCvent, "a Cvent test event stays not found, mapped or not")
	assert.ErrorIs(t, err, ErrEventNotServed)
}

func TestAnEventNotServedTheMapDoesNotHaveHasNoLFXEventID(t *testing.T) {
	h := newResolveHarness(t)
	h.reader.setList(accountEvents(), nil)
	mappedEvents(t, h.r, nil)
	_, err := h.r.ByCventEventID(context.Background(), unservedD)
	var inCvent *InCventError
	require.ErrorAs(t, err, &inCvent)
	assert.Empty(t, inCvent.EventUID)
}

func mappedEvents(t *testing.T, r *Resolver, rows []snowflake.EventMapping) {
	t.Helper()
	require.NoError(t, r.MapEvents(&mappingSource{rows: rows}).Refresh(t.Context()))
}

func TestTheBackgroundEventListKeepsTheListAndStopsItsRead(t *testing.T) {
	h := newResolveHarness(t)
	h.reader.setList(accountEvents(), nil)
	eventMap := h.r.MapEvents(&mappingSource{rows: []snowflake.EventMapping{{EventUID: "lfD", CventEventID: unservedD}}})
	require.NoError(t, eventMap.Refresh(t.Context()))

	require.True(t, h.r.refreshEventList(t.Context()))
	require.True(t, h.r.refreshEventList(t.Context()))
	assert.EqualValues(t, 1, h.reader.listReads.Load(), "not read again within its time")

	h.reader.setList(nil, errors.New("cvent is down"))
	h.advance(eventListTTL)
	assert.False(t, h.r.refreshEventList(t.Context()))
	_, ok := h.r.ActiveCventEvent("lfD")
	assert.True(t, ok, "the list read before is kept")

	release := h.reader.holdList()
	defer close(release)
	h.advance(eventListTTL)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); h.r.RunEventList(ctx) }()
	require.Eventually(t, func() bool { return h.reader.listReads.Load() == 3 }, 5*time.Second, 5*time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop did not stop its read")
	}
}

func TestAKeySeveralEventsClaimIsAmbiguous(t *testing.T) {
	h := newResolveHarness(t)
	h.reader.setList(accountEvents(), nil)
	ctx := context.Background()

	_, err := h.r.ByCventEventID(ctx, sharedC)
	assert.ErrorIs(t, err, ErrEventAmbiguous, "a Cvent event of configured events")
	for name, code := range map[string]string{"two events": "f0f0f0", "a Cvent event of configured events": "c0c0c0"} {
		_, err = h.r.ByLinkCode(ctx, code)
		assert.ErrorIs(t, err, ErrEventAmbiguous, name)
		assert.ErrorIs(t, err, ErrEventNotServed, "answered as not served: %s", name)
	}
	_, err = h.r.ByLinkCode(ctx, "zzzzzz")
	assert.NotErrorIs(t, err, ErrEventAmbiguous)
}
