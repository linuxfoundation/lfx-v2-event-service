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

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/project"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/snowflake"
)

const (
	pageEvent   = "eeeeeeee-0000-4000-8000-000000000005"
	pageEvent2  = "eeeeeeee-0000-4000-8000-000000000006"
	pageProject = "a0941000002wBjEAAU"
)

var pageNow = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

func listing(id, code string) cvent.EventListing {
	return cvent.EventListing{ID: id, Status: "Active", LinkCode: code,
		RegistrationURL: "https://register.linuxfoundation.org/d/" + code + "/4W",
		Page: &cvent.Event{ID: id, Name: "Open Summit", StartDate: "2027-03-01T09:00:00Z",
			EndDate: "2027-03-03T17:00:00Z", Timezone: "Europe/Oslo", Status: "Active",
			EventStatus: "Upcoming", SecurityLevel: "Public", Venue: cvent.Venue{City: "Oslo"}}}
}

func TestOpenForPublicPage(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(*cvent.EventListing)
		want bool
	}{
		"open":                       {func(*cvent.EventListing) {}, true},
		"public and private":         {func(e *cvent.EventListing) { e.Page.SecurityLevel = "Public and Private" }, true},
		"ended within 30 days":       {func(e *cvent.EventListing) { e.Page.EndDate = "2026-12-03T00:00:00Z" }, true},
		"ended over 30 days ago":     {func(e *cvent.EventListing) { e.Page.EndDate = "2026-12-01T00:00:00Z" }, false},
		"no end":                     {func(e *cvent.EventListing) { e.Page.EndDate = "" }, false},
		"not active":                 {func(e *cvent.EventListing) { e.Status = "Pending" }, false},
		"cancelled":                  {func(e *cvent.EventListing) { e.Page.EventStatus = "Cancelled" }, false},
		"deleted":                    {func(e *cvent.EventListing) { e.Page.EventStatus = "Deleted" }, false},
		"archived":                   {func(e *cvent.EventListing) { e.Page.EventStatus = "Archived" }, false},
		"event status unknown":       {func(e *cvent.EventListing) { e.Page.EventStatus = "" }, false},
		"test field":                 {func(e *cvent.EventListing) { e.Test = true }, false},
		"test mode":                  {func(e *cvent.EventListing) { e.Page.TestMode = true }, false},
		"do not use":                 {func(e *cvent.EventListing) { e.Page.Name = "DO NOT USE - template" }, false},
		"private":                    {func(e *cvent.EventListing) { e.Page.SecurityLevel = "Private" }, false},
		"security unknown":           {func(e *cvent.EventListing) { e.Page.SecurityLevel = "" }, false},
		"no registration page":       {func(e *cvent.EventListing) { e.RegistrationURL = "" }, false},
		"insecure registration page": {func(e *cvent.EventListing) { e.RegistrationURL = "http://x.example/d/a" }, false},
		"no name":                    {func(e *cvent.EventListing) { e.Page.Name = "" }, false},
		"page fields unreadable":     {func(e *cvent.EventListing) { e.Page = nil }, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := listing(pageEvent, "p1p1p1")
			tc.edit(&e)
			assert.Equal(t, tc.want, openForPublicPage(e, pageNow))
		})
	}
}

// pageProjects maps SFIDs to project UIDs and says which are public.
type pageProjects struct {
	public bool
	err    error
	calls  int
}

func (p *pageProjects) UIDForSFID(_ context.Context, sfid string) (string, error) {
	p.calls++
	if sfid != pageProject {
		return "", project.ErrNotPublic
	}
	return publicProject, nil
}

func (p *pageProjects) PublicHost(context.Context, string) (project.Host, error) {
	p.calls++
	switch {
	case p.err != nil:
		return project.Host{}, p.err
	case !p.public:
		return project.Host{}, project.ErrNotPublic
	}
	return project.Host{Name: "Test Project"}, nil
}

type pageHarness struct {
	r        *Resolver
	reader   *eventReader
	projects *pageProjects
	now      time.Time
}

func newPageHarness(t *testing.T, events []cvent.EventListing, rows []snowflake.EventMapping) *pageHarness {
	t.Helper()
	regs, err := config.ParseRegistrations(true, `{"lfx-a": {"enabled": false, "cvent_event_id": "`+resolveA+`"}}`)
	require.NoError(t, err)
	h := &pageHarness{reader: &eventReader{errs: map[string]error{}, reads: map[string]int{}},
		projects: &pageProjects{public: true}, now: pageNow}
	h.reader.setList(events, nil)
	h.r = NewResolver(regs, h.reader).ServeEveryEvent(h.projects)
	h.r.now = func() time.Time { return h.now }
	mappedEvents(t, h.r, rows)
	return h
}

func (h *pageHarness) refresh(t *testing.T) {
	t.Helper()
	require.True(t, h.r.refreshEventList(t.Context()))
	h.r.refreshPages(t.Context())
}

func pageRows() []snowflake.EventMapping {
	return []snowflake.EventMapping{{EventUID: "lfPage", CventEventID: pageEvent, ProjectSFID: pageProject}}
}

func TestEveryOpenEventHasAPublicPage(t *testing.T) {
	h := newPageHarness(t, []cvent.EventListing{listing(pageEvent, "p1p1p1")}, pageRows())
	_, err := h.r.Public("lfPage")
	assert.ErrorIs(t, err, ErrPublicNotRead, "not read yet")
	h.refresh(t)

	for _, key := range []string{"lfPage", "p1p1p1"} {
		got, err := h.r.Public(key)
		require.NoError(t, err, key)
		assert.Equal(t, PublicEvent{Name: "Open Summit", Start: "2027-03-01T09:00:00Z", End: "2027-03-03T17:00:00Z",
			Timezone: "Europe/Oslo", City: "Oslo", Host: &project.Host{Name: "Test Project"},
			RegistrationURL: "https://register.linuxfoundation.org/d/p1p1p1/4W"}, got, key)
	}
	assert.Zero(t, h.reader.total.Load(), "no event is read on its own")
}

func TestABurstOfMissesMakesNoCall(t *testing.T) {
	h := newPageHarness(t, []cvent.EventListing{listing(pageEvent, "p1p1p1")}, pageRows())
	h.refresh(t)
	calls := h.projects.calls
	h.now = h.now.Add(2 * eventListTTL)
	for range 500 {
		_, err := h.r.Public("nope")
		assert.ErrorIs(t, err, ErrEventNotServed)
		_, err = h.r.Public("lfPage")
		assert.NoError(t, err)
	}
	assert.EqualValues(t, 1, h.reader.listReads.Load(), "a request never reads Cvent, even when the list is due")
	assert.Zero(t, h.reader.total.Load())
	assert.Equal(t, calls, h.projects.calls)
}

func TestPublicPageNotServed(t *testing.T) {
	for name, tc := range map[string]struct {
		events []cvent.EventListing
		rows   []snowflake.EventMapping
		public bool
		key    string
	}{
		"no LFX event": {[]cvent.EventListing{listing(pageEvent, "p1p1p1")}, nil, true, "p1p1p1"},
		"no project": {[]cvent.EventListing{listing(pageEvent, "p1p1p1")},
			[]snowflake.EventMapping{{EventUID: "lfPage", CventEventID: pageEvent}}, true, "p1p1p1"},
		"unmapped project": {[]cvent.EventListing{listing(pageEvent, "p1p1p1")},
			[]snowflake.EventMapping{{EventUID: "lfPage", CventEventID: pageEvent, ProjectSFID: "a0941000002wZzZAAU"}}, true,
			"lfPage"},
		"an LFX ID is never another event's link code": {[]cvent.EventListing{listing(pageEvent, "p1p1p1")},
			append(pageRows(), snowflake.EventMapping{EventUID: "p1p1p1", CventEventID: pageEvent2}), true, "p1p1p1"},
		"private project": {[]cvent.EventListing{listing(pageEvent, "p1p1p1")}, pageRows(), false, "lfPage"},
		"two events claim the code": {[]cvent.EventListing{listing(pageEvent, "p1p1p1"), listing(pageEvent2, "p1p1p1")},
			pageRows(), true, "p1p1p1"},
		"a shared code is no one's by LFX ID": {
			[]cvent.EventListing{listing(pageEvent, "p1p1p1"), listing(pageEvent2, "p1p1p1")}, pageRows(), true, "lfPage"},
		"a configured event not enabled": {[]cvent.EventListing{listing(resolveA, "5czt8h")},
			[]snowflake.EventMapping{{EventUID: "lfOther", CventEventID: resolveA, ProjectSFID: pageProject}}, true, "5czt8h"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newPageHarness(t, tc.events, tc.rows)
			h.projects.public = tc.public
			h.refresh(t)
			_, err := h.r.Public(tc.key)
			assert.ErrorIs(t, err, ErrEventNotServed)
		})
	}
}

func TestAPublicPageFollowsTheListAndTheProject(t *testing.T) {
	h := newPageHarness(t, []cvent.EventListing{listing(pageEvent, "p1p1p1")}, pageRows())
	h.refresh(t)

	h.projects.public = false
	h.r.refreshPages(t.Context())
	_, err := h.r.Public("lfPage")
	require.NoError(t, err, "the project is not checked again until due")
	h.now = h.now.Add(publicTTL)
	h.r.refreshPages(t.Context())
	_, err = h.r.Public("lfPage")
	assert.ErrorIs(t, err, ErrEventNotServed)

	h.projects.public = true
	h.now = h.now.Add(publicTTL)
	h.r.refreshPages(t.Context())
	_, err = h.r.Public("lfPage")
	require.NoError(t, err)

	h.now = h.now.Add(publicMaxAge)
	_, err = h.r.Public("lfPage")
	assert.ErrorIs(t, err, ErrPublicNotRead, "a list too old to trust is not served")
}

func TestAConfiguredEventHasNoPublicPageByAnyOtherKey(t *testing.T) {
	h := newPageHarness(t, []cvent.EventListing{listing(pageEvent, "p1p1p1")},
		[]snowflake.EventMapping{{EventUID: "lfx-a", CventEventID: pageEvent, ProjectSFID: pageProject}})
	h.refresh(t)
	for _, key := range []string{"p1p1p1", "lfx-a"} {
		_, err := h.r.Public(key)
		assert.ErrorIs(t, err, ErrEventNotServed, "configured as lfx-a with another Cvent event: %s", key)
	}

	h = newPageHarness(t, []cvent.EventListing{listing(pageEvent, "lfx-a")}, pageRows())
	h.refresh(t)
	_, err := h.r.Public("lfPage")
	assert.ErrorIs(t, err, ErrEventNotServed, "its link code is a configured key")
}

func TestAProjectThatCannotBeReadIsTriedAgainSoon(t *testing.T) {
	h := newPageHarness(t, []cvent.EventListing{listing(pageEvent, "p1p1p1")}, pageRows())
	h.projects.err = errors.New("timeout")
	h.refresh(t)
	_, err := h.r.Public("lfPage")
	assert.ErrorIs(t, err, ErrPublicNotRead, "not known to be public, and not said to be absent")

	h.projects.err = nil
	h.now = h.now.Add(linkCodeRetry)
	h.r.refreshPages(t.Context())
	_, err = h.r.Public("lfPage")
	assert.NoError(t, err)
}

func TestAnEventNotCheckedYetIsNotSaidToBeAbsent(t *testing.T) {
	h := newPageHarness(t, []cvent.EventListing{listing(pageEvent, "p1p1p1")}, pageRows())
	h.refresh(t)
	h.reader.setList([]cvent.EventListing{listing(pageEvent, "p1p1p1"), listing(pageEvent2, "q2q2q2")}, nil)
	mappedEvents(t, h.r, append(pageRows(),
		snowflake.EventMapping{EventUID: "lfNew", CventEventID: pageEvent2, ProjectSFID: pageProject}))
	h.now = h.now.Add(eventListTTL)
	require.True(t, h.r.refreshEventList(t.Context()))

	_, err := h.r.Public("lfNew")
	assert.ErrorIs(t, err, ErrPublicNotRead)
	h.r.refreshPages(t.Context())
	_, err = h.r.Public("lfNew")
	assert.NoError(t, err)
}
