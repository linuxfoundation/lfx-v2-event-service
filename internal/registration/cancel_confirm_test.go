// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

// cancelCalls cancels a confirmed registration with the given read-back
// delays and returns the attempt and the Cvent calls the cancellation made:
// writes and attendee reads, and the event and form reads, which the
// harness serves from another fake.
func cancelCalls(t *testing.T, delays []time.Duration, set func(h *harness)) (*attempts.Attempt, int32, *harness) {
	t.Helper()
	h := newHarness(t)
	a := h.confirmedRegistration(t)
	if set != nil {
		set(h)
	}
	h.r.cancelDelays = delays
	before := h.writer.calls.Load() + h.reader.reads.Load()
	got, err := h.cancel(t, a.UID)
	require.NoError(t, err)
	return got, h.writer.calls.Load() + h.reader.reads.Load() - before, h
}

var fastDelays = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}

func TestACancellationIsConfirmedWithinItsRequest(t *testing.T) {
	_, without, _ := cancelCalls(t, nil, nil)
	got, with, h := cancelCalls(t, fastDelays, nil)

	assert.Equal(t, attempts.StateCancelled, got.State, "answered cancelled, not pending")
	assert.Empty(t, got.ConfirmationNumber)
	assert.Len(t, h.writer.cancels, 1, "sent once")
	assert.Equal(t, without+1, with, "one attendee read")
	unsettled, err := h.store.Unsettled(context.Background())
	require.NoError(t, err)
	assert.Empty(t, unsettled, "nothing left to reconciliation")
}

func TestACancellationShownAfterTheFirstReadIsConfirmedByTheNext(t *testing.T) {
	h := newHarness(t)
	a := h.confirmedRegistration(t)
	h.writer.cancelLag = true
	h.r.cancelDelays = []time.Duration{time.Millisecond, 300 * time.Millisecond}
	go func() { time.Sleep(100 * time.Millisecond); h.writer.showCancellation(attendee) }()

	got, err := h.cancel(t, a.UID)

	require.NoError(t, err)
	assert.Equal(t, attempts.StateCancelled, got.State)
}

func TestACancellationNotShownInTimeIsAnsweredPendingAndLeftToTheSchedule(t *testing.T) {
	got, calls, h := cancelCalls(t, fastDelays, func(h *harness) { h.writer.cancelLag = true })

	assert.Equal(t, attempts.StateConfirmed, got.State, "until Cvent shows it")
	assert.True(t, got.Progress.CancelPending(time.Now().Add(time.Duration(h.skew.Load()))))
	assert.Equal(t, int32(3+len(fastDelays)), calls, "the checks and the cancellation, then one read each wait")

	h.writer.showCancellation(attendee)
	h.advance(attempts.CancelRecheck)
	require.NoError(t, h.r.ReconcileUnsettled(context.Background()))
	assert.Equal(t, attempts.StateCancelled, h.attempt(t, got.UID).State, "reconciliation reads it back")
	assert.Len(t, h.writer.cancels, 1, "never sent again")
}

func TestACancellationWhoseOutcomeIsUnknownIsReadBackWithinItsRequest(t *testing.T) {
	got, _, h := cancelCalls(t, fastDelays, func(h *harness) {
		h.writer.cancelErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
		h.writer.cancelApplied = true
	})

	assert.Equal(t, attempts.StateCancelled, got.State, "Cvent applied it")
	assert.Len(t, h.writer.cancels, 1)
}

func TestACancellationAlreadyReadBackIsNotReadAgainWithinTheRequest(t *testing.T) {
	h := newHarness(t)
	a := h.confirmedRegistration(t)
	h.writer.cancelLag = true
	_, err := h.cancel(t, a.UID)
	require.NoError(t, err)

	run := func(delays []time.Duration) int32 {
		h.r.cancelDelays = delays
		before := h.writer.calls.Load()
		got, err := h.cancel(t, a.UID)
		require.NoError(t, err)
		require.Equal(t, attempts.StateConfirmed, got.State)
		return h.writer.calls.Load() - before
	}
	assert.Equal(t, run(nil), run(fastDelays), "a cancellation not sent by this request is not read back by it")
	assert.Len(t, h.writer.cancels, 1)
}

func TestACancellationCventRefusedIsNotReadBack(t *testing.T) {
	run := func(delays []time.Duration) int32 {
		h := newHarness(t)
		a := h.confirmedRegistration(t)
		h.writer.cancelErr = &cvent.Error{Reason: cvent.ReasonRejected, Status: 400}
		h.r.cancelDelays = delays
		before := h.writer.calls.Load()
		_, err := h.cancel(t, a.UID)
		var refused *CancelError
		require.ErrorAs(t, err, &refused)
		return h.writer.calls.Load() - before
	}
	assert.Equal(t, run(nil), run(fastDelays))
}

func TestAPausedQuotaSkipsTheCancellationsReadBack(t *testing.T) {
	_, without, _ := cancelCalls(t, nil, func(h *harness) { h.writer.cancelLag = true })
	start := time.Now()
	got, with, _ := cancelCalls(t, []time.Duration{time.Hour}, func(h *harness) {
		h.writer.cancelLag = true
		h.writer.onCancel = func() { h.r.quota.Pause(context.Background(), time.Now().Add(time.Hour)) }
	})
	assert.Less(t, time.Since(start), 5*time.Second, "not held while the quota is paused")
	assert.Equal(t, attempts.StateConfirmed, got.State)
	assert.Equal(t, without, with, "no Cvent read while the quota is paused")
}

func TestACancellationConfirmedWithinItsRequestIsMeasured(t *testing.T) {
	h := newHarness(t)
	a := h.confirmedRegistration(t)
	reader := sdkmetric.NewManualReader()
	WithMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))(h.r)
	h.r.cancelDelays = fastDelays

	got, err := h.cancel(t, a.UID)
	require.NoError(t, err)
	require.Equal(t, attempts.StateCancelled, got.State)

	assert.Equal(t, map[attribute.Distinct]int64{
		attrs(attribute.String("operation", opCancel)):        1,
		attrs(attribute.String("operation", opCancelConfirm)): 1,
	}, collected(t, reader)[MetricCventCalls])
}

func TestCancellationsAreReadBackWithinTheirRequestByDefault(t *testing.T) {
	r := NewRegistrar(nil, nil, nil)
	assert.Equal(t, cancelDelays, r.cancelDelays)
	assert.Equal(t, cancelBudget, r.cancelBudget)
	var total time.Duration
	for _, d := range cancelDelays {
		total += d
	}
	assert.GreaterOrEqual(t, total, 7*time.Second, "Cvent shows a cancellation about 7 seconds after accepting it")
	assert.Less(t, total, cancelBudget, "the last read fits in the budget")
	assert.LessOrEqual(t, cancelBudget, 15*time.Second, "well within the server's write timeout")
}

func TestTheCancellationsReadsBackStopAtTheirBudget(t *testing.T) {
	h := newHarness(t)
	a := h.confirmedRegistration(t)
	h.writer.cancelLag = true
	h.r.cancelDelays = []time.Duration{time.Millisecond, time.Hour}
	h.r.cancelBudget = 100 * time.Millisecond
	start := time.Now()

	got, err := h.cancel(t, a.UID)

	require.NoError(t, err)
	assert.Less(t, time.Since(start), 5*time.Second, "not held past the budget")
	assert.Equal(t, attempts.StateConfirmed, got.State, "left to reconciliation")
}

func TestACancellationsReadBackIsNotTheSubmissions(t *testing.T) {
	// A registration's delays alone do not read a cancellation back.
	_, calls, _ := cancelCalls(t, nil, func(h *harness) { h.r.confirmDelays = fastDelays; h.writer.cancelLag = true })
	assert.Equal(t, int32(3), calls, "the checks and the cancellation only")
}

func TestTheCancellationsReadsBackEndOnceCventShowsIt(t *testing.T) {
	h := newHarness(t)
	a := h.confirmedRegistration(t)
	h.r.cancelDelays = []time.Duration{time.Millisecond, time.Hour}
	h.r.cancelBudget = time.Hour
	done := make(chan *attempts.Attempt, 1)
	go func() {
		got, err := h.cancel(t, a.UID)
		assert.NoError(t, err)
		done <- got
	}()
	select {
	case got := <-done:
		assert.Equal(t, attempts.StateCancelled, got.State)
	case <-time.After(5 * time.Second):
		t.Fatal("the request was held after Cvent showed the cancellation")
	}
}
