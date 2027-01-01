// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package website reads the events website's public list of events
// (lfx-self-serve#8000).
package website

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

const (
	// timeout bounds one read of the feed.
	timeout = 10 * time.Second
	// maxBody bounds the feed, well over its size of under 100 KiB.
	maxBody = 5 << 20
	// host is the only host slugs and images are taken from.
	host         = "events.linuxfoundation.org"
	maxSlugBytes = 200
	// registerHost is where LF's Cvent registration links are.
	registerHost = "register.linuxfoundation.org"
)

var (
	slugPattern  = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
	colorPattern = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
	// link finds the URLs written in a value, each read whole, so one quoted
	// in another's query is not taken for a link of its own.
	link = regexp.MustCompile(`https://[^\s"'<>()]+`)
)

// Event is what one item of the feed says that the service may use. A value
// the feed does not give, or gives in a form not to be trusted, is empty.
type Event struct {
	Name string
	// Description is the event's summary as the feed writes it, which may
	// hold HTML.
	Description string
	// StartDate is the event's first day, as 2006-01-02.
	StartDate string
	// Slug is the last segment of the event's page on the website.
	Slug string
	// LinkCode, CventEventID and URLCode name the Cvent event: the feed's
	// cvent_link_code and cvent_event_id fields, and the code of the one
	// Cvent registration link found anywhere in the item.
	LinkCode, CventEventID, URLCode string
	// URLAmbiguous says the item links to several Cvent events.
	URLAmbiguous bool
	// FeaturedImage and SocialImage are https URLs on the website.
	FeaturedImage, SocialImage string
	// WhiteLogo is the event's logo for dark backgrounds, an https URL on
	// the website.
	WhiteLogo string
	// MenuColor is the event's brand colour, as #rrggbb.
	MenuColor string
}

// Client reads the feed.
type Client struct {
	url  string
	http *http.Client
}

// NewClient returns a Client of the feed at url.
func NewClient(url string) *Client {
	return &Client{url: url, http: &http.Client{Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			// The feed is the one outbound read approved, so it is not followed elsewhere.
			if req.URL.Host != via[0].URL.Host || req.URL.Scheme != via[0].URL.Scheme || len(via) > 3 {
				return errors.New("website events: redirect refused")
			}
			return nil
		}}}
}

// Events reads the feed once.
func (c *Client) Events(ctx context.Context) ([]Event, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		return nil, fmt.Errorf("website events: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "lfx-v2-event-service")
	res, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("website events: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("website events: status %d", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil {
		return nil, fmt.Errorf("website events: %w", err)
	}
	if len(body) > maxBody {
		return nil, fmt.Errorf("website events: more than %d bytes", maxBody)
	}
	return Parse(body)
}

// Parse reads the feed, a JSON array of events. One with no event that could
// be matched is taken as a fault, so it does not replace a copy that has some.
func Parse(body []byte) ([]Event, error) {
	var items []map[string]any
	if err := json.Unmarshal(body, &items); err != nil {
		return nil, fmt.Errorf("website events: %w", err)
	}
	events := make([]Event, 0, len(items))
	for _, item := range items {
		text := func(key string) string {
			s, _ := item[key].(string)
			return strings.TrimSpace(s)
		}
		e := Event{Name: text("name"), Description: text("description"), StartDate: date(text("date_start")), Slug: slug(text("url")),
			LinkCode: text("cvent_link_code"), CventEventID: strings.ToLower(text("cvent_event_id")),
			FeaturedImage: Image(text("featured_image")),
			SocialImage:   Image(text("social_image_url")),
			WhiteLogo:     Image(text("white_logo")),
			MenuColor:     hexColor(text("menu_color"))}
		e.URLCode, e.URLAmbiguous = urlCode(item)
		if e.StartDate == "" {
			e.StartDate = date(text("start_date"))
		}
		events = append(events, e)
	}
	if !slices.ContainsFunc(events, Event.matchable) {
		return nil, errors.New("website events: none")
	}
	return events, nil
}

// matchable says whether the event says enough to be matched.
func (e Event) matchable() bool {
	return e.LinkCode != "" || e.CventEventID != "" || e.URLCode != "" || (!e.URLAmbiguous && e.Name != "" && e.StartDate != "")
}

// date turns the feed's 2006/01/02 into 2006-01-02.
func date(s string) string {
	t, err := time.Parse("2006/01/02", s)
	if err != nil {
		return ""
	}
	return t.Format(time.DateOnly)
}

// onWebsite parses raw, nil unless it is an https URL on the website's host.
func onWebsite(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != host || u.User != nil {
		return nil
	}
	return u
}

// Image is raw when it is an image the service may use, an https URL on the
// website's host, and empty when not. It is the one check of that host.
func Image(raw string) string {
	if onWebsite(raw) == nil {
		return ""
	}
	return raw
}

// hexColor is raw when it is a #RRGGBB colour, and empty when not.
func hexColor(raw string) string {
	if !colorPattern.MatchString(raw) {
		return ""
	}
	return strings.ToLower(raw)
}

func slug(raw string) string {
	u := onWebsite(raw)
	if u == nil {
		return ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	last := parts[len(parts)-1]
	if len(last) > maxSlugBytes || !slugPattern.MatchString(last) {
		return ""
	}
	return last
}

// registerCode is the code of an LF Cvent web link,
// https://register.linuxfoundation.org/d/<code>[/<page>], or empty.
func registerCode(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host != registerHost {
		return ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 2 || parts[0] != "d" || !cvent.IsLinkCode(parts[1]) {
		return ""
	}
	return parts[1]
}

// urlCode is the code of the Cvent registration links in item, empty when it
// has none. Links that differ name no one event, which is said.
func urlCode(item any) (code string, ambiguous bool) {
	codes := map[string]bool{}
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case string:
			for _, raw := range link.FindAllString(v, -1) {
				if code := registerCode(raw); code != "" {
					codes[code] = true
				}
			}
		case []any:
			for _, x := range v {
				walk(x)
			}
		case map[string]any:
			for _, x := range v {
				walk(x)
			}
		}
	}
	walk(item)
	if len(codes) == 1 {
		for code := range codes {
			return code, false
		}
	}
	return "", len(codes) > 1
}
