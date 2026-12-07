// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package cvent

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDailyQuotaStopsEveryClientSharingTheGateUntilMidnightUTC(t *testing.T) {
	exhausted := false
	api := func(w http.ResponseWriter, _ *http.Request, n int) {
		if exhausted {
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"message": "Limit Exceeded"})
			return
		}
		event(w, nil, n)
	}
	gate := &LocalQuotaGate{}
	now := time.Date(2026, 12, 7, 18, 30, 0, 0, time.UTC)
	newClient := func() (*Client, *fakeCvent) {
		c, fake, _ := newTestClient(t, api)
		c.gate = gate
		c.now = func() time.Time { return now }
		return c, fake
	}
	first, _ := newClient()
	other, otherFake := newClient()
	_, err := other.GetEvent(context.Background(), eventID)
	require.NoError(t, err, "the other client holds a token from before")
	sent := len(otherFake.calls)
	exhausted = true

	_, err = first.GetEvent(context.Background(), eventID)
	require.Equal(t, fail(ReasonQuotaExhausted, http.StatusTooManyRequests), err)
	assert.Equal(t, time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC), gate.PausedUntil(), "the quota resets at midnight UTC")

	_, err = other.GetEvent(context.Background(), eventID)
	assert.Equal(t, fail(ReasonQuotaExhausted, 0), err)
	_, err = other.CreateAttendee(context.Background(), newAttendee())
	assert.Equal(t, fail(ReasonQuotaExhausted, 0), err, "a write is refused unsent, so nothing was created")
	assert.Len(t, otherFake.calls, sent, "no request while the quota is exhausted")

	exhausted = false
	now = time.Date(2026, 12, 8, 0, 0, 1, 0, time.UTC)
	_, err = other.GetEvent(context.Background(), eventID)
	assert.NoError(t, err, "calls resume once the quota has reset")
}

func TestPerSecondRateLimitDoesNotPause(t *testing.T) {
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"message": "Too Many Requests"})
	})
	gate := &LocalQuotaGate{}
	c.gate = gate

	_, err := c.CreateAttendee(context.Background(), newAttendee())

	require.Error(t, err)
	assert.True(t, gate.PausedUntil().IsZero())
}

func TestLocalQuotaGateKeepsTheLaterPause(t *testing.T) {
	g := &LocalQuotaGate{}
	later := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	g.Pause(context.Background(), later)
	g.Pause(context.Background(), later.Add(-24*time.Hour))
	assert.Equal(t, later, g.PausedUntil())
}

// pausingLimiter lets a call through after the quota ran out while it waited.
type pausingLimiter struct {
	gate  *LocalQuotaGate
	pause bool
}

func (l *pausingLimiter) Wait(ctx context.Context) error {
	if l.pause {
		l.gate.Pause(ctx, time.Now().Add(time.Hour))
	}
	return nil
}

func TestCallsQueuedWhenTheQuotaRunsOutAreNotSent(t *testing.T) {
	for name, call := range map[string]func(c *Client) error{
		"read": func(c *Client) error { _, err := c.GetEvent(context.Background(), eventID); return err },
		"write": func(c *Client) error {
			_, err := c.CreateAttendee(context.Background(), newAttendee())
			return err
		},
	} {
		for _, cached := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, token cached %v", name, cached), func(t *testing.T) {
				c, fake, _ := newTestClient(t, event)
				gate := &LocalQuotaGate{}
				limiter := &pausingLimiter{gate: gate}
				c.gate, c.limiter = gate, limiter
				if cached {
					_, err := c.GetEvent(context.Background(), eventID)
					require.NoError(t, err)
				}
				sent := len(fake.calls) + int(fake.tokenCalls.Load())
				limiter.pause = true

				err := call(c)

				assert.Equal(t, fail(ReasonQuotaExhausted, 0), err, "refused unsent, so a write is not uncertain")
				assert.Equal(t, sent, len(fake.calls)+int(fake.tokenCalls.Load()), "nothing sent after the wait")
			})
		}
	}
}
