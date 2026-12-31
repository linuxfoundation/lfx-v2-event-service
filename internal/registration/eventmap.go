// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"log/slog"
	"maps"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/snowflake"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

const (
	// EventMapInterval is how often the event map is read again. The read
	// is answered from Snowflake's result cache, at no cost, while the
	// table is unchanged.
	EventMapInterval = 15 * time.Minute
	// eventMapRetry is how long a failed read waits before it is tried
	// again; the map read before is kept meanwhile.
	eventMapRetry = 5 * time.Minute
)

var (
	// lfxEventUID matches an LFX event ID: the platform's own IDs, such as
	// lfmZSsBde09Nb7LMue, and older events' Salesforce IDs.
	lfxEventUID = regexp.MustCompile(`^[A-Za-z0-9]{1,64}$`)
	// cventEventUUID matches a Cvent event ID, in either case.
	cventEventUUID = regexp.MustCompile(`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`)
)

// EventMappingSource reads the LFX to Cvent event mapping.
type EventMappingSource interface {
	EventMappings(ctx context.Context) ([]snowflake.EventMapping, error)
}

// EventMap is the platform's LFX to Cvent event mapping, read from its event
// table every EventMapInterval and kept in memory. A Cvent event two LFX
// events claim is left out, since which one it is cannot be told, and so is
// an event the platform marks a test event.
type EventMap struct {
	source   EventMappingSource
	interval time.Duration
	retry    time.Duration
	now      func() time.Time

	mu sync.RWMutex
	// byCvent holds each mapped Cvent event's LFX event ID, by lower-case
	// Cvent event ID.
	byCvent map[string]string
	// byEvent is byCvent the other way, for the LFX events the table gives
	// exactly one Cvent event.
	byEvent map[string]string
	// projects holds each LFX event's project, by LFX event ID, for those
	// whose rows name exactly one.
	projects map[string]string
	// named holds every LFX event ID the rows name, those left out included.
	named map[string]bool
	// readAt is when the map was last read; zero until it is.
	readAt time.Time
}

// newEventMap returns an EventMap read from source once Run starts.
func newEventMap(source EventMappingSource) *EventMap {
	return &EventMap{source: source, interval: EventMapInterval, retry: eventMapRetry, now: time.Now}
}

// EventUID returns the LFX event ID the platform maps the Cvent event ID, in
// either case, to: false until the map is first read, and for an event it
// does not map.
func (m *EventMap) EventUID(cventEventID string) (string, bool) {
	if m == nil {
		return "", false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	uid, ok := m.byCvent[strings.ToLower(cventEventID)]
	return uid, ok
}

// CventEventID returns the lower-case Cvent event ID the platform maps the LFX
// event ID, matched exactly, to: false until the map is first read, for an
// event it does not map, and for one it gives more than one Cvent event.
func (m *EventMap) CventEventID(eventUID string) (string, bool) {
	if m == nil {
		return "", false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	cventID, ok := m.byEvent[eventUID]
	return cventID, ok
}

// ProjectSFID returns the Salesforce ID of the LFX event's project: false
// until the map is first read, and when its rows name none or several.
func (m *EventMap) ProjectSFID(eventUID string) (string, bool) {
	if m == nil {
		return "", false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	sfid, ok := m.projects[eventUID]
	return sfid, ok
}

// names says whether the table has the LFX event ID, whether or not it maps it.
func (m *EventMap) names(eventUID string) bool {
	if m == nil {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.named[eventUID]
}

// read says whether the map was ever read.
func (m *EventMap) read() bool {
	if m == nil {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return !m.readAt.IsZero()
}

// Run reads the map at once, then every interval, until ctx ends. A failed
// read is tried again after retry, keeping the map read before.
func (m *EventMap) Run(ctx context.Context) {
	for {
		wait := m.interval
		if err := m.Refresh(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			wait = m.retry
			m.mu.RLock()
			readAt := m.readAt
			m.mu.RUnlock()
			attrs := []any{log.ErrKey, err}
			if !readAt.IsZero() {
				attrs = append(attrs, "map_age", m.now().Sub(readAt).Round(time.Second))
			}
			slog.WarnContext(ctx, "event map not read: keeping the map read before", attrs...)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// Refresh reads the map once and replaces the one in memory; a failed read
// keeps the map read before.
func (m *EventMap) Refresh(ctx context.Context) error {
	rows, err := m.source.EventMappings(ctx)
	if err != nil {
		return err
	}
	byCvent, report := buildEventMap(rows)
	byEvent := reverseEventMap(rows, byCvent)
	projects := eventProjects(rows)
	named := make(map[string]bool, len(rows))
	for _, r := range rows {
		named[strings.TrimSpace(r.EventUID)] = true
	}
	m.mu.Lock()
	first := m.readAt.IsZero()
	changed := !maps.Equal(byCvent, m.byCvent)
	m.byCvent, m.byEvent, m.projects, m.named, m.readAt = byCvent, byEvent, projects, named, m.now()
	m.mu.Unlock()
	level := slog.LevelDebug
	if first || changed {
		level = slog.LevelInfo
	}
	slog.Log(ctx, level, "event map read", "mapped", len(byCvent), "rows", len(rows),
		"test", report.test, "invalid", report.invalid, "ambiguous", report.ambiguous)
	return nil
}

// eventIDs returns a row's IDs as the map holds them, and whether both are
// well formed.
func eventIDs(r snowflake.EventMapping) (uid, cventID string, ok bool) {
	uid, cventID = strings.TrimSpace(r.EventUID), strings.ToLower(strings.TrimSpace(r.CventEventID))
	return uid, cventID, lfxEventUID.MatchString(uid) && cventEventUUID.MatchString(cventID)
}

// reverseEventMap maps each LFX event to its Cvent event, from the rows and
// the map built of them. An LFX event the rows give several Cvent events, a
// test event's row included, is left out, since which one it is cannot be
// told, and so is one whose Cvent event byCvent does not give it.
func reverseEventMap(rows []snowflake.EventMapping, byCvent map[string]string) map[string]string {
	claims := make(map[string]map[string]struct{}, len(rows))
	for _, r := range rows {
		uid, cventID, ok := eventIDs(r)
		if !ok {
			continue
		}
		if claims[uid] == nil {
			claims[uid] = map[string]struct{}{}
		}
		claims[uid][cventID] = struct{}{}
	}
	byEvent := make(map[string]string, len(byCvent))
	for cventID, uid := range byCvent {
		if len(claims[uid]) == 1 {
			byEvent[uid] = cventID
		}
	}
	return byEvent
}

// eventProjects maps each LFX event to the project its rows name, leaving
// out an event whose rows name several.
func eventProjects(rows []snowflake.EventMapping) map[string]string {
	projects := make(map[string]string, len(rows))
	several := map[string]bool{}
	for _, r := range rows {
		uid, sfid := strings.TrimSpace(r.EventUID), strings.TrimSpace(r.ProjectSFID)
		if sfid == "" {
			continue
		}
		if held, ok := projects[uid]; ok && held != sfid {
			several[uid] = true
		}
		projects[uid] = sfid
	}
	for uid := range several {
		delete(projects, uid)
	}
	return projects
}

// eventMapReport counts the rows left out of the map.
type eventMapReport struct {
	// test counts the rows of events the platform marks test events.
	test int
	// invalid counts the rows whose IDs are malformed or missing.
	invalid int
	// ambiguous counts the Cvent events several LFX events claim.
	ambiguous int
}

func buildEventMap(rows []snowflake.EventMapping) (map[string]string, eventMapReport) {
	var report eventMapReport
	byCvent := make(map[string]string, len(rows))
	claims := make(map[string]map[string]struct{}, len(rows))
	for _, r := range rows {
		uid, cventID, ok := eventIDs(r)
		if !ok {
			report.invalid++
			continue
		}
		// A test event's claim still counts, so a real event sharing its
		// Cvent event is not mapped to the wrong one.
		if claims[cventID] == nil {
			claims[cventID] = map[string]struct{}{}
		}
		claims[cventID][uid] = struct{}{}
		if r.Test {
			report.test++
			continue
		}
		byCvent[cventID] = uid
	}
	for cventID, uids := range claims {
		if len(uids) > 1 {
			report.ambiguous++
			delete(byCvent, cventID)
		}
	}
	return byCvent, report
}
