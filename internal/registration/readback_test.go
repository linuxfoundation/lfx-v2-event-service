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

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

// withReadBacks has h's registrar read new registrations back at delays,
// until the test ends; it returns the read-backs and a stop that waits for
// them.
func (h *harness) withReadBacks(t *testing.T, delays ...time.Duration) (*ReadBacks, func()) {
	t.Helper()
	b := NewReadBacks(h.r)
	b.delays = delays
	h.r.WithReadBacks(b)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); b.Run(ctx) }()
	stop := func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("read-backs did not stop")
		}
	}
	t.Cleanup(stop)
	return b, stop
}

// eventually waits for the attempt to reach state.
func (h *harness) eventually(t *testing.T, uid string, state attempts.State) {
	t.Helper()
	require.Eventually(t, func() bool { return h.attempt(t, uid).State == state }, 5*time.Second, 5*time.Millisecond,
		"attempt %s never reached %s", uid, state)
}

func TestANewRegistrationIsConfirmedByAnEarlyReadBack(t *testing.T) {
	h := newHarness(t)
	h.inCvent(nil)
	_, stop := h.withReadBacks(t, 10*time.Millisecond, time.Hour)

	a := h.register(t, "key-1")
	require.Equal(t, attempts.StateAwaitingConfirmation, a.State)
	h.eventually(t, a.UID, attempts.StateConfirmed)
	stop()
	got := h.attempt(t, a.UID)
	assert.Equal(t, confirmation, got.ConfirmationNumber)
	assert.Zero(t, got.Progress.ReconcileCount, "a read-back leaves the schedule as it was")
	assert.Equal(t, 1, h.writer.creates(), "a read-back never writes to Cvent")
}

func TestAReadBackTooEarlyIsFollowedByTheNext(t *testing.T) {
	h := newHarness(t)
	_, stop := h.withReadBacks(t, 10*time.Millisecond, 300*time.Millisecond)

	a := h.register(t, "key-1")
	require.Eventually(t, func() bool { return h.writer.calls.Load() > 0 }, time.Second, time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, attempts.StateAwaitingConfirmation, h.attempt(t, a.UID).State, "Cvent did not show it yet")
	h.inCvent(nil)
	h.eventually(t, a.UID, attempts.StateConfirmed)
	stop()
}

func TestReadBacksStopOnceTheRegistrationIsSettled(t *testing.T) {
	h := newHarness(t)
	h.inCvent(nil)
	_, stop := h.withReadBacks(t, 10*time.Millisecond, 50*time.Millisecond, 100*time.Millisecond)

	a := h.register(t, "key-1")
	h.eventually(t, a.UID, attempts.StateConfirmed)
	reads := h.writer.calls.Load()
	time.Sleep(200 * time.Millisecond)
	stop()
	assert.Equal(t, reads, h.writer.calls.Load(), "no Cvent read after it was confirmed")
}

func TestASubmissionCventRefusedIsNotReadBack(t *testing.T) {
	h := newHarness(t)
	h.writer.attendeeErr = &cvent.Error{Reason: cvent.ReasonItemRejected, Status: 400}
	b, stop := h.withReadBacks(t, time.Hour)
	stop()

	a := h.register(t, "key-1")
	require.Equal(t, attempts.StateRejected, a.State)
	assert.Empty(t, b.queue, "only a registration whose outcome Cvent has yet to show is read back")
}

func TestWithoutReadBacksTheScheduleConfirms(t *testing.T) {
	h := newHarness(t)
	h.inCvent(nil)
	a := h.register(t, "key-1")
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, attempts.StateAwaitingConfirmation, h.attempt(t, a.UID).State)
	h.pass(t)
	assert.Equal(t, attempts.StateConfirmed, h.attempt(t, a.UID).State)
}

func TestAFullQueueNeverHoldsUpASubmission(t *testing.T) {
	h := newHarness(t)
	logs := captureLogs(t)
	b := NewReadBacks(h.r)
	b.queue = make(chan readBack, 1)
	h.r.WithReadBacks(b)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.Soon("a")
		b.Soon("b")
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Soon blocked on a full queue")
	}
	assert.Len(t, b.queue, 1)
	assert.Contains(t, logs.String(), `msg="early read-back queue full: left to reconciliation" registration_uid=b`)
}

func TestReadBacksPastTheLimitAreLeftToTheSchedule(t *testing.T) {
	h := newHarness(t)
	logs := captureLogs(t)
	h.inCvent(nil)
	b := NewReadBacks(h.r)
	b.max, b.delays = 1, []time.Duration{200 * time.Millisecond}
	h.r.WithReadBacks(b)
	a := h.register(t, "key-1")
	b.Soon("not-an-attempt")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); b.Run(ctx) }()
	h.eventually(t, a.UID, attempts.StateConfirmed)
	cancel()
	<-done
	assert.Empty(t, b.queue, "the one past the limit was dropped, not kept waiting")
	assert.Contains(t, logs.String(), `msg="too many early read-backs: left to reconciliation" registration_uid=not-an-attempt`)
}

func TestAPausedQuotaStopsAReadBack(t *testing.T) {
	h := newHarness(t)
	h.inCvent(nil)
	h.r.quota.Pause(context.Background(), time.Now().Add(time.Hour))
	_, stop := h.withReadBacks(t, 10*time.Millisecond, 20*time.Millisecond)
	a := h.register(t, "key-1")
	time.Sleep(100 * time.Millisecond)
	stop()
	assert.Equal(t, attempts.StateAwaitingConfirmation, h.attempt(t, a.UID).State)
}

func TestAFailedReadBackIsTriedAgainAtTheNextDelay(t *testing.T) {
	h := newHarness(t)
	h.writer.mu.Lock()
	h.writer.readErr = errors.New("cvent unavailable")
	h.writer.mu.Unlock()
	h.inCvent(nil)
	_, stop := h.withReadBacks(t, 10*time.Millisecond, 200*time.Millisecond)
	a := h.register(t, "key-1")
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, attempts.StateAwaitingConfirmation, h.attempt(t, a.UID).State, "the first read failed")
	h.writer.mu.Lock()
	h.writer.readErr = nil
	h.writer.mu.Unlock()
	h.eventually(t, a.UID, attempts.StateConfirmed)
	stop()
}

func TestTheLogsTimeTheSubmissionAndItsConfirmation(t *testing.T) {
	h := newHarness(t)
	logs := captureLogs(t)
	h.inCvent(nil)
	_, stop := h.withReadBacks(t, 10*time.Millisecond)
	a := h.register(t, "key-1")
	h.eventually(t, a.UID, attempts.StateConfirmed)
	stop()
	assert.Regexp(t, `msg="registration submission finished".* cvent_calls=\d+ duration_ms=\d+`, logs.String())
	assert.Regexp(t, `msg="registration confirmed".* prompted=true since_submission_ms=\d+`, logs.String())
}
