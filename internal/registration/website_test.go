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

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/snowflake"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/website"
)

type websiteFeed struct {
	events []website.Event
	err    error
	reads  int
}

func (f *websiteFeed) Events(context.Context) ([]website.Event, error) {
	f.reads++
	return f.events, f.err
}

// named is a listed event with a name, starting at 09:00 UTC (10:00 in Oslo).
func named(id, code, name, start string) cvent.EventListing {
	e := listing(id, code)
	e.Page.Name, e.Page.StartDate, e.Page.EndDate = name, start+"T09:00:00Z", "2027-12-30T17:00:00Z"
	return e
}

func site(name, date, slug string) website.Event {
	return website.Event{Name: name, StartDate: date, Slug: slug,
		FeaturedImage: "https://events.linuxfoundation.org/" + slug + ".png",
		WhiteLogo:     "https://events.linuxfoundation.org/" + slug + "-white.svg"}
}

const (
	kubeconName    = "KubeCon + CloudNativeCon Europe"
	maintainerName = "KubeCon + CloudNativeCon Europe Maintainer Summit"
)

// matched is the slug each Cvent event is given.
func matched(events []cvent.EventListing, items []website.Event) map[string]string {
	list := eventList{byID: map[string]cvent.EventListing{}, byCode: map[string][]cvent.EventListing{}}
	for _, e := range events {
		list.byID[e.ID] = e
		list.byCode[e.LinkCode] = append(list.byCode[e.LinkCode], e)
	}
	got, _ := matchWebsite(items, events, list)
	out := map[string]string{}
	for id, i := range got {
		out[id] = items[i].Slug
	}
	return out
}

func TestWebsiteMatching(t *testing.T) {
	const day = "2027-03-15"
	for name, tc := range map[string]struct {
		events []cvent.EventListing
		items  []website.Event
		want   map[string]string
	}{
		"year, plus and ampersand": {
			[]cvent.EventListing{named(pageEvent, "p1p1p1", "AGNTCon & MCPCon Europe 2027", day)},
			[]website.Event{site("AGNTCon + MCPCon Europe", day, "a")}, map[string]string{pageEvent: "a"}},
		"website name longer": {
			[]cvent.EventListing{named(pageEvent, "p1p1p1", "AGNTCon + MCPCon North America", day)},
			[]website.Event{site("AGNTCon + MCPCon North America: The AI Agents Conference", day, "a")},
			map[string]string{pageEvent: "a"}},
		"filler word in Cvent": {
			[]cvent.EventListing{named(pageEvent, "p1p1p1", "Overture Maps Member Summit", day)},
			[]website.Event{site("Overture Member Summit", day, "o")}, map[string]string{pageEvent: "o"}},
		"co-located same date do not cross-match": {
			[]cvent.EventListing{named(pageEvent, "p1p1p1", kubeconName, day),
				named(pageEvent2, "p2p2p2", maintainerName, day)},
			[]website.Event{site(kubeconName, day, "k")}, map[string]string{pageEvent: "k"}},
		"two subsets of one item": {
			[]cvent.EventListing{named(pageEvent, "p1p1p1", "Open Summit Europe", day),
				named(pageEvent2, "p2p2p2", "Open Summit Japan", day)},
			[]website.Event{site("Open Summit", day, "o")}, map[string]string{}},
		"one event, two subset items": {
			[]cvent.EventListing{named(pageEvent, "p1p1p1", "Open Summit", day)},
			[]website.Event{site("Open Summit Europe", day, "e"), site("Open Summit Japan", day, "j")},
			map[string]string{}},
		"same name twice": {
			[]cvent.EventListing{named(pageEvent, "p1p1p1", "Open Summit", day),
				named(pageEvent2, "p2p2p2", "Open Summit", day)},
			[]website.Event{site("Open Summit", day, "o")}, map[string]string{}},
		"other date": {
			[]cvent.EventListing{named(pageEvent, "p1p1p1", "Open Summit", "2027-03-16")},
			[]website.Event{site("Open Summit", day, "o")}, map[string]string{}},
		"words neither way": {
			[]cvent.EventListing{named(pageEvent, "p1p1p1", "Open Summit Europe", day)},
			[]website.Event{site("Open Forum Europe", day, "o")}, map[string]string{}},
		"link code before name": {
			[]cvent.EventListing{named(pageEvent, "p1p1p1", "Open Summit", day),
				named(pageEvent2, "p2p2p2", "Other", day)},
			[]website.Event{{Name: "Open Summit", StartDate: day, Slug: "o", LinkCode: "p2p2p2"}},
			map[string]string{pageEvent2: "o"}},
		"link code that matches nothing": {
			[]cvent.EventListing{named(pageEvent, "p1p1p1", "Open Summit", day)},
			[]website.Event{{Name: "Open Summit", StartDate: day, Slug: "o", LinkCode: "nope"}}, map[string]string{}},
		"links to two events": {
			[]cvent.EventListing{named(pageEvent, "p1p1p1", "Open Summit", day)},
			[]website.Event{{Name: "Open Summit", StartDate: day, Slug: "o", URLAmbiguous: true}}, map[string]string{}},
		"Cvent event ID": {
			[]cvent.EventListing{named(pageEvent, "p1p1p1", "Open Summit", day)},
			[]website.Event{{Name: "x", Slug: "o", CventEventID: pageEvent}}, map[string]string{pageEvent: "o"}},
		"registration link": {
			[]cvent.EventListing{named(pageEvent, "p1p1p1", "Open Summit", day)},
			[]website.Event{{Name: "x", Slug: "o", URLCode: "p1p1p1"}}, map[string]string{pageEvent: "o"}},
		"two items name one event": {
			[]cvent.EventListing{named(pageEvent, "p1p1p1", "Open Summit", day)},
			[]website.Event{{Slug: "a", LinkCode: "p1p1p1"}, {Slug: "b", LinkCode: "p1p1p1"}}, map[string]string{}},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, matched(tc.events, tc.items))
		})
	}
}

// A listed event with no page of its own still keeps its exact name, so a
// co-located one does not take the website page.
func TestAnExactNameIsKeptFromASubsetMatch(t *testing.T) {
	const day = "2027-03-15"
	main := named(pageEvent, "p1p1p1", kubeconName, day)
	side := named(pageEvent2, "p2p2p2", maintainerName, day)
	list := eventList{byID: map[string]cvent.EventListing{pageEvent: main, pageEvent2: side}}
	got, _ := matchWebsite([]website.Event{site(kubeconName, day, "k")}, []cvent.EventListing{side}, list)
	assert.Empty(t, got)
}

func TestStartDateIsInTheEventsTimeZone(t *testing.T) {
	e := named(pageEvent, "p1p1p1", "Open Summit", "2027-03-15")
	e.Page.StartDate, e.Page.Timezone = "2027-03-15T23:30:00Z", "Asia/Tokyo"
	assert.Equal(t, map[string]string{pageEvent: "o"},
		matched([]cvent.EventListing{e}, []website.Event{site("Open Summit", "2027-03-16", "o")}))
}

func websiteHarness(t *testing.T, events []cvent.EventListing, rows []snowflake.EventMapping,
	feed *websiteFeed) *pageHarness {
	t.Helper()
	h := newPageHarness(t, events, rows)
	h.r.ReadWebsiteWith(feed)
	h.refresh(t)
	h.r.refreshWebsite(t.Context())
	return h
}

func TestAMatchedEventIsServedUnderItsWebsiteSlug(t *testing.T) {
	feed := &websiteFeed{events: []website.Event{site("Open Summit", "2027-03-01", "open-summit")}}
	feed.events[0].MenuColor = "#112d48"
	h := websiteHarness(t, []cvent.EventListing{listing(pageEvent, "p1p1p1")}, pageRows(), feed)

	for _, key := range []string{"open-summit", "lfPage", "p1p1p1"} {
		got, err := h.r.Public(key)
		require.NoError(t, err, key)
		assert.Equal(t, "open-summit", got.PreferredSlug, key)
		assert.Equal(t, "https://events.linuxfoundation.org/open-summit.png", got.CoverURL, key)
		assert.Equal(t, got.CoverURL, got.ShareImageURL, "each falls back to the other")
		assert.Equal(t, "https://events.linuxfoundation.org/open-summit-white.svg", got.LogoURL, key)
		assert.Equal(t, "#112d48", got.MenuColor, key)
		assert.True(t, got.OnWebsite, key)
	}
	_, err := h.r.ByKey("open-summit")
	var inCvent *InCventError
	require.ErrorAs(t, err, &inCvent, "resolves as its link code does")
	assert.Equal(t, "lfPage", inCvent.EventUID)
}

func TestHiddenWebsiteLogosLeaveTheRestAsIs(t *testing.T) {
	h := newPageHarness(t, []cvent.EventListing{listing(pageEvent, "p1p1p1")}, pageRows())
	h.r.ReadWebsiteWith(&websiteFeed{events: []website.Event{site("Open Summit", "2027-03-01", "open-summit")}}).
		HideWebsiteLogos()
	h.refresh(t)
	h.r.refreshWebsite(t.Context())
	got, err := h.r.Public("lfPage")
	require.NoError(t, err)
	assert.Empty(t, got.LogoURL)
	assert.NotEmpty(t, got.CoverURL)
}

func TestAConfiguredEventResolvesByItsWebsiteSlug(t *testing.T) {
	feed := &websiteFeed{events: []website.Event{site("Open Summit", "2027-03-01", "open-summit")}}
	h := websiteHarness(t, []cvent.EventListing{listing(resolveA, "5czt8h")}, nil, feed)
	got, err := h.r.ByKey("open-summit")
	require.NoError(t, err)
	assert.Equal(t, Identity{EventUID: "lfx-a", CventEventID: resolveA}, got)
}

func TestASlugThatIsAnotherKeyIsNotAdded(t *testing.T) {
	for _, slug := range []string{"lfx-a", "p2p2p2", "lfOther"} {
		other := named(pageEvent2, "p2p2p2", "Other", "2027-05-01")
		rows := append(pageRows(), snowflake.EventMapping{EventUID: "lfOther", CventEventID: resolveA})
		feed := &websiteFeed{events: []website.Event{site("Open Summit", "2027-03-01", slug)}}
		h := websiteHarness(t, []cvent.EventListing{listing(pageEvent, "p1p1p1"), other}, rows, feed)
		got, err := h.r.Public("lfPage")
		require.NoError(t, err, slug)
		assert.Empty(t, got.PreferredSlug, slug)
		assert.NotEmpty(t, got.CoverURL, slug)
	}
}

func TestAFailedFeedReadKeepsTheLastCopy(t *testing.T) {
	feed := &websiteFeed{events: []website.Event{site("Open Summit", "2027-03-01", "open-summit")}}
	h := websiteHarness(t, []cvent.EventListing{listing(pageEvent, "p1p1p1")}, pageRows(), feed)
	feed.err = errors.New("down")
	h.r.refreshWebsite(t.Context())
	assert.Equal(t, 1, feed.reads, "not read again until due")
	h.now = h.now.Add(websiteInterval)
	h.r.refreshWebsite(t.Context())
	assert.Equal(t, 2, feed.reads)
	_, err := h.r.Public("open-summit")
	assert.NoError(t, err)
}

func TestWithoutAFeedPagesAreAsBefore(t *testing.T) {
	h := newPageHarness(t, []cvent.EventListing{listing(pageEvent, "p1p1p1")}, pageRows())
	h.refresh(t)
	h.r.refreshWebsite(t.Context())
	got, err := h.r.Public("lfPage")
	require.NoError(t, err)
	assert.Empty(t, got.PreferredSlug+got.CoverURL+got.ShareImageURL+got.LogoURL)
	_, err = h.r.Public("open-summit")
	assert.ErrorIs(t, err, ErrEventNotServed)
}

func TestNoSlugIsGivenThatWouldNotBeServed(t *testing.T) {
	rows := append(pageRows(), snowflake.EventMapping{EventUID: "lfPage", CventEventID: pageEvent2,
		ProjectSFID: pageProject})
	feed := &websiteFeed{events: []website.Event{site("Open Summit", "2027-03-01", "open-summit")}}
	h := websiteHarness(t, []cvent.EventListing{listing(pageEvent, "p1p1p1")}, rows, feed)
	got, err := h.r.Public("p1p1p1")
	require.NoError(t, err)
	assert.Empty(t, got.PreferredSlug)
}

func TestAnEventWithNativeRegistrationTakesTheSlugAndImages(t *testing.T) {
	r, _ := publicResolver(t, fullReader(), hostReader{ok: true}, "")
	e := named(resolveA, "5czt8h", "Open Summit", "2027-03-01")
	r.list = eventList{read: true, byID: map[string]cvent.EventListing{resolveA: e}}
	r.ReadWebsiteWith(&websiteFeed{events: []website.Event{site("Open Summit", "2027-03-01", "open-summit")}})
	r.refreshPublic(context.Background())
	r.refreshWebsite(context.Background())
	for _, key := range []string{"open-summit", "event", "slug"} {
		got, err := r.Public(key)
		require.NoError(t, err, key)
		assert.Equal(t, "open-summit", got.PreferredSlug, key)
		assert.NotEmpty(t, got.CoverURL, key)
		assert.Empty(t, got.RegistrationURL, "registration is unchanged")
	}
}

// A code an event without a page shares is still no one event's.
func TestASharedLinkCodeMatchesNothing(t *testing.T) {
	main := named(pageEvent, "p1p1p1", "Open Summit", "2027-03-01")
	past := named(pageEvent2, "p1p1p1", "Past Summit", "2026-03-01")
	list := eventList{byID: map[string]cvent.EventListing{pageEvent: main, pageEvent2: past},
		byCode: map[string][]cvent.EventListing{"p1p1p1": {main, past}}}
	got, _ := matchWebsite([]website.Event{{Slug: "o", LinkCode: "p1p1p1"}}, []cvent.EventListing{main}, list)
	assert.Empty(t, got)
}

func TestAKeyTakenSinceTheMatchIsNoLongerTheSlugs(t *testing.T) {
	feed := &websiteFeed{events: []website.Event{site("Open Summit", "2027-03-01", "open-summit")}}
	h := websiteHarness(t, []cvent.EventListing{listing(pageEvent, "p1p1p1")}, pageRows(), feed)
	// Another event takes the slug as its link code before the next match.
	h.r.mu.Lock()
	h.r.list.byCode["open-summit"] = []cvent.EventListing{listing(pageEvent2, "open-summit")}
	h.r.mu.Unlock()
	_, err := h.r.Public("open-summit")
	assert.ErrorIs(t, err, ErrEventNotServed)
	_, err = h.r.ByKey("open-summit")
	assert.ErrorIs(t, err, ErrEventNotServed)
	got, err := h.r.Public("lfPage")
	require.NoError(t, err)
	assert.Empty(t, got.PreferredSlug, "nor named by the page it was")
	assert.NotEmpty(t, got.CoverURL)
}

func TestNoSlugForAnEventItsLFXIDWouldNotName(t *testing.T) {
	feed := &websiteFeed{events: []website.Event{site("Open Summit", "2027-03-01", "open-summit")}}
	rows := []snowflake.EventMapping{{EventUID: "lfx-a", CventEventID: pageEvent, ProjectSFID: pageProject}}
	h := websiteHarness(t, []cvent.EventListing{listing(pageEvent, "p1p1p1")}, rows, feed)
	_, err := h.r.Public("open-summit")
	assert.ErrorIs(t, err, ErrEventNotServed, "lfx-a is a configured key of another event")
}

func TestAFeedNeverReadIsTriedAgainSoon(t *testing.T) {
	feed := &websiteFeed{err: errors.New("down")}
	h := websiteHarness(t, []cvent.EventListing{listing(pageEvent, "p1p1p1")}, pageRows(), feed)
	_, err := h.r.Public("open-summit")
	assert.ErrorIs(t, err, ErrPublicNotRead, "not said to be absent while the feed was never read")
	_, err = h.r.Public("nope00")
	assert.ErrorIs(t, err, ErrEventNotServed, "a key that is no slug is answered as before")

	feed.err, feed.events = nil, []website.Event{site("Open Summit", "2027-03-01", "open-summit")}
	h.now = h.now.Add(linkCodeRetry)
	h.r.refreshWebsite(t.Context())
	_, err = h.r.Public("open-summit")
	assert.NoError(t, err)
}

// The next read is due by the tick an interval after this one started,
// however long it took.
func TestASlowReadDoesNotPushTheNextOneBack(t *testing.T) {
	feed := &websiteFeed{events: []website.Event{site("Open Summit", "2027-03-01", "open-summit")}}
	h := newPageHarness(t, []cvent.EventListing{listing(pageEvent, "p1p1p1")}, pageRows())
	h.r.ReadWebsiteWith(&slowFeed{websiteFeed: feed, took: func() { h.now = h.now.Add(5 * time.Second) }})
	h.refresh(t)
	start := h.now
	h.r.refreshWebsite(t.Context())
	h.now = start.Add(websiteInterval)
	h.r.refreshWebsite(t.Context())
	assert.Equal(t, 2, feed.reads)
}

type slowFeed struct {
	*websiteFeed
	took func()
}

func (f *slowFeed) Events(ctx context.Context) ([]website.Event, error) {
	f.took()
	return f.websiteFeed.Events(ctx)
}
