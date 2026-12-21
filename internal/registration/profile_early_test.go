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
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/profile"
)

// startedProfiles is a profile reader that says when a read starts.
type startedProfiles struct {
	profile profile.Profile
	started chan struct{}
	mu      sync.Mutex
	reads   int
}

func (p *startedProfiles) Profile(context.Context, string) (profile.Profile, error) {
	p.mu.Lock()
	p.reads++
	first := p.reads == 1
	p.mu.Unlock()
	if first {
		close(p.started)
	}
	return p.profile, nil
}

func (p *startedProfiles) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reads
}

func TestTheProfileIsReadWhileTheContactIsScreened(t *testing.T) {
	h := existing(t)
	profiles := &startedProfiles{profile: fullProfile, started: make(chan struct{})}
	h.r.profiles = profiles
	overlapped := false
	h.writer.onScreen = func() {
		select {
		case <-profiles.started:
			overlapped = true
		case <-time.After(2 * time.Second):
		}
	}
	d := prefilled
	d.JobTitle = "Director"

	a := h.submit(t, "key-1", d)

	assert.Equal(t, attempts.StateAwaitingConfirmation, a.State)
	assert.True(t, overlapped, "the profile read starts before screening reads Cvent, not after it")
	assert.Equal(t, 1, profiles.count(), "read once, and used to tell what changed")
	assert.Equal(t, []cvent.ContactUpdate{{Title: "Director"}}, h.writer.contactUpdates)
}

func TestNoProfileIsReadEarlyWithoutTheDetailsOrTheContact(t *testing.T) {
	h := newHarness(t)
	profiles := &startedProfiles{profile: fullProfile, started: make(chan struct{})}
	h.r.profiles = profiles

	h.submit(t, "key-1", prefilled)

	assert.Zero(t, profiles.count(), "a contact created from the details needs no profile")

	h = existing(t)
	profiles = &startedProfiles{profile: fullProfile, started: make(chan struct{})}
	h.r.profiles = profiles
	_, err := h.r.Register(context.Background(), who, h.request("key-2"))
	require.NoError(t, err)
	assert.Zero(t, profiles.count(), "without details the existing contact is reused as it is")
}

// slowProfiles is a profile reader whose read takes a while.
type slowProfiles struct {
	mu       sync.Mutex
	finished bool
}

func (p *slowProfiles) Profile(context.Context, string) (profile.Profile, error) {
	time.Sleep(200 * time.Millisecond)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.finished = true
	return fullProfile, nil
}

func (p *slowProfiles) done() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.finished
}

func TestAProfileReadStartedEarlyEndsWithTheLookup(t *testing.T) {
	h := existing(t)
	h.writer.attendees[contactID] = []cvent.Attendee{{ID: attendee, Status: "Accepted"}}
	profiles := &slowProfiles{}
	h.r.profiles = profiles

	a := h.submit(t, "key-1", prefilled)

	assert.Equal(t, CodeAlreadyRegistered, a.ErrorCode)
	assert.True(t, profiles.done(), "a read screening outran has finished before the answer: none outlives the request")
	assert.Empty(t, h.writer.contactUpdates)
}
