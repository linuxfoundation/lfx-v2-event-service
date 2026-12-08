// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

func TestRegistrationIsPurgedNinetyDaysAfterItsEventEnds(t *testing.T) {
	h := newHarness(t)
	a := h.register(t, "key-1")
	h.reader.event.EndDate = time.Now().Add(-89 * 24 * time.Hour).UTC().Format("2006-01-02T15:04:05.000Z")
	h.reader.event.Status = "Completed"

	purged, err := h.r.PurgeExpired(context.Background())
	require.NoError(t, err)
	assert.Zero(t, purged)
	h.attempt(t, a.UID)

	h.advance(2 * 24 * time.Hour)
	purged, err = h.r.PurgeExpired(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, purged)
	_, err = h.store.Get(context.Background(), a.UID)
	assert.ErrorIs(t, err, attempts.ErrNotFound)
}

func TestReservationOfAnEventStillOpenInCventOutlivesItsEndDate(t *testing.T) {
	h := newHarness(t)
	a := h.register(t, "key-1")
	h.reader.event.EndDate = time.Now().Add(-200 * 24 * time.Hour).UTC().Format(time.RFC3339)

	for range 100 {
		h.advance(10 * 24 * time.Hour)
		require.NoError(t, h.r.ReconcileAll(context.Background()))
		purged, err := h.r.PurgeExpired(context.Background())
		require.NoError(t, err)
		require.Zero(t, purged, "an Active event still takes registrations, so its reservation is kept")
	}
	h.attempt(t, a.UID)
}

func TestEventEnd(t *testing.T) {
	end := time.Date(2027, 2, 3, 3, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		eventUID string
		status   string
		endDate  string
		err      error
		phase    attempts.EventPhase
	}{
		"closed":         {eventUID, "Completed", "2027-02-03T03:00:00.000Z", nil, attempts.EventClosed},
		"still active":   {eventUID, "Active", "2027-02-03T03:00:00.000Z", nil, attempts.EventOpen},
		"not configured": {"other-event", "Completed", "2027-02-03T03:00:00.000Z", nil, attempts.EventUnknown},
		"not in Cvent":   {eventUID, "Completed", "", &cvent.Error{Reason: cvent.ReasonNotFound, Status: 404}, attempts.EventUnknown},
		"no end time":    {eventUID, "Completed", "2027-02-03", nil, attempts.EventUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.reader.event.Status = tc.status
			h.reader.event.EndDate = tc.endDate
			h.reader.eventErr = tc.err

			at, phase, err := h.r.readEventEnd(context.Background(), tc.eventUID)

			require.NoError(t, err)
			assert.Equal(t, tc.phase, phase)
			if tc.phase == attempts.EventClosed {
				assert.True(t, end.Equal(at))
			}
		})
	}
}

func TestUnreadableEventEndKeepsTheRegistration(t *testing.T) {
	h := newHarness(t)
	a := h.register(t, "key-1")
	h.reader.eventErr = &cvent.Error{Reason: cvent.ReasonQuotaExhausted, Status: 429}
	h.advance(500 * 24 * time.Hour)

	purged, err := h.r.PurgeExpired(context.Background())

	require.Error(t, err)
	assert.Zero(t, purged)
	h.attempt(t, a.UID)
	assert.True(t, h.r.paused(), "an exhausted quota pauses background reads")

	reads := h.reader.reads.Load()
	purged, err = h.r.PurgeExpired(context.Background())
	require.NoError(t, err)
	assert.Zero(t, purged)
	assert.Equal(t, reads, h.reader.reads.Load(), "nothing is read while the quota is paused")
}

func TestScansPurgeAtMostDaily(t *testing.T) {
	h := newHarness(t)
	first := h.register(t, "key-1")
	h.reader.event.EndDate = time.Now().Add(-100 * 24 * time.Hour).UTC().Format(time.RFC3339)
	h.reader.event.Status = "Completed"

	h.r.purgeIfDue(context.Background())
	_, err := h.store.Get(context.Background(), first.UID)
	require.ErrorIs(t, err, attempts.ErrNotFound, "the first scan purges")

	h.reader.event.Status = "Active"
	second := h.register(t, "key-2")
	h.reader.event.Status = "Completed"
	h.r.purgeIfDue(context.Background())
	h.attempt(t, second.UID)

	h.r.rs.lastPurge = time.Now().Add(-purgeInterval)
	h.r.purgeIfDue(context.Background())
	_, err = h.store.Get(context.Background(), second.UID)
	assert.ErrorIs(t, err, attempts.ErrNotFound, "a day later the next scan purges")
}

func TestDailyChecksDoNotKeepARegistrationPastRetention(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	a := h.register(t, "key-1")
	h.inCvent(nil)
	h.pass(t)
	require.Equal(t, attempts.StateConfirmed, h.attempt(t, a.UID).State)
	// Cvent gives the closed event's end without a time, so its end is
	// unknown and the confirmed registration is still checked daily.
	h.reader.event.Status, h.reader.event.EndDate = "Completed", "2027-02-03"
	checks := h.attempt(t, a.UID).Progress.LastReconciledAt

	for range 39 {
		h.advance(10 * 24 * time.Hour)
		require.NoError(t, h.r.ReconcileAll(ctx))
		purged, err := h.r.PurgeExpired(ctx)
		require.NoError(t, err)
		require.Zero(t, purged)
	}
	got := h.attempt(t, a.UID)
	require.Equal(t, attempts.StateConfirmed, got.State)
	require.True(t, got.Progress.LastReconciledAt.After(checks), "the checks ran")

	h.advance(time.Minute + 10*24*time.Hour)
	require.NoError(t, h.r.ReconcileAll(ctx))
	purged, err := h.r.PurgeExpired(ctx)

	require.NoError(t, err)
	assert.Equal(t, 1, purged, "400 days after confirmation, however often it was checked")
}

func TestEventLeftActiveLongAfterItsEndIsReported(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	h := newHarness(t)

	h.reader.event.EndDate = time.Now().Add(-89 * 24 * time.Hour).UTC().Format(time.RFC3339)
	_, phase, err := h.r.readEventEnd(context.Background(), eventUID)
	require.NoError(t, err)
	require.Equal(t, attempts.EventOpen, phase)
	assert.NotContains(t, logs.String(), "still Active")

	h.reader.event.EndDate = time.Now().Add(-91 * 24 * time.Hour).UTC().Format(time.RFC3339)
	_, phase, err = h.r.readEventEnd(context.Background(), eventUID)
	require.NoError(t, err)
	assert.Equal(t, attempts.EventOpen, phase, "its registrations are still kept")
	assert.Contains(t, logs.String(), "event still Active in Cvent long after its end")
	assert.Contains(t, logs.String(), "event_uid="+eventUID)
}
