// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/website"
)

// describedHarness serves one unconfigured event whose Cvent description is
// fromCvent, matched by a website event whose description is fromWebsite.
func describedHarness(t *testing.T, fromCvent, fromWebsite string) *pageHarness {
	t.Helper()
	e := listing(pageEvent, "p1p1p1")
	e.Page.Description = fromCvent
	item := site("Open Summit", "2027-03-01", "open-summit")
	item.Description = fromWebsite
	return websiteHarness(t, []cvent.EventListing{e}, pageRows(), &websiteFeed{events: []website.Event{item}})
}

func TestThePublicDescriptionIsTheWebsitesElseCvents(t *testing.T) {
	for name, tc := range map[string]struct{ cvent, website, want string }{
		"website HTML as plain text": {"<p>From Cvent</p>",
			`<p>Meet &amp; <a href="https://example.com">build</a>.</p><p>Again&#8217;s</p><script>x()</script>`,
			"Meet & build.\n\nAgain\u2019s"},
		"website has none":        {"<p>From Cvent</p>", "", "From Cvent"},
		"website has markup only": {"<p>From Cvent</p>", "<p> </p>", "From Cvent"},
		"website only":            {"", "From the website", "From the website"},
		"neither":                 {"", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := describedHarness(t, tc.cvent, tc.website).r.Public("lfPage")
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.Description)
		})
	}
}

func TestAnUnmatchedEventKeepsCventsDescription(t *testing.T) {
	e := listing(pageEvent, "p1p1p1")
	e.Page.Description = "From Cvent"
	item := site("Something Else", "2027-03-01", "else")
	item.Description = "From the website"
	h := websiteHarness(t, []cvent.EventListing{e}, pageRows(), &websiteFeed{events: []website.Event{item}})
	got, err := h.r.Public("lfPage")
	require.NoError(t, err)
	assert.Equal(t, "From Cvent", got.Description)
}

func TestWebsiteDescriptionsCanBeTurnedOff(t *testing.T) {
	h := describedHarness(t, "From Cvent", "From the website")
	h.r.WithoutWebsiteDescriptions()
	got, err := h.r.Public("lfPage")
	require.NoError(t, err)
	assert.Equal(t, "From Cvent", got.Description)
	assert.Equal(t, "open-summit", got.PreferredSlug, "the rest of the website's is kept")
	assert.Equal(t, descriptionStats{cvent: 1}, h.r.countDescriptions())
}

func TestAnEventWithNativeRegistrationTakesTheWebsitesDescription(t *testing.T) {
	r, _ := publicResolver(t, fullReader(), hostReader{ok: true}, "")
	e := named(resolveA, "5czt8h", "Open Summit", "2027-03-01")
	r.list = eventList{read: true, byID: map[string]cvent.EventListing{resolveA: e}}
	item := site("Open Summit", "2027-03-01", "open-summit")
	item.Description = "From the website"
	r.ReadWebsiteWith(&websiteFeed{events: []website.Event{item}})
	r.refreshPublic(context.Background())
	r.refreshWebsite(context.Background())
	for _, key := range []string{"open-summit", "event", "slug"} {
		got, err := r.Public(key)
		require.NoError(t, err, key)
		assert.Equal(t, "From the website", got.Description, key)
		assert.Empty(t, got.RegistrationURL, "registration is unchanged")
	}
	assert.Equal(t, descriptionStats{website: 1}, r.countDescriptions(), "an alias is not counted again")
}

func TestDescriptionSourcesAreCounted(t *testing.T) {
	assert.Equal(t, descriptionStats{website: 1}, describedHarness(t, "c", "w").r.countDescriptions())
	assert.Equal(t, descriptionStats{cvent: 1}, describedHarness(t, "c", "").r.countDescriptions())
	assert.Equal(t, descriptionStats{empty: 1}, describedHarness(t, "", "").r.countDescriptions())
}

func TestAPageNoLongerServedIsNotCounted(t *testing.T) {
	// Two listed events take the link code, so neither has a page, though the
	// host read before is still held.
	h := describedHarness(t, "c", "w")
	h.r.mu.Lock()
	h.r.list.byCode["p1p1p1"] = []cvent.EventListing{listing(pageEvent, "p1p1p1"), listing(pageEvent2, "p1p1p1")}
	h.r.mu.Unlock()
	assert.Equal(t, descriptionStats{}, h.r.countDescriptions(), "shared link code")

	h = describedHarness(t, "c", "w")
	h.now = h.now.Add(publicMaxAge + time.Second)
	assert.Equal(t, descriptionStats{}, h.r.countDescriptions(), "event list too old")

	r, now := publicResolver(t, fullReader(), hostReader{ok: true}, "")
	r.refreshPublic(context.Background())
	assert.Equal(t, descriptionStats{cvent: 1}, r.countDescriptions())
	*now = now.Add(publicMaxAge + time.Second)
	assert.Equal(t, descriptionStats{}, r.countDescriptions(), "content too old")
}

func TestALongWebsiteDescriptionIsCutAtAWord(t *testing.T) {
	got, err := describedHarness(t, "", "<p>"+strings.Repeat("word ", 600)+"</p>").r.Public("lfPage")
	require.NoError(t, err)
	assert.LessOrEqual(t, utf8.RuneCountInString(got.Description), maxWebsiteDescription)
	assert.True(t, strings.HasSuffix(got.Description, "word\u2026"), got.Description)

	for _, tc := range []struct{ in, want string }{
		{"short", "short"},
		{"exactly10!", "exactly10!"},
		{"one two three", "one two\u2026"},
		{"one twoso three", "one twoso\u2026"},
		{"one\n\ntwo three", "one\n\ntwo\u2026"},
		{"unbrokenwordtoolong", "unbrokenw\u2026"},
		{"\u00e9\u00e9\u00e9\u00e9 \u00e9\u00e9\u00e9\u00e9 \u00e9\u00e9", "\u00e9\u00e9\u00e9\u00e9 \u00e9\u00e9\u00e9\u00e9\u2026"},
	} {
		assert.Equal(t, tc.want, capText(tc.in, 10), tc.in)
	}
}
