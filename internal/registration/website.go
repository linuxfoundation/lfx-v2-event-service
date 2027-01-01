// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	// The service's image has no time zone database of its own to rely on.
	_ "time/tzdata"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/website"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// maxWebsiteDescription is the most characters of a website description.
const maxWebsiteDescription = 2000

// websiteInterval is how often the events website's list is read.
const websiteInterval = 15 * time.Minute

// WebsiteReader reads the events website's list of events.
type WebsiteReader interface {
	Events(ctx context.Context) ([]website.Event, error)
}

// websiteEvent is what the website adds to one Cvent event's public page.
type websiteEvent struct {
	// slug is empty when the website's is already another event's key.
	slug, cover, share, logo, color string
	// description is plain text of at most maxWebsiteDescription characters.
	description string
}

// matchStats counts the website's events by how they matched.
type matchStats struct{ matched, unmatched, ambiguous int }

// ReadWebsiteWith gives public pages the slug, images and description of the
// events website, read with reader in the background (lfx-self-serve#8000).
func (r *Resolver) ReadWebsiteWith(reader WebsiteReader) *Resolver {
	r.website = reader
	return r
}

// HideWebsiteLogos keeps the website's event logos off public pages.
func (r *Resolver) HideWebsiteLogos() *Resolver {
	r.websiteNoLogos = true
	return r
}

// WithoutWebsiteDescriptions keeps Cvent's description on public pages.
func (r *Resolver) WithoutWebsiteDescriptions() *Resolver {
	r.noWebsiteDescriptions = true
	return r
}

// descriptionStats counts served events by where their description is from.
type descriptionStats struct{ website, cvent, empty int }

// countDescriptions counts the events with a public page by where its
// description is from.
func (r *Resolver) countDescriptions() descriptionStats {
	var keys []string
	for _, e := range r.events.CventEvents() {
		// Aliases are not counted again.
		if uid, _, ok := r.events.Open(e.EventUID); ok && uid == e.EventUID {
			keys = append(keys, uid)
		}
	}
	r.mu.Lock()
	keys = slices.AppendSeq(keys, maps.Keys(r.pages))
	r.mu.Unlock()
	var stats descriptionStats
	counted := map[string]bool{}
	for _, key := range keys {
		// Only what a request for the event would be answered with counts.
		event, cventID, err := r.publicByKey(key)
		if err != nil || counted[strings.ToLower(cventID)] {
			continue
		}
		counted[strings.ToLower(cventID)] = true
		switch {
		case r.websiteDescription(cventID) != "":
			stats.website++
		case event.Description != "":
			stats.cvent++
		default:
			stats.empty++
		}
	}
	return stats
}

// logDescriptions logs the counts when they change. No text or name is logged.
func (r *Resolver) logDescriptions(ctx context.Context) {
	stats := r.countDescriptions()
	if stats == r.descriptions {
		return
	}
	r.descriptions = stats
	slog.InfoContext(ctx, "public event descriptions", "from_website", stats.website,
		"from_cvent", stats.cvent, "empty", stats.empty)
}

// websiteDescription is the website's description of the Cvent event, empty
// when it has none or website descriptions are off.
func (r *Resolver) websiteDescription(cventID string) string {
	if r.noWebsiteDescriptions {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.websiteEvents[strings.ToLower(cventID)].description
}

// capText cuts s to at most limit characters, at a word boundary where there
// is one, and marks the cut with an ellipsis.
func capText(s string, limit int) string {
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	// The ellipsis takes the last character.
	end := limit - 1
	for end > 0 && !unicode.IsSpace(runes[end]) {
		end--
	}
	if end == 0 {
		end = limit - 1
	}
	return strings.TrimRightFunc(string(runes[:end]), unicode.IsSpace) + "…"
}

// RunWebsite reads the website's list every websiteInterval and matches it
// against the Cvent event list, until ctx ends. A failed read keeps the copy
// read before.
func (r *Resolver) RunWebsite(ctx context.Context) {
	if r.website == nil {
		return
	}
	ticker := time.NewTicker(linkCodeRetry)
	defer ticker.Stop()
	for {
		r.refreshWebsite(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// refreshWebsite reads the list when due, then matches the copy held, since
// the Cvent event list changes apart from it. Only one goroutine calls it.
func (r *Resolver) refreshWebsite(ctx context.Context) {
	if r.website == nil {
		return
	}
	if started := r.now(); !started.Before(r.websiteDue) {
		events, err := r.website.Events(ctx)
		if ctx.Err() != nil {
			return
		}
		// Counted from the start, a second early, so the tick an interval
		// on is not just too soon.
		r.websiteDue = started.Add(websiteInterval - time.Second)
		if err != nil {
			slog.WarnContext(ctx, "website events not read: keeping those read before", log.ErrKey, err)
			// With no copy at all, it is tried again soon.
			if r.websiteCopy == nil {
				r.websiteDue = started.Add(linkCodeRetry - time.Second)
			}
		} else {
			r.websiteCopy = events
		}
	}
	r.mu.Lock()
	list := r.list
	r.mu.Unlock()
	if !list.read || (r.eventMap != nil && !r.eventMap.read()) {
		return
	}
	var candidates []cvent.EventListing
	for _, id := range slices.Sorted(maps.Keys(list.byID)) {
		e := list.byID[id]
		if isRealEvent(e) && (r.configured(e.ID) || openForPublicPage(e, r.now())) {
			candidates = append(candidates, e)
		}
	}
	matches, stats := matchWebsite(r.websiteCopy, candidates, list)
	events, slugs := map[string]websiteEvent{}, map[string]string{}
	shared := map[string]int{}
	for _, item := range r.websiteCopy {
		shared[item.Slug]++
	}
	for id, i := range matches {
		item := r.websiteCopy[i]
		added := websiteEvent{cover: item.FeaturedImage, share: item.SocialImage, color: item.MenuColor,
			description: capText(plainText(item.Description), maxWebsiteDescription)}
		if added.cover == "" {
			added.cover = added.share
		}
		if added.share == "" {
			added.share = added.cover
		}
		if !r.websiteNoLogos {
			added.logo = item.WhiteLogo
		}
		if item.Slug != "" && shared[item.Slug] == 1 && !r.slugTaken(item.Slug, id, list) && r.reachable(id) {
			added.slug, slugs[item.Slug] = item.Slug, id
		}
		events[id] = added
	}
	r.mu.Lock()
	changed := r.websiteCopy != nil && (!r.websiteRead || stats != r.websiteStats)
	r.websiteEvents, r.websiteSlugs, r.websiteStats, r.websiteRead = events, slugs, stats, r.websiteCopy != nil
	r.mu.Unlock()
	if changed {
		slog.InfoContext(ctx, "website events matched", "events", len(r.websiteCopy), "matched", stats.matched,
			"unmatched", stats.unmatched, "ambiguous", stats.ambiguous, "slugs", len(slugs))
	}
	r.logDescriptions(ctx)
}

// slugTaken says whether a website slug is already another event's key: a
// configured key, a link code or an LFX event ID. That key keeps naming what
// it named.
func (r *Resolver) slugTaken(slug, cventID string, list eventList) bool {
	if uid, ok := r.events.ServedAs(slug); ok {
		own, _ := r.events.EventForCvent(cventID)
		return uid != own
	}
	if slices.ContainsFunc(list.byCode[slug], func(e cvent.EventListing) bool { return !strings.EqualFold(e.ID, cventID) }) {
		return true
	}
	if r.eventMap.names(slug) {
		uid, _ := r.eventMap.EventUID(cventID)
		return uid != slug
	}
	return false
}

// reachable says whether publicBySlug can name the Cvent event: a configured
// one by the event that has it, any other by an LFX event ID that is no
// configured event's key.
func (r *Resolver) reachable(cventID string) bool {
	if _, ok := r.events.EventForCvent(cventID); ok {
		return true
	}
	if r.configured(cventID) {
		return false
	}
	uid, ok := r.eventMap.EventUID(cventID)
	if !ok {
		return false
	}
	if _, taken := r.events.ServedAs(uid); taken {
		return false
	}
	back, ok := r.eventMap.CventEventID(uid)
	return ok && strings.EqualFold(back, cventID)
}

func isRealEvent(e cvent.EventListing) bool {
	return e.Page != nil && !e.Test && !e.Page.TestMode && e.Status == activeEventStatus
}

// matchWebsite gives each candidate the index of the website event that is
// the same one, by lower-case Cvent event ID. A website event that names its
// Cvent event is matched on that alone. Any other is matched on the first day
// and the name: first the same name, then, for what is left, one name's words
// all being among the other's. A match is one to one or none.
func matchWebsite(items []website.Event, candidates []cvent.EventListing, list eventList) (map[string]int, matchStats) {
	out := map[string]int{}
	usedItem := make([]bool, len(items))
	usedEvent := make([]bool, len(candidates))
	ambiguous := make([]bool, len(items))
	// pass pairs what is left by same, and takes the pairs that are the only
	// one of both sides. Every side of any pair is used up.
	pass := func(same func(i, j int) bool) {
		byItem, byEvent := map[int][]int{}, map[int][]int{}
		for i := range items {
			for j := range candidates {
				if !usedItem[i] && !usedEvent[j] && same(i, j) {
					byItem[i], byEvent[j] = append(byItem[i], j), append(byEvent[j], i)
				}
			}
		}
		for i, js := range byItem {
			usedItem[i] = true
			if len(js) == 1 && len(byEvent[js[0]]) == 1 {
				out[strings.ToLower(candidates[js[0]].ID)] = i
			} else {
				ambiguous[i] = true
			}
		}
		for j := range byEvent {
			usedEvent[j] = true
		}
	}

	// A code several listed events have is no one event's, whether or not
	// each has a page.
	coded := func(e cvent.EventListing, code string) bool { return e.LinkCode == code && len(list.byCode[code]) <= 1 }
	pass(func(i, j int) bool {
		item, e := items[i], candidates[j]
		switch {
		case item.LinkCode != "":
			return coded(e, item.LinkCode)
		case item.CventEventID != "":
			return strings.EqualFold(e.ID, item.CventEventID)
		case item.URLCode != "":
			return coded(e, item.URLCode)
		}
		return false
	})
	for i, item := range items {
		if item.LinkCode != "" || item.CventEventID != "" || item.URLCode != "" || item.URLAmbiguous {
			usedItem[i] = true
		}
		if item.URLAmbiguous && item.LinkCode == "" && item.CventEventID == "" {
			ambiguous[i] = true
		}
	}

	days, names := make([]string, len(candidates)), make([][]string, len(candidates))
	for j, e := range candidates {
		days[j], names[j] = localDay(e.Page), nameWords(e.Page.Name)
	}
	itemNames := make([][]string, len(items))
	for i, item := range items {
		itemNames[i] = nameWords(item.Name)
	}
	sameDay := func(i, j int) bool { return items[i].StartDate != "" && items[i].StartDate == days[j] }
	pass(func(i, j int) bool { return sameDay(i, j) && slices.Equal(itemNames[i], names[j]) })

	// A listed event with exactly a website event's name keeps it, even one
	// with no page, so a co-located event does not take it.
	for _, e := range list.byID {
		if !isRealEvent(e) {
			continue
		}
		day, words := localDay(e.Page), nameWords(e.Page.Name)
		for i := range items {
			if items[i].StartDate != "" && items[i].StartDate == day && slices.Equal(itemNames[i], words) {
				usedItem[i] = true
			}
		}
	}
	pass(func(i, j int) bool { return sameDay(i, j) && subset(itemNames[i], names[j]) })

	stats := matchStats{matched: len(out)}
	for i := range items {
		if ambiguous[i] {
			stats.ambiguous++
		}
	}
	stats.unmatched = len(items) - stats.matched - stats.ambiguous
	return out, stats
}

// localDay is the event's first day in its own time zone, empty when either
// cannot be read.
func localDay(e *cvent.Event) string {
	start, err := time.Parse(time.RFC3339, e.StartDate)
	if err != nil || e.Timezone == "" {
		return ""
	}
	zone, err := time.LoadLocation(e.Timezone)
	if err != nil {
		return ""
	}
	return start.In(zone).Format(time.DateOnly)
}

var trailingYear = regexp.MustCompile(`^(19|20)\d\d$`)

// nameWords is a name's words in lower case, without punctuation, "+", "&" or
// a trailing year.
func nameWords(name string) []string {
	words := strings.FieldsFunc(strings.ToLower(name), func(c rune) bool {
		return !unicode.IsLetter(c) && !unicode.IsDigit(c)
	})
	if n := len(words); n > 0 && trailingYear.MatchString(words[n-1]) {
		words = words[:n-1]
	}
	return words
}

// fillerWords are left out when one name's words are looked for in another's.
var fillerWords = map[string]bool{"the": true, "maps": true}

// subset says whether all the words of either name are among the other's.
func subset(a, b []string) bool {
	within := func(a, b []string) bool {
		found := false
		for _, w := range a {
			if fillerWords[w] {
				continue
			}
			if !slices.Contains(b, w) {
				return false
			}
			found = true
		}
		return found
	}
	return within(a, b) || within(b, a)
}

// addWebsite adds what the website says about the Cvent event to its page.
func (r *Resolver) addWebsite(event *PublicEvent, cventID string) {
	r.mu.Lock()
	added, onWebsite := r.websiteEvents[strings.ToLower(cventID)]
	r.mu.Unlock()
	// The slug is given only while it still names this event.
	if added.slug != "" {
		if named, _, ok := r.aliased(added.slug); !ok || !strings.EqualFold(named, cventID) {
			added.slug = ""
		}
	}
	event.PreferredSlug, event.CoverURL, event.ShareImageURL = added.slug, added.cover, added.share
	event.LogoURL, event.MenuColor, event.OnWebsite = added.logo, added.color, onWebsite
	if description := r.websiteDescription(cventID); description != "" {
		event.Description = description
	}
}

// aliased is the Cvent event a website slug names now. The match is up to a
// minute old, so whether the slug is another event's key is asked again.
func (r *Resolver) aliased(slug string) (string, eventList, bool) {
	r.mu.Lock()
	cventID, ok := r.websiteSlugs[slug]
	list := r.list
	r.mu.Unlock()
	if !ok || r.slugTaken(slug, cventID, list) || !r.reachable(cventID) {
		return "", list, false
	}
	return cventID, list, true
}

// publicBySlug serves the event a website slug names, for a key nothing else
// answers to.
func (r *Resolver) publicBySlug(slug string) (PublicEvent, string, error) {
	if _, configured := r.events.ServedAs(slug); configured || r.website == nil {
		return PublicEvent{}, "", ErrEventNotServed
	}
	r.mu.Lock()
	read := r.websiteRead
	r.mu.Unlock()
	// A link code and an LFX event ID have no hyphen, so only a key that may
	// be a slug waits for the website.
	if !read && strings.Contains(slug, "-") {
		return PublicEvent{}, "", ErrPublicNotRead
	}
	cventID, _, ok := r.aliased(slug)
	if !ok {
		return PublicEvent{}, "", ErrEventNotServed
	}
	if uid, ok := r.events.EventForCvent(cventID); ok {
		return r.publicByKey(uid)
	}
	uid, ok := r.eventMap.EventUID(cventID)
	if !ok {
		return PublicEvent{}, "", ErrEventNotServed
	}
	return r.publicByKey(uid)
}

// Public returns the public content of the open event served under key, as
// the refresher last read it. It never calls Cvent or the website.
func (r *Resolver) Public(key string) (PublicEvent, error) {
	event, cventID, err := r.publicByKey(key)
	if errors.Is(err, ErrEventNotServed) {
		event, cventID, err = r.publicBySlug(key)
	}
	if err != nil {
		return PublicEvent{}, err
	}
	r.addWebsite(&event, cventID)
	return event, nil
}
