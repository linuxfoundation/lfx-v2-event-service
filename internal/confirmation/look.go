// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package confirmation

import (
	"math"
	"net/url"
	"strconv"
	"strings"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/website"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
)

// lfColor is the header's colour when the event has none white text reads on.
const lfColor = "#003764"

// minContrast is WCAG AA for text.
const minContrast = 4.5

// dress gives an email its event's look, from the public page of the event
// served under key: the banner, logo, colour and, with ticket, the page's
// link. An event with no readable public page keeps the plain LF header and
// gets no link, which would not open.
func (s *Sender) dress(d *details, key string, event *cvent.Event, ticket bool) {
	if s.public == nil {
		return
	}
	page, err := s.public.Public(key)
	if err != nil {
		return
	}
	d.CoverURL, d.LogoURL = website.Image(page.CoverURL), website.Image(page.LogoURL)
	d.Matched = d.CoverURL != "" || d.LogoURL != ""
	if whiteContrast(page.MenuColor) >= minContrast {
		d.HeaderColor = page.MenuColor
	}
	if ticket {
		slug := page.PreferredSlug
		if slug == "" {
			slug = key
		}
		d.TicketURL = eventPageURL(d.MyEventsURL, slug)
	}
}

// eventPageURL is the event's page on the site that serves My Events.
func eventPageURL(myEvents, slug string) string {
	u, err := url.Parse(myEvents)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host + "/events/" + url.PathEscape(slug)
}

// directionsURL is the map search the event's public page links to, empty when
// Cvent gives the venue no street.
func directionsURL(event *cvent.Event) string {
	v := registration.PublicContent(event)
	if v.VenueAddress == "" {
		return ""
	}
	var parts []string
	for _, part := range []string{v.VenueName, v.VenueAddress, v.City, v.Country} {
		if part != "" {
			parts = append(parts, part)
		}
	}
	query := strings.ReplaceAll(url.QueryEscape(strings.Join(parts, ", ")), "+", "%20")
	return "https://www.google.com/maps/search/?api=1&query=" + query
}

// whiteContrast is the WCAG contrast of white text on a #rrggbb colour, 0
// when it is not one.
func whiteContrast(color string) float64 {
	if len(color) != 7 || color[0] != '#' {
		return 0
	}
	n, err := strconv.ParseUint(color[1:], 16, 32)
	if err != nil {
		return 0
	}
	channel := func(shift int) float64 {
		c := float64((n>>shift)&0xff) / 255
		if c <= 0.04045 {
			return c / 12.92
		}
		return math.Pow((c+0.055)/1.055, 2.4)
	}
	luminance := 0.2126*channel(16) + 0.7152*channel(8) + 0.0722*channel(0)
	return 1.05 / (luminance + 0.05)
}
