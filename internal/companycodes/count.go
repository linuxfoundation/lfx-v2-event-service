// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package companycodes

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

const (
	// CountInterval is how often uses are counted. Each pass reads every
	// order line of an event with codes, on Cvent's shared quota.
	CountInterval = 15 * time.Minute
	// countLease keeps other replicas from counting an event again within an
	// interval.
	countLease = CountInterval - time.Minute
	// countedDays is how long after its expiry a code is still counted, for
	// orders cancelled late.
	countedDays = 30
)

// Run counts uses every CountInterval until ctx ends. Every replica may run
// it: an event is counted by one.
func (c *Codes) Run(ctx context.Context) {
	ticker := time.NewTicker(CountInterval)
	defer ticker.Stop()
	for {
		if err := c.Count(ctx); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "company code use count incomplete", log.ErrKey, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Count counts the uses of every event's codes: the order lines that are
// active, not deleted and carry the code, however they were registered. It
// also finishes codes left pending. A failed event does not stop the others.
func (c *Codes) Count(ctx context.Context) error {
	records, err := c.store.records(ctx, recordPrefix)
	if err != nil {
		return err
	}
	now := c.now()
	oldest := now.AddDate(0, 0, -countedDays).UTC().Format(time.DateOnly)
	events := map[string][]*record{}
	var errs []error
	for _, r := range records {
		// Expiry needs no call to Cvent, so the index learns of it even for a
		// code too old to count or an event Cvent cannot be read for.
		if r.Active && r.ExpiresOn < today(now) {
			if _, err := c.store.update(ctx, c.store.recordKey(r.EventUID, r.UID), func(current *record) bool {
				if !current.Active {
					return false
				}
				current.Active, current.UpdatedAt = false, now.UTC()
				current.Revision++
				return true
			}); err != nil {
				errs = append(errs, err)
			}
		}
		if r.State != stateFailed && r.ExpiresOn >= oldest {
			events[r.EventUID] = append(events[r.EventUID], r)
		}
	}
	for eventUID, codes := range events {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Read the clock again: earlier events' reads take time.
		claimed := c.now()
		ok, err := c.store.claimCount(ctx, eventUID, claimed, claimed.Add(countLease))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if ok {
			errs = append(errs, c.countEvent(ctx, eventUID, codes))
		}
	}
	return errors.Join(errs...)
}

func (c *Codes) countEvent(ctx context.Context, eventUID string, codes []*record) error {
	cventID := codes[0].CventEventID
	states, err := c.cvent.ListDiscountStates(ctx, cventID)
	if err != nil {
		return err
	}
	for _, r := range codes {
		if r.State == statePending {
			// Its outcome is logged by finish; the next pass counts it.
			_, _ = c.finish(ctx, c.store.recordKey(eventUID, r.UID), r, states)
		}
	}
	lines, err := c.cvent.ListDiscountedItems(ctx, cventID)
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range codes {
		if r.State != stateReady {
			continue
		}
		code, err := c.store.sealer.Open(r.Code, r.UID+"/code")
		if err != nil {
			errs = append(errs, errors.New("a company code cannot be opened"))
			continue
		}
		used := uses(lines, r.DiscountID, code)
		i := slices.IndexFunc(states, func(s cvent.DiscountState) bool { return cvent.SameID(s.ID, r.DiscountID) })
		// A discount Cvent no longer lists is not active; one it says nothing
		// about keeps what was known.
		active := false
		if i >= 0 {
			active = r.Active
			if states[i].Active != nil {
				active = *states[i].Active
			}
		}
		active = active && r.ExpiresOn >= today(c.now())
		if i >= 0 && states[i].Used != nil && *states[i].Used != used {
			slog.WarnContext(ctx, "company code use counts differ", "event_uid", eventUID, "code_uid", r.UID,
				"counted", used, "cvent_used", *states[i].Used)
		}
		if _, err := c.store.update(ctx, c.store.recordKey(eventUID, r.UID), func(current *record) bool {
			if current.Used == used && current.Active == active {
				return false
			}
			current.Used, current.Active, current.UpdatedAt = used, active, c.now().UTC()
			current.Revision++
			return true
		}); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// uses counts the active lines carrying the discount, by its id or code.
func uses(lines []cvent.DiscountedItem, discountID, code string) int {
	n := 0
	for _, line := range lines {
		if !line.Active || line.Deleted {
			continue
		}
		if slices.ContainsFunc(line.Discounts, func(d cvent.ItemDiscount) bool {
			return (d.ID != "" && cvent.SameID(d.ID, discountID)) || (d.Code != "" && strings.EqualFold(d.Code, code))
		}) {
			n++
		}
	}
	return n
}
