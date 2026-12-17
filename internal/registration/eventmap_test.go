// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/snowflake"
)

// mappingSource serves event mappings, one read at a time, counting reads.
type mappingSource struct {
	mu    sync.Mutex
	rows  []snowflake.EventMapping
	err   error
	reads int
	// read, when set, receives once per read.
	read chan struct{}
}

func (s *mappingSource) EventMappings(context.Context) ([]snowflake.EventMapping, error) {
	s.mu.Lock()
	s.reads++
	rows, err, read := s.rows, s.err, s.read
	s.mu.Unlock()
	if read != nil {
		read <- struct{}{}
	}
	return rows, err
}

func (s *mappingSource) set(rows []snowflake.EventMapping, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows, s.err = rows, err
}

func TestTheEventMapHoldsEachValidUnambiguousRealEvent(t *testing.T) {
	m := newEventMap(&mappingSource{rows: []snowflake.EventMapping{
		{EventUID: "lfmZSsBde09Nb7LMue", CventEventID: "6B0E14BF-42C2-4621-A35C-9D0B3EEB8042"},
		{EventUID: "a0A2M00000UD2ueUAD", CventEventID: " b7f5cd4b-ec78-4216-ade9-56427f157689 "},
		// A test event is left out.
		{EventUID: "lfTest", CventEventID: "11111111-0000-4000-8000-000000000001", Test: true},
		// Malformed or missing IDs are left out.
		{EventUID: "", CventEventID: "22222222-0000-4000-8000-000000000002"},
		{EventUID: "lf bad", CventEventID: "33333333-0000-4000-8000-000000000003"},
		{EventUID: "lfNoCvent", CventEventID: ""},
		{EventUID: "lfNotUUID", CventEventID: "1051927"},
		// A Cvent event two LFX events claim is left out, a test event's
		// claim included.
		{EventUID: "lfDup1", CventEventID: "44444444-0000-4000-8000-000000000004"},
		{EventUID: "lfDup2", CventEventID: "44444444-0000-4000-8000-000000000004"},
		{EventUID: "lfReal", CventEventID: "55555555-0000-4000-8000-000000000005"},
		{EventUID: "lfTestTwin", CventEventID: "55555555-0000-4000-8000-000000000005", Test: true},
		// The same pair twice is one claim.
		{EventUID: "lfTwice", CventEventID: "66666666-0000-4000-8000-000000000006"},
		{EventUID: "lfTwice", CventEventID: "66666666-0000-4000-8000-000000000006"},
	}})
	uid, ok := m.EventUID("6b0e14bf-42c2-4621-a35c-9d0b3eeb8042")
	assert.False(t, ok, "nothing until the map is read")
	assert.Empty(t, uid)

	require.NoError(t, m.Refresh(t.Context()))
	for cventID, want := range map[string]string{
		"6b0e14bf-42c2-4621-a35c-9d0b3eeb8042": "lfmZSsBde09Nb7LMue",
		"6B0E14BF-42C2-4621-A35C-9D0B3EEB8042": "lfmZSsBde09Nb7LMue",
		"B7F5CD4B-EC78-4216-ADE9-56427F157689": "a0A2M00000UD2ueUAD",
		"66666666-0000-4000-8000-000000000006": "lfTwice",
	} {
		uid, ok := m.EventUID(cventID)
		assert.True(t, ok, cventID)
		assert.Equal(t, want, uid, cventID)
	}
	for _, cventID := range []string{
		"11111111-0000-4000-8000-000000000001", "22222222-0000-4000-8000-000000000002",
		"33333333-0000-4000-8000-000000000003", "44444444-0000-4000-8000-000000000004",
		"55555555-0000-4000-8000-000000000005", "77777777-0000-4000-8000-000000000007",
	} {
		_, ok := m.EventUID(cventID)
		assert.False(t, ok, cventID)
	}
}

func TestBuildEventMapCountsWhatItLeavesOut(t *testing.T) {
	_, report := buildEventMap([]snowflake.EventMapping{
		{EventUID: "lfA", CventEventID: "11111111-0000-4000-8000-000000000001", Test: true},
		{EventUID: "", CventEventID: "22222222-0000-4000-8000-000000000002"},
		{EventUID: "lfB", CventEventID: "x"},
		{EventUID: "lfC", CventEventID: "44444444-0000-4000-8000-000000000004"},
		{EventUID: "lfD", CventEventID: "44444444-0000-4000-8000-000000000004"},
	})
	assert.Equal(t, eventMapReport{test: 1, invalid: 2, ambiguous: 1}, report)
}

func TestANilEventMapMapsNothing(t *testing.T) {
	var m *EventMap
	_, ok := m.EventUID("6b0e14bf-42c2-4621-a35c-9d0b3eeb8042")
	assert.False(t, ok)
}

func TestAFailedReadKeepsTheMapReadBefore(t *testing.T) {
	src := &mappingSource{rows: []snowflake.EventMapping{
		{EventUID: "lfA", CventEventID: "11111111-0000-4000-8000-000000000001"},
	}}
	m := newEventMap(src)
	require.NoError(t, m.Refresh(t.Context()))
	boom := errors.New("snowflake down")
	src.set(nil, boom)
	assert.ErrorIs(t, m.Refresh(t.Context()), boom)
	uid, ok := m.EventUID("11111111-0000-4000-8000-000000000001")
	assert.True(t, ok)
	assert.Equal(t, "lfA", uid)

	src.set([]snowflake.EventMapping{{EventUID: "lfB", CventEventID: "22222222-0000-4000-8000-000000000002"}}, nil)
	require.NoError(t, m.Refresh(t.Context()))
	_, ok = m.EventUID("11111111-0000-4000-8000-000000000001")
	assert.False(t, ok, "a successful read replaces the map")
}

func TestRunReadsAtOnceThenEveryIntervalAndRetriesAFailureSooner(t *testing.T) {
	src := &mappingSource{err: errors.New("down"), read: make(chan struct{})}
	m := newEventMap(src)
	m.interval, m.retry = time.Hour, 10*time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); m.Run(ctx) }()

	next := func(within time.Duration) bool {
		select {
		case <-src.read:
			return true
		case <-time.After(within):
			return false
		}
	}
	require.True(t, next(time.Second), "read at once")
	src.set([]snowflake.EventMapping{{EventUID: "lfA", CventEventID: "11111111-0000-4000-8000-000000000001"}}, nil)
	require.True(t, next(time.Second), "a failure is retried after retry")
	assert.False(t, next(100*time.Millisecond), "a success waits the interval")
	_, ok := m.EventUID("11111111-0000-4000-8000-000000000001")
	assert.True(t, ok)

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not stop with its context")
	}
}

func TestRunStopsWhileAReadFailsAsItsContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	src := &cancellingSource{cancel: cancel}
	m := newEventMap(src)
	m.retry = time.Hour
	done := make(chan struct{})
	go func() { defer close(done); m.Run(ctx) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run waited to retry after its context ended")
	}
}

// cancellingSource ends the context of its first read, then fails it.
type cancellingSource struct{ cancel context.CancelFunc }

func (s *cancellingSource) EventMappings(ctx context.Context) ([]snowflake.EventMapping, error) {
	s.cancel()
	return nil, ctx.Err()
}

func TestAChangedMapIsLoggedAtInfoEvenWithTheSameCount(t *testing.T) {
	logs := captureLogs(t)
	a := "11111111-0000-4000-8000-000000000001"
	src := &mappingSource{rows: []snowflake.EventMapping{{EventUID: "lfA", CventEventID: a}}}
	m := newEventMap(src)
	reads := func() int { return strings.Count(logs.String(), `msg="event map read"`) }

	require.NoError(t, m.Refresh(t.Context()))
	assert.Equal(t, 1, reads(), "the first read")
	require.NoError(t, m.Refresh(t.Context()))
	assert.Equal(t, 1, reads(), "an unchanged map is logged at debug")
	src.set([]snowflake.EventMapping{{EventUID: "lfB", CventEventID: a}}, nil)
	require.NoError(t, m.Refresh(t.Context()))
	assert.Equal(t, 2, reads(), "the same Cvent event mapped to another LFX event")
	src.set([]snowflake.EventMapping{{EventUID: "lfB", CventEventID: "22222222-0000-4000-8000-000000000002"}}, nil)
	require.NoError(t, m.Refresh(t.Context()))
	assert.Equal(t, 3, reads(), "another Cvent event in its place")
}
