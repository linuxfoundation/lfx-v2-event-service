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
	// countRenew is how often a count still reading extends its lease: a large
	// event takes longer to read than the lease lasts.
	countRenew = countLease / 3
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
	// Settled first, so this pass's counts cover what it marks.
	settleErr := c.settleRedemptions(ctx)
	records, err := c.store.records(ctx, recordPrefix)
	if err != nil {
		return errors.Join(settleErr, err)
	}
	now := c.now()
	oldest := now.AddDate(0, 0, -countedDays).UTC().Format(time.DateOnly)
	events := map[string][]*record{}
	var errs []error
	for _, r := range records {
		// Expiry needs no call to Cvent, so the index learns of it even for a
		// code too old to count or an event Cvent cannot be read for.
		if r.Active && r.ExpiresOn < today(now, r.Timezone) {
			if _, err := c.store.update(ctx, c.store.recordKey(r.EventUID, r.UID), func(current *record) bool {
				// An expiry moved since r was read leaves the code live.
				if !current.Active || current.ExpiresOn >= today(now, current.Timezone) {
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
		claim, err := c.store.claimCount(ctx, eventUID, claimed, claimed.Add(countLease))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if claim != nil {
			errs = append(errs, c.countClaimed(ctx, claim, eventUID, codes))
		}
	}
	errs = append(errs, settleErr, c.purgeShares(ctx, records))
	return errors.Join(errs...)
}

// countClaimed counts an event, renewing its lease until done. A lease lost to
// another replica stops the count.
func (c *Codes) countClaimed(ctx context.Context, claim *countClaim, eventUID string, codes []*record) error {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(countRenew)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := claim.renew(ctx, c.now().Add(countLease)); err != nil {
					cancel()
					return
				}
			}
		}
	}()
	defer func() { cancel(); <-done }()
	return c.countEvent(ctx, claim, eventUID, codes)
}

// countEvent counts an event's codes, those of each Cvent event apart: an
// event the platform maps to another Cvent event keeps the codes created on
// the one before.
func (c *Codes) countEvent(ctx context.Context, claim *countClaim, eventUID string, codes []*record) error {
	byCvent := map[string][]*record{}
	for _, r := range codes {
		id := strings.ToLower(r.CventEventID)
		byCvent[id] = append(byCvent[id], r)
	}
	var errs []error
	for _, group := range byCvent {
		errs = append(errs, c.countCventEvent(ctx, claim, eventUID, group))
	}
	return errors.Join(errs...)
}

// countCventEvent counts the codes of one Cvent event.
func (c *Codes) countCventEvent(ctx context.Context, claim *countClaim, eventUID string, codes []*record) error {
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
	// Only the holder saves: a replica that took the lease over may already
	// have saved a newer count.
	if err := claim.renew(ctx, c.now().Add(countLease)); err != nil {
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
		active = active && r.ExpiresOn >= today(c.now(), r.Timezone)
		if i >= 0 && states[i].Used != nil && *states[i].Used != used {
			slog.WarnContext(ctx, "company code use counts differ", "event_uid", eventUID, "code_uid", r.UID,
				"counted", used, "cvent_used", *states[i].Used)
		}
		// r was read before the order lines, so they cover its registrations.
		counted := len(r.RegisteredTo)
		if _, err := c.store.update(ctx, c.store.recordKey(eventUID, r.UID), func(current *record) bool {
			// A registration made since r was read may or may not be in the
			// lines: the next pass counts it.
			// Nor, for one whose expiry moved meanwhile, what was read of it.
			if len(current.RegisteredTo) != counted || current.ExpiresOn != r.ExpiresOn {
				return false
			}
			if current.Used == used && current.Active == active {
				changed := current.Counted != counted
				current.Counted = counted
				return changed
			}
			current.Used, current.Active, current.UpdatedAt, current.Counted = used, active, c.now().UTC(), counted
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
