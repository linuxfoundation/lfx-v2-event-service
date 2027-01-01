// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package confirmation

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
)

const (
	cover     = "https://events.linuxfoundation.org/wp-content/uploads/cover.jpg"
	logo      = "https://events.linuxfoundation.org/wp-content/uploads/logo-white.svg"
	eventPage = "https://app.example.org/events/open-source-summit"
)

// fakePublic answers the sender's read of an event's public page.
type fakePublic struct {
	event registration.PublicEvent
	err   error
}

func (p fakePublic) Public(string) (registration.PublicEvent, error) { return p.event, p.err }

func matched() registration.PublicEvent {
	return registration.PublicEvent{Name: "Open Source Summit", CoverURL: cover, LogoURL: logo,
		MenuColor: "#112d48", PreferredSlug: "open-source-summit", OnWebsite: true}
}

// looking sends the confirmation and the registrar's notice of an event whose
// public page reads as p, and returns both.
func looking(t *testing.T, p PublicEvents, change func(*fakeCvent)) (self, notice Message) {
	t.Helper()
	h := newHarness(t)
	WithPublicEvents(p)(h.s)
	if change != nil {
		change(h.cvent)
	}
	h.onBehalf(t)
	h.run(t)
	require.Len(t, h.mailer.sent(), 2)
	return h.sentTo(address)[0], h.sentTo(registrarAddress)[0]
}

func golden(t *testing.T, name string, m Message) {
	t.Helper()
	got := "Subject: " + m.Subject + "\n--- text\n" + m.Text + "--- html\n" + m.HTML
	path := "testdata/" + name + ".golden"
	if os.Getenv("UPDATE_GOLDEN") != "" {
		require.NoError(t, os.WriteFile(path, []byte(got), 0o600))
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, string(want), got)
}

func TestTheEmailLooksLikeItsEvent(t *testing.T) {
	m, _ := looking(t, fakePublic{event: matched()}, nil)

	assert.Contains(t, m.HTML, `background="`+cover+`"`)
	assert.Contains(t, m.HTML, `bgcolor="#112d48"`)
	assert.Contains(t, m.HTML, `src="`+logo+`" alt="Open Source Summit"`)
	assert.Contains(t, m.HTML, "You're registered")
	assert.Contains(t, m.HTML, `href="`+eventPage+`"`)
	assert.Contains(t, m.HTML, "View your ticket")
	assert.Contains(t, m.HTML, "https://www.google.com/maps/search/?api=1&amp;query=Convention%20Center%2C%201%20Main%20St%2C%20Denver%2C%20Denver")
	assert.Contains(t, m.HTML, `href="`+myEvents+`"`)
	assert.Contains(t, m.Text, "View your ticket: "+eventPage)
	assert.Contains(t, m.Text, "Get directions: https://www.google.com/maps/search/?api=1&query=")
	assert.NotContains(t, m.HTML, "ZgotmplZ")
	golden(t, "matched_logo", m)
}

func TestAnEventWithNoLogoIsNamedInWords(t *testing.T) {
	e := matched()
	e.LogoURL = ""
	m, _ := looking(t, fakePublic{event: e}, nil)

	assert.NotContains(t, m.HTML, "<img")
	assert.NotContains(t, m.HTML, "THE LINUX FOUNDATION")
	golden(t, "matched_no_logo", m)
}

func TestAnEventTheWebsiteHasWithNoImagesIsNamedInWords(t *testing.T) {
	m, _ := looking(t, fakePublic{event: registration.PublicEvent{Name: "Open Source Summit", OnWebsite: true}}, nil)

	assert.NotContains(t, m.HTML, "THE LINUX FOUNDATION")
	assert.Contains(t, m.HTML, `font-weight: bold;">Open Source Summit</div>`)
}

func TestAnEventTheWebsiteDoesNotHaveKeepsTheLFHeader(t *testing.T) {
	m, _ := looking(t, fakePublic{event: registration.PublicEvent{Name: "Open Source Summit"}}, nil)

	assert.Contains(t, m.HTML, "THE LINUX FOUNDATION")
	assert.Contains(t, m.HTML, `bgcolor="#003764"`)
	assert.NotContains(t, m.HTML, "background=")
	assert.NotContains(t, m.HTML, "<img")
	assert.Contains(t, m.HTML, `href="https://app.example.org/events/`+eventUID+`"`, "no website slug: the event's own key")
	golden(t, "unmatched", m)
}

func TestAnEventWithNoPublicPageHasNoTicketLink(t *testing.T) {
	m, _ := looking(t, fakePublic{err: registration.ErrEventNotServed}, nil)

	assert.NotContains(t, m.HTML, "View your ticket")
	assert.NotContains(t, m.Text, "View your ticket")
	assert.NotContains(t, m.HTML, "/events/")
	assert.Contains(t, m.HTML, `href="`+myEvents+`"`)
}

func TestAnEventWithNoAddressHasNoDirections(t *testing.T) {
	m, n := looking(t, fakePublic{event: matched()}, func(c *fakeCvent) { c.event.Venue = cvent.Venue{} })

	for _, body := range []string{m.HTML, m.Text, n.HTML, n.Text} {
		assert.NotContains(t, body, "Get directions")
	}
	golden(t, "virtual", m)
}

func TestTheRegistrarNoticeCarriesNothingThatAdmits(t *testing.T) {
	_, n := looking(t, fakePublic{event: matched()}, nil)

	assert.Contains(t, n.HTML, `background="`+cover+`"`)
	assert.NotContains(t, n.HTML, "href=", "the notice has no link")
	for _, body := range []string{n.HTML, n.Text} {
		assert.NotContains(t, body, confirmation)
		assert.NotContains(t, body, "View your ticket")
		assert.NotContains(t, body, "/events/")
		assert.NotContains(t, body, "my-events")
		assert.NotContains(t, body, "wallet")
		assert.NotContains(t, body, "You're registered")
	}
	golden(t, "notice", n)
}

func TestOnlyTheEventsWebsiteServesImages(t *testing.T) {
	e := matched()
	e.CoverURL, e.LogoURL = "https://example.com/c.jpg", "http://events.linuxfoundation.org/l.png"
	m, _ := looking(t, fakePublic{event: e}, nil)

	assert.NotContains(t, m.HTML, "example.com/c.jpg")
	assert.NotContains(t, m.HTML, "l.png")
}

func TestAColourWhiteTextCannotBeReadOnIsNotUsed(t *testing.T) {
	e := matched()
	e.MenuColor = "#fad2e3"
	m, _ := looking(t, fakePublic{event: e}, nil)

	assert.Contains(t, m.HTML, `bgcolor="#003764"`)
	assert.NotContains(t, m.HTML, "#fad2e3")
}
