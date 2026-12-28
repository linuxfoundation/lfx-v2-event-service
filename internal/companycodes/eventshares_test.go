// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package companycodes

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/confirmation"
)

func eventRequest(key string, emails ...string) EventShareRequest {
	return EventShareRequest{EventUID: event, CompanyUID: company, EventSlug: "summit-2027", IdempotencyKey: key,
		Principal: "admin-lfid", SenderName: "Admin Person", Message: "private note", Emails: emails}
}

func newEventSharing(t *testing.T) *sharing {
	t.Helper()
	f := newFixture(t)
	s := &sharing{fixture: f, mailer: &fakeMailer{}, domains: &fakeDomains{domains: []string{"example.com"}}}
	s.Sharing = NewSharing(f.codes, s.domains, s.mailer, ShareConfig{RegisterBaseURL: "https://app.example.org/"})
	return s
}

func TestShareEventSendsThePlainLinkToCompanyAddresses(t *testing.T) {
	s := newEventSharing(t)
	ctx := context.Background()

	result, err := s.ShareEvent(ctx, eventRequest("s1", "a@example.com", " A@Example.com ", "x@gmail.com",
		"b@other.org", "not-an-address"))

	require.NoError(t, err)
	assert.Equal(t, []string{"a@example.com"}, result.Sent)
	assert.Equal(t, []Refusal{{"x@gmail.com", ReasonNotCompanyDomain}, {"b@other.org", ReasonNotCompanyDomain},
		{"not-an-address", ReasonInvalidEmail}}, result.Refused)
	require.Len(t, s.mailer.sent, 1)
	mail := s.mailer.sent[0]
	assert.Contains(t, mail.Text, "https://app.example.org/events/summit-2027/register\n")
	assert.Contains(t, mail.Text, "private note")
	assert.NotContains(t, mail.Text+mail.HTML, "code=")

	history, err := s.EventHistory(ctx, event, company)
	require.NoError(t, err)
	require.Len(t, history, 1)
	assert.Equal(t, "a@example.com", history[0].Email)
	assert.Equal(t, "Admin Person", history[0].SentByName)

	for _, private := range []string{"a@example.com", "x@gmail.com", "private note", "Admin Person", company} {
		assert.NotContains(t, s.stored(t), private)
	}
	for _, private := range []string{"a@example.com", "x@gmail.com", "private note", "Admin Person"} {
		assert.NotContains(t, s.logs.String(), private)
	}

	// Another company reads none of it.
	history, err = s.EventHistory(ctx, event, other)
	require.NoError(t, err)
	assert.Empty(t, history)
	counts, err := s.CompanyEventShares(ctx, other)
	require.NoError(t, err)
	assert.Empty(t, counts)
}

func TestShareEventReplayAndCounts(t *testing.T) {
	s := newEventSharing(t)
	ctx := context.Background()
	first, err := s.ShareEvent(ctx, eventRequest("s1", "a@example.com"))
	require.NoError(t, err)

	again, err := s.ShareEvent(ctx, eventRequest("s1", "a@example.com"))
	require.NoError(t, err)
	assert.Equal(t, first, again)
	assert.Len(t, s.mailer.sent, 1)

	_, err = s.ShareEvent(ctx, eventRequest("s1", "b@example.com"))
	assert.ErrorIs(t, err, ErrConflict)

	// Shared again, an address counts once. Without a slug the link names the event.
	req := eventRequest("s2", "a@example.com", "b@example.com")
	req.EventSlug = ""
	_, err = s.ShareEvent(ctx, req)
	require.NoError(t, err)
	assert.Contains(t, s.mailer.sent[1].Text, "/events/"+event+"/register")
	counts, err := s.CompanyEventShares(ctx, company)
	require.NoError(t, err)
	assert.Equal(t, []EventShareCount{{EventUID: event, SharedCount: 2}}, counts)
}

func TestShareEventNotSentIsRetried(t *testing.T) {
	s := newEventSharing(t)
	ctx := context.Background()
	s.mailer.err = confirmation.ErrNotDelivered

	_, err := s.ShareEvent(ctx, eventRequest("s1", "a@example.com"))
	assert.ErrorIs(t, err, ErrUnavailable)
	history, err := s.EventHistory(ctx, event, company)
	require.NoError(t, err)
	assert.Empty(t, history)

	s.mailer.err = errors.New("lost reply")
	result, err := s.ShareEvent(ctx, eventRequest("s1", "a@example.com"))
	require.NoError(t, err)
	assert.Equal(t, []string{"a@example.com"}, result.Sent)

	s.mailer.err = nil
	_, err = s.ShareEvent(ctx, eventRequest("s1", "a@example.com"))
	require.NoError(t, err)
	assert.Empty(t, s.mailer.sent, "an unknown outcome is not sent again")
}

func TestShareEventRefusals(t *testing.T) {
	s := newEventSharing(t)
	ctx := context.Background()
	many := make([]string, MaxRecipients+1)
	for i := range many {
		many[i] = strings.Repeat("a", i+1) + "@example.com"
	}
	for name, change := range map[string]func(*EventShareRequest){
		"too many":     func(r *EventShareRequest) { r.Emails = many },
		"none":         func(r *EventShareRequest) { r.Emails = nil },
		"long message": func(r *EventShareRequest) { r.Message = strings.Repeat("é", MaxMessageRunes+1) },
		"bad slug":     func(r *EventShareRequest) { r.EventSlug = "../x" },
		"bad company":  func(r *EventShareRequest) { r.CompanyUID = "nope" },
	} {
		req := eventRequest("s1", "a@example.com")
		change(&req)
		_, err := s.ShareEvent(ctx, req)
		assert.ErrorIs(t, err, ErrInvalid, name)
	}

	req := eventRequest("s1", "a@example.com")
	req.EventUID = "not-an-event"
	_, err := s.ShareEvent(ctx, req)
	assert.ErrorIs(t, err, ErrNotAvailable)

	s.domains.domains = nil
	_, err = s.ShareEvent(ctx, eventRequest("s1", "a@example.com"))
	assert.ErrorIs(t, err, ErrUnavailable, "no domains: nothing is sent")
	assert.Empty(t, s.mailer.sent)

	off := NewSharing(s.fixture.codes, s.domains, s.mailer, ShareConfig{})
	_, err = off.CompanyEventShares(ctx, company)
	assert.ErrorIs(t, err, ErrNotAvailable)
}

func TestEventSharesAreDeletedAfterRetention(t *testing.T) {
	s := newEventSharing(t)
	ctx := context.Background()
	s.cvent.endDate = "2027-02-01T00:00:00Z"
	_, err := s.ShareEvent(ctx, eventRequest("s1", "a@example.com", "x@gmail.com"))
	require.NoError(t, err)

	s.now = s.now.AddDate(0, 3, 0)
	require.NoError(t, s.fixture.codes.Count(ctx))
	history, err := s.EventHistory(ctx, event, company)
	require.NoError(t, err)
	assert.Len(t, history, 1, "kept for 90 days after the event")

	s.now = s.now.AddDate(0, 3, 0)
	require.NoError(t, s.fixture.codes.Count(ctx))
	history, err = s.EventHistory(ctx, event, company)
	require.NoError(t, err)
	assert.Empty(t, history)
	assert.NotContains(t, s.stored(t), "eventshare")
}

func TestEventSharesKeepTheirRetentionWhenCventCannotBeRead(t *testing.T) {
	s := newEventSharing(t)
	ctx := context.Background()
	s.cvent.endDate = "2027-02-01T00:00:00Z"
	_, err := s.ShareEvent(ctx, eventRequest("s1", "a@example.com"))
	require.NoError(t, err)
	// Every recipient refused: nothing is sent, and the request is still dated.
	_, err = s.ShareEvent(ctx, eventRequest("s2", "x@gmail.com"))
	require.NoError(t, err)

	s.cvent.eventErr = &cvent.Error{Reason: cvent.ReasonNotFound}
	s.now = s.now.AddDate(0, 6, 0)
	require.NoError(t, s.fixture.codes.Count(ctx))

	assert.NotContains(t, s.stored(t), "eventshare")
}

func TestShareEventWithAnotherSlugIsAConflict(t *testing.T) {
	s := newEventSharing(t)
	ctx := context.Background()
	_, err := s.ShareEvent(ctx, eventRequest("s1", "a@example.com"))
	require.NoError(t, err)

	req := eventRequest("s1", "a@example.com")
	req.EventSlug = "another-event"
	_, err = s.ShareEvent(ctx, req)

	assert.ErrorIs(t, err, ErrConflict)
}

func TestShareEventRefusedOnceCventCannotTakeRegistrations(t *testing.T) {
	for name, change := range map[string]func(*platformFixture){
		"closed":  func(f *platformFixture) { f.cvent.status = "Completed" },
		"removed": func(f *platformFixture) { f.cvent.eventErr = &cvent.Error{Reason: cvent.ReasonNotFound} },
	} {
		t.Run(name, func(t *testing.T) {
			f := newPlatformFixture(t)
			f.load(t)
			mailer := &fakeMailer{}
			sharing := NewSharing(f.codes, &fakeDomains{domains: []string{"example.com"}}, mailer,
				ShareConfig{RegisterBaseURL: "https://app.example.org"})
			change(f)
			req := eventRequest("s1", "a@example.com")
			req.EventUID = "lfOpen"

			_, err := sharing.ShareEvent(context.Background(), req)

			assert.ErrorIs(t, err, ErrNotAvailable)
			assert.Empty(t, mailer.sent)
		})
	}
}

func TestAnUnfinishedShareIsNotSentForARemappedEvent(t *testing.T) {
	f := newPlatformFixture(t)
	f.load(t)
	mailer := &fakeMailer{}
	sharing := NewSharing(f.codes, &fakeDomains{domains: []string{"example.com"}}, mailer,
		ShareConfig{RegisterBaseURL: "https://app.example.org"})
	req := eventRequest("s1", "a@example.com")
	req.EventUID = "lfOpen"
	_, err := sharing.ShareEvent(context.Background(), req)
	require.NoError(t, err)
	sent := len(mailer.sent)
	// The request's recipient is put back to unsent, as after a failed send.
	keys, err := f.codes.store.keys(context.Background(), eventShareOpPrefix+">")
	require.NoError(t, err)
	require.Len(t, keys, 1)
	require.NoError(t, updateJSON(context.Background(), f.codes.store, keys[0], func(op *shareOp) bool {
		op.Items[0].State = itemNew
		return true
	}))

	f.codes.platform = remapped(open2ID)
	_, err = sharing.ShareEvent(context.Background(), req)

	assert.ErrorIs(t, err, ErrNotAvailable)
	assert.Len(t, mailer.sent, sent)
}

func TestAResumedShareKeepsTheLaterEndOfAPostponedEvent(t *testing.T) {
	s := newEventSharing(t)
	ctx := context.Background()
	s.cvent.endDate = "2030-03-04T18:00:00Z"
	s.mailer.err = confirmation.ErrNotDelivered
	_, err := s.ShareEvent(ctx, eventRequest("s1", "a@example.com"))
	require.ErrorIs(t, err, ErrUnavailable)
	keys, err := s.Sharing.codes.store.keys(ctx, eventShareOpPrefix+">")
	require.NoError(t, err)
	require.Len(t, keys, 1)
	// The end recorded for the request is now earlier than the event's.
	require.NoError(t, updateJSON(ctx, s.Sharing.codes.store, keys[0], func(op *shareOp) bool {
		op.End = "2000-01-01T00:00:00Z"
		return true
	}))

	s.mailer.err = nil
	_, err = s.ShareEvent(ctx, eventRequest("s1", "a@example.com"))
	require.NoError(t, err)

	var op shareOp
	_, found, err := s.Sharing.codes.store.getJSON(ctx, keys[0], &op)
	require.NoError(t, err)
	require.True(t, found)
	assert.True(t, endsAfter(op.End, "2000-01-01T00:00:00Z"))
}
