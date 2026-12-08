// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

// confirmedRegistration registers the person and confirms it from Cvent.
func (h *harness) confirmedRegistration(t *testing.T) *attempts.Attempt {
	t.Helper()
	a := h.register(t, "key-1")
	h.inCvent(nil)
	h.pass(t)
	a = h.attempt(t, a.UID)
	require.Equal(t, attempts.StateConfirmed, a.State)
	return a
}

func (h *harness) cancel(t *testing.T, uid string) (*attempts.Attempt, error) {
	t.Helper()
	return h.r.Cancel(context.Background(), lfid, uid)
}

func TestACancellationIsSentToCventAndReadBack(t *testing.T) {
	h := newHarness(t)
	a := h.confirmedRegistration(t)
	h.writer.cancelLag = true
	calls := h.writer.calls.Load()

	got, err := h.cancel(t, a.UID)

	require.NoError(t, err)
	assert.Equal(t, calls+3, h.writer.calls.Load(), "the attendee and its orders are read, then it is cancelled")
	assert.Equal(t, []cvent.Cancellation{{AttendeeID: attendee, EventID: cventEventID, ContactID: contactID,
		AdmissionItemID: itemID}}, h.writer.cancels)
	assert.Equal(t, attempts.StateConfirmed, got.State, "until Cvent shows it")
	assert.True(t, got.Progress.CancelPending(time.Now().Add(time.Duration(h.skew.Load()))))

	h.advance(attempts.CancelRecheck)
	require.NoError(t, h.r.ReconcileUnsettled(context.Background()))
	assert.Equal(t, attempts.StateConfirmed, h.attempt(t, a.UID).State, "Cvent does not show it yet")

	h.writer.showCancellation(attendee)
	h.advance(attempts.CancelRecheck)
	require.NoError(t, h.r.ReconcileUnsettled(context.Background()))
	got = h.attempt(t, a.UID)
	assert.Equal(t, attempts.StateCancelled, got.State, "read back a minute later")
	assert.Empty(t, got.ConfirmationNumber)
	assert.Len(t, h.writer.cancels, 1, "sent once")
	unsettled, err := h.store.Unsettled(context.Background())
	require.NoError(t, err)
	assert.Empty(t, unsettled)
}

func TestCancellingAgainReadsCventFirst(t *testing.T) {
	h := newHarness(t)
	a := h.confirmedRegistration(t)
	h.writer.cancelLag = true
	_, err := h.cancel(t, a.UID)
	require.NoError(t, err)

	h.writer.showCancellation(attendee)
	got, err := h.cancel(t, a.UID)

	require.NoError(t, err)
	assert.Equal(t, attempts.StateCancelled, got.State, "found cancelled: recorded without a write")
	assert.Len(t, h.writer.cancels, 1)

	calls := h.writer.calls.Load()
	got, err = h.cancel(t, a.UID)
	require.NoError(t, err)
	assert.Equal(t, attempts.StateCancelled, got.State)
	assert.Equal(t, calls, h.writer.calls.Load(), "a cancelled registration reads nothing")
}

func TestARegistrationCventNoLongerShowsAsTheirsIsRecordedCancelledWithoutAWrite(t *testing.T) {
	for name, change := range map[string]func(*cvent.Attendee){
		"cancelled in Cvent":       func(at *cvent.Attendee) { at.Status = "Cancelled" },
		"moved to another contact": func(at *cvent.Attendee) { at.ContactID = "c7c7c7c7-0000-4000-8000-000000000007" },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			a := h.confirmedRegistration(t)
			h.inCvent(change)

			got, err := h.cancel(t, a.UID)

			require.NoError(t, err)
			assert.Equal(t, attempts.StateCancelled, got.State)
			assert.Empty(t, h.writer.cancels)
		})
	}
}

func TestOnlyTheOwnersConfirmedRegistrationMadeHereIsCancelled(t *testing.T) {
	t.Run("someone else's", func(t *testing.T) {
		h := newHarness(t)
		a := h.confirmedRegistration(t)
		calls := h.writer.calls.Load()
		_, err := h.r.Cancel(context.Background(), "asmith", a.UID)
		require.ErrorIs(t, err, ErrNotOwner)
		assert.Equal(t, calls, h.writer.calls.Load())
	})
	t.Run("not confirmed", func(t *testing.T) {
		h := newHarness(t)
		a := h.register(t, "key-1")
		require.NotEqual(t, attempts.StateConfirmed, a.State)
		calls := h.writer.calls.Load()
		_, err := h.cancel(t, a.UID)
		var ce *CancelError
		require.ErrorAs(t, err, &ce)
		assert.Equal(t, CodeNotCancellable, ce.Code)
		assert.Equal(t, calls, h.writer.calls.Load())
	})
	t.Run("made in Cvent", func(t *testing.T) {
		h := newHarness(t)
		h.madeInCventFor(lfid, nil)
		require.Equal(t, WebhookLinked, h.external(t, "InviteeOrGuestAccepted"))
		a, err := h.store.ByAttendee(context.Background(), madeInCvent)
		require.NoError(t, err)
		calls := h.writer.calls.Load()
		_, err = h.cancel(t, a.UID)
		var ce *CancelError
		require.ErrorAs(t, err, &ce)
		assert.Equal(t, CodeCancelInCvent, ce.Code, "it may be paid; Cvent refunds")
		assert.Equal(t, calls, h.writer.calls.Load())
	})
	t.Run("unknown", func(t *testing.T) {
		h := newHarness(t)
		_, err := h.cancel(t, "0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b")
		require.ErrorIs(t, err, attempts.ErrNotFound)
	})
}

func TestACancellationSendsTheTicketCventHolds(t *testing.T) {
	h := newHarness(t)
	a := h.confirmedRegistration(t)
	const changed = "d1d1d1d1-0000-4000-8000-000000000001"
	h.inCvent(func(at *cvent.Attendee) { at.AdmissionItemID = changed })

	_, err := h.cancel(t, a.UID)

	require.NoError(t, err)
	require.Len(t, h.writer.cancels, 1)
	assert.Equal(t, changed, h.writer.cancels[0].AdmissionItemID, "Cvent's current ticket, which it requires")
}

func TestACancellationWhoseOutcomeIsUnknownIsReadBack(t *testing.T) {
	h := newHarness(t)
	a := h.confirmedRegistration(t)
	h.writer.cancelErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	h.writer.cancelApplied = true

	got, err := h.cancel(t, a.UID)

	require.NoError(t, err, "answered as pending: Cvent may have applied it")
	assert.Equal(t, attempts.StateConfirmed, got.State)
	assert.True(t, got.Progress.CancelPending(time.Now().Add(time.Duration(h.skew.Load()))))
	h.advance(attempts.CancelRecheck)
	require.NoError(t, h.r.ReconcileUnsettled(context.Background()))
	assert.Equal(t, attempts.StateCancelled, h.attempt(t, a.UID).State)
}

func TestACancellationIsNeverSentAgainWhileItIsReadBack(t *testing.T) {
	h := newHarness(t)
	a := h.confirmedRegistration(t)
	h.writer.cancelLag = true
	_, err := h.cancel(t, a.UID)
	require.NoError(t, err)

	got, err := h.cancel(t, a.UID)

	require.NoError(t, err)
	assert.Equal(t, attempts.StateConfirmed, got.State, "still pending")
	assert.Len(t, h.writer.cancels, 1, "Cvent still shows it accepted, yet it is not sent again")
}

func TestCancellingAgainWhileReadBackRechecksNothing(t *testing.T) {
	for name, set := range map[string]func(h *harness, a *attempts.Attempt){
		"orders unreadable": func(h *harness, _ *attempts.Attempt) {
			h.writer.ordersErr = &cvent.Error{Reason: cvent.ReasonServerError, Status: 503}
		},
		"now charged": func(h *harness, a *attempts.Attempt) {
			h.writer.orders[a.AttendeeID] = []cvent.Order{{AmountDue: 10}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			a := h.confirmedRegistration(t)
			h.writer.cancelLag = true
			_, err := h.cancel(t, a.UID)
			require.NoError(t, err)
			set(h, a)

			got, err := h.cancel(t, a.UID)

			require.NoError(t, err, "the cancellation was sent; it is only read back")
			assert.Equal(t, attempts.StateConfirmed, got.State)
			assert.Len(t, h.writer.cancels, 1)
		})
	}
}

func TestConcurrentCancellationsSendOne(t *testing.T) {
	h := newHarness(t)
	a := h.confirmedRegistration(t)
	h.writer.cancelLag = true
	const n = 4
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Go(func() { _, errs[i] = h.cancel(t, a.UID) })
	}
	wg.Wait()

	for _, err := range errs {
		require.NoError(t, err)
	}
	assert.Len(t, h.writer.cancels, 1)
}

func TestACancellationCventRefusesSendsThePersonToCvent(t *testing.T) {
	for name, refusal := range map[string]error{
		"rejected":      &cvent.Error{Reason: cvent.ReasonRejected, Status: 400},
		"invalid input": &cvent.Error{Reason: cvent.ReasonInvalidInput},
		"forbidden":     &cvent.Error{Reason: cvent.ReasonForbidden, Status: 403},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			a := h.confirmedRegistration(t)
			h.writer.cancelErr = refusal

			_, err := h.cancel(t, a.UID)

			var ce *CancelError
			require.ErrorAs(t, err, &ce)
			assert.Equal(t, CodeCancelInCvent, ce.Code, "retrying would be refused again")
			got := h.attempt(t, a.UID)
			assert.Equal(t, attempts.StateConfirmed, got.State)
			assert.True(t, got.Progress.CancelSentAt.IsZero(), "not read back")
		})
	}
}

func TestACancellationNotSentForAnOutageCanBeSentAgain(t *testing.T) {
	h := newHarness(t)
	a := h.confirmedRegistration(t)
	h.writer.cancelErr = &cvent.Error{Reason: cvent.ReasonRateLimited, Status: 429}

	_, err := h.cancel(t, a.UID)

	var ce *cvent.Error
	require.ErrorAs(t, err, &ce)
	assert.True(t, h.attempt(t, a.UID).Progress.CancelSentAt.IsZero())
	h.writer.cancelErr = nil
	_, err = h.cancel(t, a.UID)
	require.NoError(t, err)
	assert.Len(t, h.writer.cancels, 2)
}

func TestNothingIsSentWhenCventCannotShowTheRegistrationAsTheirs(t *testing.T) {
	for name, tc := range map[string]struct {
		change  func(*harness)
		wantErr error
		code    string
	}{
		"unavailable": {change: func(h *harness) {
			h.writer.readErr = &cvent.Error{Reason: cvent.ReasonServerError, Status: 503}
		}},
		"not found": {change: func(h *harness) {
			h.writer.mu.Lock()
			delete(h.writer.byID, attendee)
			h.writer.mu.Unlock()
		}, wantErr: ErrCancelUnconfirmed},
		"no contact shown": {change: func(h *harness) {
			h.inCvent(func(at *cvent.Attendee) { at.ContactID = "" })
		}, wantErr: ErrCancelUnconfirmed},
		"another event": {change: func(h *harness) {
			h.inCvent(func(at *cvent.Attendee) { at.EventID = "0e0e0e0e-0000-4000-8000-000000000000" })
		}, wantErr: ErrCancelUnconfirmed},
		"not accepted": {change: func(h *harness) {
			h.inCvent(func(at *cvent.Attendee) { at.Status = "Pending Approval" })
		}, code: CodeCancelInCvent},
		"charged": {change: func(h *harness) {
			h.writer.mu.Lock()
			h.writer.orders[attendee] = []cvent.Order{{ID: "order-1", AttendeeID: attendee, AmountDue: 50}}
			h.writer.mu.Unlock()
		}, code: CodeCancelInCvent},
		"orders unreadable": {change: func(h *harness) {
			h.writer.mu.Lock()
			h.writer.ordersErr = &cvent.Error{Reason: cvent.ReasonBadResponse}
			h.writer.mu.Unlock()
		}, code: CodeCancelInCvent},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			a := h.confirmedRegistration(t)
			tc.change(h)

			_, err := h.cancel(t, a.UID)

			require.Error(t, err)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			}
			if tc.code != "" {
				var ce *CancelError
				require.ErrorAs(t, err, &ce)
				assert.Equal(t, tc.code, ce.Code)
			}
			assert.Empty(t, h.writer.cancels)
			got := h.attempt(t, a.UID)
			assert.Equal(t, attempts.StateConfirmed, got.State)
			assert.True(t, got.Progress.CancelSentAt.IsZero())
		})
	}
}

func TestACancellationOfAPastEventIsStillReadBack(t *testing.T) {
	h := newHarness(t)
	a := h.confirmedRegistration(t)
	h.reader.event.EndDate = time.Now().Add(-30 * 24 * time.Hour).UTC().Format(time.RFC3339)
	h.writer.cancelLag = true
	_, err := h.cancel(t, a.UID)
	require.NoError(t, err)
	h.writer.showCancellation(attendee)

	h.advance(attempts.CancelRecheck)
	require.NoError(t, h.r.ReconcileUnsettled(context.Background()))

	assert.Equal(t, attempts.StateCancelled, h.attempt(t, a.UID).State)
}

func TestAPastEventsCancellationUnresolvedAfterTheFastReadsIsReadBackDaily(t *testing.T) {
	h := newHarness(t)
	a := h.confirmedRegistration(t)
	h.reader.event.EndDate = time.Now().Add(-30 * 24 * time.Hour).UTC().Format(time.RFC3339)
	h.writer.cancelLag = true
	_, err := h.cancel(t, a.UID)
	require.NoError(t, err)
	h.advance(attempts.CancelReadBack)
	require.NoError(t, h.r.ReconcileUnsettled(context.Background()))
	require.Equal(t, attempts.StateConfirmed, h.attempt(t, a.UID).State)

	h.writer.showCancellation(attendee)
	h.advance(attempts.ConfirmedRecheck)
	require.NoError(t, h.r.ReconcileAll(context.Background()))

	assert.Equal(t, attempts.StateCancelled, h.attempt(t, a.UID).State, "the daily check still reads it back")
}
