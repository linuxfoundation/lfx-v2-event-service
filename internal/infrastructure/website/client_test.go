// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package website

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const feed = `[
 {"name":"KubeCon + CloudNativeCon Europe","date_start":"2027/03/15","description":" <p>Meet &amp; build.</p> ",
  "url":"https://events.linuxfoundation.org/kubecon-cloudnativecon-europe/",
  "featured_image":"https://events.linuxfoundation.org/wp-content/uploads/k.png",
  "social_image_url":"https://events.linuxfoundation.org/wp-content/uploads/k-social.png",
  "white_logo":"https://events.linuxfoundation.org/wp-content/uploads/k-white.svg","menu_color":"#112D48"},
 {"name":"Elsewhere","start_date":"2027/04/01","url":"https://www.lfopensource.cn/open-nexus-china/",
  "featured_image":false,"social_image_url":"http://events.linuxfoundation.org/plain.png",
  "white_logo":"http://events.linuxfoundation.org/plain.svg","menu_color":"red;x"},
 {"name":"Coded","date_start":"TBA","url":"https://events.linuxfoundation.org/coded",
  "cvent_link_code":"abc123","cvent_event_id":"AAAAAAAA-0000-4000-8000-000000000001",
  "featured_image":"https://events.linuxfoundation.org:444/port.png",
  "social_image_url":"https://user@events.linuxfoundation.org/user.png",
  "white_logo":"https://example.com/logo.svg"},
 {"name":"Linked","url":"https://events.linuxfoundation.org/linked/",
  "cta":{"more":["https://register.linuxfoundation.org/d/zz9zz9/4W"]}}
]`

func TestParseKeepsOnlyWhatMayBeUsed(t *testing.T) {
	events, err := Parse([]byte(feed))
	require.NoError(t, err)
	assert.Equal(t, []Event{
		{Name: "KubeCon + CloudNativeCon Europe", StartDate: "2027-03-15", Slug: "kubecon-cloudnativecon-europe",
			Description:   "<p>Meet &amp; build.</p>",
			FeaturedImage: "https://events.linuxfoundation.org/wp-content/uploads/k.png",
			SocialImage:   "https://events.linuxfoundation.org/wp-content/uploads/k-social.png",
			WhiteLogo:     "https://events.linuxfoundation.org/wp-content/uploads/k-white.svg", MenuColor: "#112d48"},
		{Name: "Elsewhere", StartDate: "2027-04-01"},
		{Name: "Coded", Slug: "coded", LinkCode: "abc123", CventEventID: "aaaaaaaa-0000-4000-8000-000000000001"},
		{Name: "Linked", Slug: "linked", URLCode: "zz9zz9"},
	}, events)
}

func TestOnlyALinkToLFsRegistrationHostNamesAnEvent(t *testing.T) {
	for value, want := range map[string]string{
		`<a href="https://register.linuxfoundation.org/d/abc123">Register</a>`: "abc123",
		"https://example.com/?u=https://register.linuxfoundation.org/d/abc123": "",
		"https://register.linuxfoundation.org.example.com/d/abc123":            "",
		"https://register.linuxfoundation.org/x/abc123":                        "",
		"https://register.linuxfoundation.org/d/abc123-extra":                  "",
	} {
		got, _ := urlCode(value)
		assert.Equal(t, want, got, value)
	}
}

func TestAnItemLinkingToTwoEventsIsSaidToBeAmbiguous(t *testing.T) {
	code, ambiguous := urlCode([]any{"https://register.linuxfoundation.org/d/abc123",
		"https://register.linuxfoundation.org/d/def456"})
	assert.Empty(t, code)
	assert.True(t, ambiguous)
}

func TestParseRefusesWhatIsNotAFeed(t *testing.T) {
	for _, body := range []string{``, `{}`, `[]`, `<html>`, `[null]`, `[{}]`, `[{"name":"No date"}]`,
		`[{"name":"Two","date_start":"2027/03/15","a":"https://register.linuxfoundation.org/d/abc123",
			"b":"https://register.linuxfoundation.org/d/def456"}]`} {
		_, err := Parse([]byte(body))
		assert.Error(t, err, body)
	}
}

func TestClientReadsTheFeed(t *testing.T) {
	for name, tc := range map[string]struct {
		handler http.HandlerFunc
		ok      bool
	}{
		"read":      {func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(feed)) }, true},
		"not found": {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }, false},
		"too large": {func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(strings.Repeat(" ", maxBody+1))) }, false},
		"other host": {func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://example.com/x", http.StatusFound)
		}, false},
		"too slow": {func(http.ResponseWriter, *http.Request) { time.Sleep(200 * time.Millisecond) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(tc.handler)
			defer server.Close()
			client := NewClient(server.URL)
			client.http.Timeout = 100 * time.Millisecond
			events, err := client.Events(t.Context())
			if !tc.ok {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Len(t, events, 4)
		})
	}
}
