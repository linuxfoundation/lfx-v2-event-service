// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

// shownOnCreate makes the attendee readable as soon as Cvent takes the
// create, as it is about a second after a real one.
func (h *harness) shownOnCreate() {
	h.writer.onCreateAttendee = func() { h.inCvent(nil) }
}

func TestRegistrationsAreReadBackWithinTheirRequestByDefault(t *testing.T) {
	r := NewRegistrar(nil, nil, nil)
	assert.Equal(t, confirmDelays, r.confirmDelays)
	require.NotEmpty(t, confirmDelays)
	assert.GreaterOrEqual(t, confirmDelays[0], time.Second, "Cvent shows a new attendee about a second later")
	var total time.Duration
	for _, d := range confirmDelays {
		total += d
	}
	assert.LessOrEqual(t, total, 6*time.Second, "the request is held about 5 seconds at most")
	at := confirmDelays[0]
	for _, d := range confirmDelays[1:] {
		if at >= 2800*time.Millisecond {
			break
		}
		assert.LessOrEqual(t, d, 600*time.Millisecond,
			"Cvent showed one 1.3 to 2.8 seconds after the write: until then the reads follow closely")
		at += d
	}
	assert.GreaterOrEqual(t, at, 2800*time.Millisecond, "the close reads reach 2.8 seconds")
}

func TestANewRegistrationIsConfirmedWithinItsRequest(t *testing.T) {
	h := newHarness(t)
	h.r.confirmDelays = []time.Duration{time.Millisecond, time.Millisecond}
	h.shownOnCreate()

	a := h.register(t, "key-1")
	require.Equal(t, attempts.StateConfirmed, a.State, "answered confirmed, not pending")
	assert.Equal(t, confirmation, h.attempt(t, a.UID).ConfirmationNumber)
	assert.Zero(t, a.Progress.ReconcileCount, "the schedule is left as it was")
	assert.Equal(t, 1, h.writer.creates(), "the read-back never writes to Cvent")
	assert.Empty(t, h.unsettled(t), "nothing left to reconciliation")
}

func TestOneReadConfirmsTheUsualRegistration(t *testing.T) {
	h := newHarness(t)
	h.shownOnCreate()
	h.r.confirmDelays = nil
	h.register(t, "key-0")
	without := h.writer.calls.Load()

	h2 := newHarness(t)
	h2.shownOnCreate()
	h2.r.confirmDelays = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	a := h2.register(t, "key-1")
	require.Equal(t, attempts.StateConfirmed, a.State)
	assert.Equal(t, int32(2), h2.writer.calls.Load()-without, "the attendee and its orders, read once")
}

func TestARegistrationShownAfterTheFirstReadIsConfirmedByTheNext(t *testing.T) {
	h := newHarness(t)
	h.r.confirmDelays = []time.Duration{time.Millisecond, 300 * time.Millisecond}
	h.writer.onCreateAttendee = func() {
		go func() { time.Sleep(100 * time.Millisecond); h.inCvent(nil) }()
	}
	a := h.register(t, "key-1")
	assert.Equal(t, attempts.StateConfirmed, a.State)
}

func TestARegistrationNotShownInTimeIsAnsweredPendingAndLeftToTheSchedule(t *testing.T) {
	h := newHarness(t)
	h.r.confirmDelays = []time.Duration{time.Millisecond, time.Millisecond}
	a := h.register(t, "key-1")
	require.Equal(t, attempts.StateAwaitingConfirmation, a.State)
	assert.Zero(t, h.attempt(t, a.UID).Progress.Misses, "reads in the request never hasten escalation")
	h.inCvent(nil)
	h.pass(t)
	assert.Equal(t, attempts.StateConfirmed, h.attempt(t, a.UID).State)
}

func TestARegistrationSettledMeanwhileIsNotReadAgain(t *testing.T) {
	h := newHarness(t)
	h.r.confirmDelays = []time.Duration{time.Millisecond, 300 * time.Millisecond}
	var settled atomic.Int32
	h.writer.onCreateAttendee = func() {
		go func() {
			// The schedule, or a webhook, confirms it during the wait.
			time.Sleep(100 * time.Millisecond)
			h.inCvent(nil)
			h.pass(t)
			settled.Store(h.writer.calls.Load())
		}()
	}
	a := h.register(t, "key-1")
	require.Equal(t, attempts.StateConfirmed, a.State)
	require.NotZero(t, settled.Load())
	assert.Equal(t, settled.Load(), h.writer.calls.Load(), "no Cvent read once it was confirmed")
}

func TestACreateWhoseOutcomeIsUnknownIsLookedForWithinItsRequest(t *testing.T) {
	h := newHarness(t)
	h.r.confirmDelays = []time.Duration{time.Millisecond, time.Millisecond}
	h.writer.attendeeErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	h.writer.onCreateAttendee = func() {
		// Cvent took the create, but its answer was lost.
		at := h.inCvent(nil)
		h.writer.mu.Lock()
		h.writer.attendees[contactID] = []cvent.Attendee{at}
		h.writer.mu.Unlock()
	}
	a := h.register(t, "key-1")
	assert.Equal(t, attempts.StateConfirmed, a.State)
	assert.Equal(t, attendee, h.attempt(t, a.UID).AttendeeID)
	assert.Equal(t, 1, h.writer.creates(), "the create is never sent again")
}

func TestAnEscalatedRegistrationIsNotReadAgainWithinItsRequest(t *testing.T) {
	h := newHarness(t)
	h.r.confirmDelays = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	h.writer.onCreateAttendee = func() {
		h.inCvent(func(a *cvent.Attendee) { a.EventID = "00000000-0000-0000-0000-000000000000" })
	}
	before := h.writer.calls.Load()
	a := h.register(t, "key-1")
	require.Equal(t, attempts.StateFailedNeedsAttention, a.State)
	assert.Equal(t, CodeAttendeeMismatch, a.ErrorCode)
	h2 := newHarness(t)
	h2.r.confirmDelays = nil
	h2.register(t, "key-1")
	assert.Equal(t, h2.writer.calls.Load()+1, h.writer.calls.Load()-before,
		"stopped after the read that escalated it: one attendee read")
}

func TestASubmissionThatClaimedNoAttemptIsNotReadBack(t *testing.T) {
	// Another key's attempt, still pending, holds the person's reservation:
	// the submission reports it, and does not read it back.
	run := func(delays []time.Duration) int32 {
		h := newHarness(t)
		h.register(t, "key-1")
		h.r.confirmDelays = delays
		before := h.writer.calls.Load()
		a := h.register(t, "key-2")
		require.Equal(t, attempts.StateAwaitingConfirmation, a.State)
		return h.writer.calls.Load() - before
	}
	assert.Equal(t, run(nil), run([]time.Duration{time.Millisecond}))
}

func TestTheReadsBackStopAtTheirBudget(t *testing.T) {
	h := newHarness(t)
	h.r.confirmDelays = []time.Duration{time.Millisecond, time.Hour}
	h.r.confirmBudget = 100 * time.Millisecond
	start := time.Now()
	a := h.register(t, "key-1")
	assert.Less(t, time.Since(start), 5*time.Second, "not held past the budget")
	assert.Equal(t, attempts.StateAwaitingConfirmation, a.State, "left to reconciliation")
}

func TestCventRefusingTheCredentialsEndsTheReadsBack(t *testing.T) {
	run := func(delays []time.Duration) int32 {
		h := newHarness(t)
		h.r.confirmDelays = delays
		h.writer.onCreateAttendee = func() {
			h.writer.mu.Lock()
			h.writer.readErr = &cvent.Error{Reason: cvent.ReasonForbidden, Status: 403}
			h.writer.mu.Unlock()
		}
		h.register(t, "key-1")
		return h.writer.calls.Load()
	}
	assert.Equal(t, run(nil)+1, run([]time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}),
		"one refused read, then no more")
}

func TestAQuotaSpentDuringTheReadsBackEndsThem(t *testing.T) {
	h := newHarness(t)
	h.r.confirmDelays = []time.Duration{time.Millisecond, time.Hour}
	h.r.confirmBudget = time.Hour
	h.writer.onCreateAttendee = func() {
		h.writer.mu.Lock()
		h.writer.readErr = &cvent.Error{Reason: cvent.ReasonQuotaExhausted, Status: 429}
		h.writer.mu.Unlock()
	}
	done := make(chan *attempts.Attempt, 1)
	go func() {
		a, err := h.r.Register(context.Background(), who, h.request("key-1"))
		assert.NoError(t, err)
		done <- a
	}()
	select {
	case a := <-done:
		assert.Equal(t, attempts.StateAwaitingConfirmation, a.State, "left to reconciliation")
	case <-time.After(5 * time.Second):
		t.Fatal("the request was held after Cvent's daily quota was spent")
	}
}

func TestAPausedQuotaIsCheckedBeforeTheFirstWait(t *testing.T) {
	h := newHarness(t)
	h.r.confirmDelays = []time.Duration{time.Hour}
	h.r.quota.Pause(context.Background(), time.Now().Add(time.Hour))
	start := time.Now()
	h.register(t, "key-1")
	assert.Less(t, time.Since(start), 5*time.Second)
}

func TestASubmissionCventRefusedIsNotReadBack(t *testing.T) {
	h := newHarness(t)
	h.r.confirmDelays = []time.Duration{time.Millisecond}
	h.writer.attendeeErr = &cvent.Error{Reason: cvent.ReasonItemRejected, Status: 400}
	h2 := newHarness(t)
	h2.writer.attendeeErr = h.writer.attendeeErr

	a := h.register(t, "key-1")
	h2.register(t, "key-1")
	require.Equal(t, attempts.StateRejected, a.State)
	assert.Equal(t, h2.writer.calls.Load(), h.writer.calls.Load(), "no Cvent read")
}

func TestAPausedQuotaSkipsTheReadBack(t *testing.T) {
	h := newHarness(t)
	h.shownOnCreate()
	// Answered at once: nothing is read until the quota resets.
	h.r.confirmDelays = []time.Duration{time.Millisecond, time.Hour}
	h.r.quota.Pause(context.Background(), time.Now().Add(time.Hour))
	h2 := newHarness(t)

	start := time.Now()
	a := h.register(t, "key-1")
	assert.Less(t, time.Since(start), 5*time.Second, "not held while the quota is paused")
	h2.register(t, "key-1")
	assert.Equal(t, attempts.StateAwaitingConfirmation, a.State)
	assert.Equal(t, h2.writer.calls.Load(), h.writer.calls.Load(), "no Cvent read while the quota is paused")
}

func TestACallerThatGoesAwayEndsTheReadBack(t *testing.T) {
	h := newHarness(t)
	h.shownOnCreate()
	h.r.confirmDelays = []time.Duration{time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	h.writer.onCreateAttendee = func() {
		h.inCvent(nil)
		go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	}
	done := make(chan *attempts.Attempt, 1)
	go func() {
		a, err := h.r.Register(ctx, who, h.request("key-1"))
		assert.NoError(t, err)
		done <- a
	}()
	select {
	case a := <-done:
		require.NotNil(t, a)
		assert.Equal(t, attempts.StateAwaitingConfirmation, a.State, "left to reconciliation")
	case <-time.After(5 * time.Second):
		t.Fatal("the request was held after its caller went away")
	}
}

func TestTheLogsTimeTheSubmissionAndItsConfirmation(t *testing.T) {
	h := newHarness(t)
	logs := captureLogs(t)
	h.shownOnCreate()
	h.r.confirmDelays = []time.Duration{time.Millisecond}
	h.register(t, "key-1")
	assert.Regexp(t, `msg="registration confirmed".* prompted=true since_submission_ms=\d+`, logs.String())
	assert.Regexp(t, `msg="registration submission finished".* state=confirmed .*cvent_calls=\d+ duration_ms=\d+`,
		logs.String())
}

func TestReadsAreDueFromTheStartNotPushedBackBySlowReads(t *testing.T) {
	h := newHarness(t)
	h.r.confirmDelays = []time.Duration{200 * time.Millisecond, 200 * time.Millisecond, 200 * time.Millisecond}
	h.writer.readTakes = 150 * time.Millisecond
	var created int32
	var createdAt time.Time
	h.writer.onCreateAttendee = func() { created, createdAt = h.writer.attendeeReads.Load(), time.Now() }

	a := h.register(t, "key-1")
	took := time.Since(createdAt)

	require.Equal(t, attempts.StateAwaitingConfirmation, a.State, "never shown: every read is made")
	assert.Equal(t, int32(3), h.writer.attendeeReads.Load()-created, "three attendee reads after the create")
	assert.GreaterOrEqual(t, took, 600*time.Millisecond, "the last read is due 600 ms after the read-back starts")
	assert.Less(t, took, 900*time.Millisecond,
		"reads due at 200, 400 and 600 ms end by about 750 ms; waits after each read would end at 1050 ms")
}
