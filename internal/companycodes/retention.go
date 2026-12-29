// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package companycodes

import (
	"context"
	"errors"
	"strings"
	"time"
)

// Share records and share requests hold recipients' addresses. They are
// deleted 90 days after the event ends, or when the code expires if that is
// later.

const (
	shareRetention = 90 * 24 * time.Hour
	// unknownEndRetention counts from the code's expiry when no end of the
	// event can be had, as for the state records of an event not found.
	unknownEndRetention = 400 * 24 * time.Hour
	// purgeEvery is how often one replica looks for shares to delete.
	purgeEvery = 24 * time.Hour
)

// codeShares is the stored keys that name the people one code was shared with.
type codeShares struct {
	keys []string
	// end is the latest event end the shares were sent with.
	end time.Time
}

// purgeShares deletes the shares of the codes whose retention is over.
func (c *Codes) purgeShares(ctx context.Context, records []*record) error {
	now := c.now()
	claim, err := c.store.claimCount(ctx, "share-retention", now, now.Add(purgeEvery))
	if err != nil || claim == nil {
		return err
	}
	shared, err := c.sharesByCode(ctx)
	errs := []error{err, c.purgeEventShares(ctx, now), c.store.resyncCounters(ctx)}
	for _, r := range records {
		s := shared[r.UID]
		if s == nil || r.ExpiresOn >= today(now, r.Timezone) || !c.retentionOver(ctx, r, s.end, now) {
			continue
		}
		errs = append(errs, c.purgeCode(ctx, r, s.keys))
	}
	return errors.Join(errs...)
}

func (c *Codes) sharesByCode(ctx context.Context) (map[string]*codeShares, error) {
	out := map[string]*codeShares{}
	of := func(uid string) *codeShares {
		if out[uid] == nil {
			out[uid] = &codeShares{}
		}
		return out[uid]
	}
	var errs []error
	for _, prefix := range []string{sharePrefix, shareOpPrefix} {
		keys, err := c.store.keys(ctx, prefix+">")
		if err != nil {
			return out, err
		}
		for _, key := range keys {
			// Both kinds of record name their code.
			var v struct {
				CodeUID string `json:"code_uid"`
				End     string `json:"end"`
			}
			_, found, err := c.store.getJSON(ctx, key, &v)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if !found {
				continue
			}
			s := of(v.CodeUID)
			s.keys = append(s.keys, key)
			if end, err := time.Parse(time.RFC3339, v.End); err == nil && end.After(s.end) {
				s.end = end
			}
		}
	}
	return out, errors.Join(errs...)
}

// retentionOver reports whether an expired code's shares are due. The event's
// end is read from Cvent, since it may have moved; sharedEnd stands in when it
// cannot be read.
func (c *Codes) retentionOver(ctx context.Context, r *record, sharedEnd, now time.Time) bool {
	end := sharedEnd
	event, err := c.cvent.GetEvent(ctx, r.CventEventID)
	if err != nil {
		logCvent(ctx, "company code event not read", r.UID, err)
	} else if current, perr := time.Parse(time.RFC3339, event.EndDate); perr == nil {
		end = current
	}
	if !end.IsZero() {
		return now.After(end.Add(shareRetention))
	}
	expiry, err := time.Parse(time.DateOnly, r.ExpiresOn)
	return err == nil && now.After(expiry.Add(unknownEndRetention))
}

// purgeCode removes a code's shares, their history included, and the hashed
// addresses on its record. The index keeps how many there were.
func (c *Codes) purgeCode(ctx context.Context, r *record, keys []string) error {
	if _, err := c.store.update(ctx, c.store.recordKey(r.EventUID, r.UID), func(current *record) bool {
		if len(current.SharedTo) == 0 && len(current.RegisteredTo) == 0 && len(current.Sending) == 0 {
			return false
		}
		current.PurgedShared += len(current.SharedTo)
		current.SharedTo, current.RegisteredTo, current.Sending, current.Counted = nil, nil, nil, 0
		return true
	}); err != nil {
		return err
	}
	var errs []error
	for _, key := range keys {
		if strings.HasPrefix(key, sharePrefix) {
			errs = append(errs, c.store.kv.Purge(ctx, pendingKey(key)))
		}
		errs = append(errs, c.store.kv.Purge(ctx, key))
	}
	return errors.Join(errs...)
}

// purgeEventShares deletes the event shares (#170) whose retention is over:
// 90 days after their event ends, or with no end to be had, 400 days after
// they were made.
func (c *Codes) purgeEventShares(ctx context.Context, now time.Time) error {
	// The end of each Cvent event, read once; zero when it cannot be read.
	ends := map[string]time.Time{}
	var errs []error
	for _, prefix := range []string{eventSharePrefix, eventShareOpPrefix} {
		keys, err := c.store.keys(ctx, prefix+">")
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		for _, key := range keys {
			var v struct {
				CventEventID string    `json:"cvent_event_id"`
				End          string    `json:"end"`
				SentAt       time.Time `json:"sent_at"`
				CreatedAt    time.Time `json:"created_at"`
			}
			_, found, err := c.store.getJSON(ctx, key, &v)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if !found {
				continue
			}
			current, read := ends[v.CventEventID]
			if !read {
				event, err := c.cvent.GetEvent(ctx, v.CventEventID)
				if err != nil {
					logCvent(ctx, "company share event not read", "", err)
				} else {
					current, _ = time.Parse(time.RFC3339, event.EndDate)
				}
				ends[v.CventEventID] = current
			}
			end := current
			if end.IsZero() {
				end, _ = time.Parse(time.RFC3339, v.End)
			}
			due := end.Add(shareRetention)
			if end.IsZero() {
				made := v.SentAt
				if made.IsZero() {
					made = v.CreatedAt
				}
				due = made.Add(unknownEndRetention)
			}
			if now.After(due) {
				errs = append(errs, c.store.kv.Purge(ctx, key))
			}
		}
	}
	return errors.Join(errs...)
}
