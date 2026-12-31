// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/project"
)

// publicPageAfterEnd is how long after it ends an event keeps its page.
const publicPageAfterEnd = 30 * 24 * time.Hour

// PageProjects finds an event's project and what an anonymous visitor may be
// told about it.
type PageProjects interface {
	// PublicHost fails with project.ErrNotPublic for a project an anonymous
	// visitor may not see, and otherwise when it cannot be read now.
	PublicHost(ctx context.Context, projectUID string) (project.Host, error)
	// UIDForSFID fails the same way, with project.ErrNotPublic when the
	// Salesforce ID has no project.
	UIDForSFID(ctx context.Context, sfid string) (string, error)
}

// pageHost is the public host of one event no one configured, as last checked.
// A nil host means its project is not public, or unread that it could not be
// read, so whether it is public is not known.
type pageHost struct {
	host   *project.Host
	unread bool
	sfid   string
	due    time.Time
}

// ServeEveryEvent also serves a public page for each open event of the Cvent
// account that no one configured, when the event map gives its LFX event and
// that event's project is public. It needs the event map and the event list
// read in the background.
func (r *Resolver) ServeEveryEvent(projects PageProjects) *Resolver {
	r.pageProjects = projects
	return r
}

// openForPublicPage says whether an event of the list may have a public page:
// taking registrations, open to the public, with a Cvent registration page,
// not a test event and not ended more than publicPageAfterEnd ago. What Cvent
// does not say counts against it.
func openForPublicPage(e cvent.EventListing, now time.Time) bool {
	page := e.Page
	if page == nil || e.Test || page.TestMode || e.Status != activeEventStatus {
		return false
	}
	switch page.EventStatus {
	case "Upcoming", "Ongoing", "Completed":
	default:
		return false
	}
	if page.SecurityLevel != "Public" && page.SecurityLevel != "Public and Private" {
		return false
	}
	if page.Name == "" || strings.Contains(strings.ToLower(page.Name), "do not use") {
		return false
	}
	if u, err := url.Parse(e.RegistrationURL); err != nil || u.Scheme != "https" || u.Host == "" {
		return false
	}
	end, err := time.Parse(time.RFC3339, page.EndDate)
	return err == nil && now.Sub(end) <= publicPageAfterEnd
}

// publicPage returns the page of the event no one configured that key names,
// its LFX event ID or the code of its Cvent web link, from memory only.
func (r *Resolver) publicPage(key string) (PublicEvent, string, error) {
	if r.pageProjects == nil {
		return PublicEvent{}, "", ErrEventNotServed
	}
	cventID, byID := r.eventMap.CventEventID(key)
	r.mu.Lock()
	list, read := r.list, r.pagesRead
	r.mu.Unlock()
	if !read || r.now().Sub(list.readAt) > publicMaxAge {
		return PublicEvent{}, "", ErrPublicNotRead
	}
	coded := list.byCode[key]
	listing, ok := list.byID[cventID]
	// An LFX event ID is never read as a link code, so a key the platform's
	// table has but cannot answer for serves nothing.
	if (!byID || !ok) && r.eventMap.names(key) {
		return PublicEvent{}, "", ErrEventNotServed
	}
	if !byID || !ok {
		if len(coded) != 1 {
			if len(coded) > 1 {
				slog.Info("public event claimed by several events, serving none", "slug", key)
			}
			return PublicEvent{}, "", ErrEventNotServed
		}
		listing = coded[0]
	} else if len(coded) > 0 && (len(coded) > 1 || !strings.EqualFold(coded[0].ID, listing.ID)) {
		slog.Info("public event claimed by several events, serving none", "slug", key)
		return PublicEvent{}, "", ErrEventNotServed
	}
	uid, mapped := r.eventMap.EventUID(listing.ID)
	// Which of the events sharing a link code a registration page belongs to
	// cannot be told.
	if !mapped || len(list.byCode[listing.LinkCode]) > 1 || r.configuredEvent(uid, listing) ||
		!openForPublicPage(listing, r.now()) {
		return PublicEvent{}, "", ErrEventNotServed
	}
	r.mu.Lock()
	page := r.pages[uid]
	r.mu.Unlock()
	sfid, ok := r.eventMap.ProjectSFID(uid)
	if !ok {
		return PublicEvent{}, "", ErrEventNotServed
	}
	// Not checked yet, such as an event just listed or given another project,
	// or not readable: whether it is public is not known.
	if page.sfid != sfid || page.unread {
		return PublicEvent{}, "", ErrPublicNotRead
	}
	if page.host == nil {
		return PublicEvent{}, "", ErrEventNotServed
	}
	content := publicContent(listing.Page)
	host := *page.host
	content.Host, content.RegistrationURL = &host, listing.RegistrationURL
	return content, listing.ID, nil
}

// configuredEvent says whether the event is configured here, by its LFX event
// ID, its link code or its Cvent event, enabled or not.
func (r *Resolver) configuredEvent(uid string, listing cvent.EventListing) bool {
	_, byID := r.events.ServedAs(uid)
	_, byCode := r.events.ServedAs(listing.LinkCode)
	return byID || byCode || r.configured(listing.ID)
}

// RunPages checks the projects of the events no one configured at once, then
// again as they fall due, until ctx ends. It runs apart from RunPublic, so a
// slow project read delays no configured event.
func (r *Resolver) RunPages(ctx context.Context) {
	if r.pageProjects == nil {
		return
	}
	ticker := time.NewTicker(linkCodeRetry)
	defer ticker.Stop()
	for {
		r.refreshPages(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// refreshPages checks the project of each open event no one configured that is
// due, one at a time and each project once, so a request never waits for one.
// It reads nothing until both the event list and the event map are read.
func (r *Resolver) refreshPages(ctx context.Context) {
	if r.pageProjects == nil || !r.eventMap.read() {
		return
	}
	r.mu.Lock()
	list := r.list
	r.mu.Unlock()
	if !list.read {
		return
	}
	pages := map[string]pageHost{}
	checked := map[string]pageHost{}
	served := 0
	r.mu.Lock()
	before := countPages(r.pages)
	r.mu.Unlock()
	for _, listing := range list.byID {
		if ctx.Err() != nil {
			return
		}
		uid, ok := r.eventMap.EventUID(listing.ID)
		if !ok || r.configuredEvent(uid, listing) || !openForPublicPage(listing, r.now()) {
			continue
		}
		sfid, ok := r.eventMap.ProjectSFID(uid)
		if !ok {
			continue
		}
		r.mu.Lock()
		page, held := r.pages[uid]
		r.mu.Unlock()
		if !held || page.sfid != sfid || !r.now().Before(page.due) {
			if page, ok = checked[sfid]; !ok {
				page = r.checkPage(ctx, sfid)
				checked[sfid] = page
			}
			// Kept at once, so a change is not held back by the events left.
			r.mu.Lock()
			r.pages[uid] = page
			r.mu.Unlock()
		}
		pages[uid] = page
		if page.host != nil {
			served++
		}
	}
	if ctx.Err() != nil {
		return
	}
	r.mu.Lock()
	changed := !r.pagesRead || served != before
	r.pages, r.pagesRead = pages, true
	r.mu.Unlock()
	if changed {
		slog.InfoContext(ctx, "public event pages read", "listed", len(list.byID), "served", served,
			"project_not_served", len(pages)-served)
	}
}

// checkPage reads the public host of the project. One that cannot be read is
// tried again after linkCodeRetry, any other answer after publicTTL.
func (r *Resolver) checkPage(ctx context.Context, sfid string) pageHost {
	page := pageHost{sfid: sfid, due: r.now().Add(publicTTL)}
	host, err := r.pageHostOf(ctx, sfid)
	switch {
	case err == nil:
		page.host = &host
	case !errors.Is(err, project.ErrNotPublic):
		page.unread, page.due = true, r.now().Add(linkCodeRetry)
	}
	return page
}

// pageHostOf is the public host of the project with the Salesforce ID.
func (r *Resolver) pageHostOf(ctx context.Context, sfid string) (project.Host, error) {
	uid, err := r.pageProjects.UIDForSFID(ctx, sfid)
	if err != nil {
		return project.Host{}, err
	}
	return r.pageProjects.PublicHost(ctx, uid)
}

func countPages(pages map[string]pageHost) int {
	n := 0
	for _, p := range pages {
		if p.host != nil {
			n++
		}
	}
	return n
}
