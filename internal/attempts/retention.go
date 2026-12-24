// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package attempts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// Retention says how long a reservation record, with its attempts, is kept
// (decided Dec 8, 2026, #27).
type Retention struct {
	// AfterEventEnd keeps every record until this long after its event ends.
	// An EventEnd reports an end only for an event that takes no more
	// registrations, so releasing the reservation cannot allow a duplicate,
	// and by then operators have had time to resolve anything that needed
	// attention.
	AfterEventEnd time.Duration
	// Unreserved purges a record none of whose attempts holds the
	// reservation, such as one of only rejected attempts, this long after
	// its last change, whatever its event's dates. Reconciliation passes and
	// publishing are not changes: a confirmed attempt is checked daily.
	Unreserved time.Duration
	// Unknown purges a record whose event end cannot be found, such as one
	// whose event is no longer configured, this long after its last change.
	// A reserved record of an EventOpen event is never purged.
	Unknown time.Duration
}

// DefaultRetention is the decided retention.
var DefaultRetention = Retention{
	AfterEventEnd: 90 * 24 * time.Hour,
	Unreserved:    30 * 24 * time.Hour,
	Unknown:       400 * 24 * time.Hour,
}

// EventPhase is what is known of an event's end.
type EventPhase int

const (
	// EventUnknown is an event whose end cannot be told, for example because
	// it is no longer configured.
	EventUnknown EventPhase = iota
	// EventOpen is an event that still takes registrations, whatever its end
	// date. Releasing a reservation could then allow a duplicate, so a
	// reserved record is kept as long as the event is open.
	EventOpen
	// EventClosed is an event that takes no more registrations and has
	// ended at its end time.
	EventClosed
)

// EventEnd returns what is known of an LFX event's end, and the end of an
// EventClosed event; an error means it could not be read now, and the
// record is kept for a later pass.
type EventEnd func(ctx context.Context, eventUID string) (end time.Time, phase EventPhase, err error)

// expired reports whether the record is past retention at now.
func (r Retention) expired(rec *record, now time.Time, end time.Time, phase EventPhase) bool {
	var last time.Time
	reserved := false
	for i := range rec.Attempts {
		a := &rec.Attempts[i]
		if c := a.changed(); c.After(last) {
			last = c
		}
		if a.holds(now) {
			reserved = true
		}
	}
	switch {
	case phase == EventClosed && now.After(end.Add(r.AfterEventEnd)):
		return true
	case !reserved && now.After(last.Add(r.Unreserved)):
		return true
	case phase == EventUnknown && now.After(last.Add(r.Unknown)):
		return true
	}
	return false
}

// PurgeExpired removes every reservation record past retention, with its
// history, its attempts' pointers, their reconciliation marks and their
// attendees' index entries; it writes the missing index entries of the
// records it keeps. A record
// that changes while it is purged, as when another replica purges it first,
// is left to a later pass. A record that cannot be read, or whose event end
// cannot be read now, is kept; such failures are joined in the error, and
// the rest of the records are still purged. Event ends are read once per
// event per call.
func (s *Store) PurgeExpired(ctx context.Context, eventEnd EventEnd, r Retention) (int, error) {
	keys, err := s.listKeys(ctx, recordPrefix)
	if err != nil {
		return 0, err
	}
	type end struct {
		at    time.Time
		phase EventPhase
		err   error
	}
	ends := map[string]end{}
	purged := 0
	var errs []error
	for _, name := range keys {
		if err := ctx.Err(); err != nil {
			return purged, err
		}
		key := recordPrefix + name
		rec, rev, err := s.load(ctx, key)
		if err != nil {
			if ctx.Err() != nil {
				return purged, ctx.Err()
			}
			errs = append(errs, fmt.Errorf("read %s: %w", key, err))
			continue
		}
		if rec == nil {
			continue
		}
		rev, err = s.dropRegistrarEmails(ctx, key, rec, rev)
		if conflict(err) {
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("drop registrar addresses of %s: %w", key, err))
			continue
		}
		// A purge that stopped after removing the pointers leaves a record
		// that may since have changed and no longer expire.
		if err := s.restorePointers(ctx, key, attemptUIDs(rec)); err != nil {
			errs = append(errs, fmt.Errorf("restore pointers of %s: %w", key, err))
			continue
		}
		// Also indexes the attendees of attempts recorded before the index.
		if err := s.ensureAttendees(ctx, key, rec); err != nil {
			errs = append(errs, fmt.Errorf("index attendees of %s: %w", key, err))
		}
		if err := s.ensurePublishMarks(ctx, key, rec); err != nil {
			errs = append(errs, fmt.Errorf("mark publications of %s: %w", key, err))
		}
		if err := s.ensureEmailMarks(ctx, key, rec); err != nil {
			errs = append(errs, fmt.Errorf("mark confirmation emails of %s: %w", key, err))
		}
		e, ok := ends[rec.EventUID]
		if !ok {
			e.at, e.phase, e.err = eventEnd(ctx, rec.EventUID)
			ends[rec.EventUID] = e
		}
		if e.err != nil {
			errs = append(errs, fmt.Errorf("event end of %s: %w", key, e.err))
			continue
		}
		if !r.expired(rec, s.now().UTC(), e.at, e.phase) {
			continue
		}
		err = s.purgeRecord(ctx, key, rev, rec)
		if conflict(err) {
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("purge %s: %w", key, err))
			continue
		}
		purged++
	}
	if err := s.purgeOrphanPointers(ctx); err != nil {
		errs = append(errs, err)
	}
	if err := s.purgeOrphanAttendees(ctx); err != nil {
		errs = append(errs, err)
	}
	return purged, errors.Join(errs...)
}

// dropRegistrarEmails removes the addresses of registrar notices that will
// not be sent, and returns the record's revision: all of them while emails are
// off, else those of started attempts whose lease expired, which no one
// confirms. A claim of such a notice ends with its address, so a sender that
// has not sent yet does not. It is not a change for retention or
// reconciliation.
func (s *Store) dropRegistrarEmails(ctx context.Context, key string, rec *record, rev uint64) (uint64, error) {
	held := false
	now := s.now().UTC()
	for i := range rec.Attempts {
		a := &rec.Attempts[i]
		if a.RegistrarEmail == "" || s.emails && (a.State != StateStarted || a.leaseLive(now)) {
			continue
		}
		a.RegistrarEmail, held = "", true
		a.Progress.NoticeToken, a.Progress.NoticeExpires = "", time.Time{}
	}
	if !held {
		return rev, nil
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return rev, err
	}
	return s.kv.Update(ctx, key, data, rev)
}

// pointerGrace is how old a pointer must be before it can be removed as an
// orphan: a claim writes its pointer before saving the attempt in the record,
// and restorePointers writes one before checking the record.
const pointerGrace = time.Hour

func attemptUIDs(rec *record) []string {
	uids := make([]string, 0, len(rec.Attempts))
	for _, a := range rec.Attempts {
		uids = append(uids, a.UID)
	}
	return uids
}

// purgeOrphanPointers removes every pointer older than pointerGrace whose
// record does not hold its attempt: one left by a claim, purge or erasure
// that stopped partway, which no record leads to. Attempt UIDs are never
// reused, so a record that lacks an old pointer's attempt never gains it.
func (s *Store) purgeOrphanPointers(ctx context.Context) error {
	uids, err := s.listKeys(ctx, pointerPrefix)
	if err != nil {
		return fmt.Errorf("list pointers: %w", err)
	}
	now := s.now()
	live := map[string]map[string]bool{}
	var errs []error
	for _, uid := range uids {
		if err := ctx.Err(); err != nil {
			return err
		}
		entry, err := s.kv.Get(ctx, pointerPrefix+uid)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("read pointer: %w", err))
			continue
		}
		if now.Sub(entry.Created()) < pointerGrace {
			continue
		}
		key := string(entry.Value())
		l, ok := live[key]
		if !ok {
			if l, err = s.liveUIDs(ctx, key); err != nil {
				errs = append(errs, fmt.Errorf("read %s: %w", key, err))
				continue
			}
			live[key] = l
		}
		if l[uid] {
			continue
		}
		if err := s.forgetPointer(ctx, pointerPrefix+uid); err != nil {
			errs = append(errs, fmt.Errorf("remove orphan pointer: %w", err))
		}
	}
	return errors.Join(errs...)
}

// purgeRecord removes the record's pointers, then the record if it is still
// at rev, then its history, its pointers again, its reconciliation marks and
// its attendees' index entries. Pointers go first, so an
// interrupted purge leaves at worst a record without pointers, which the next
// run purges, never pointers without a record, which no run would find. If the
// record cannot be purged, the pointers of the attempts still in it are
// written back. A reconciliation mark left behind is dropped when it is next
// claimed. A claim made after the purge writes a new record, which dropMarker
// keeps.
func (s *Store) purgeRecord(ctx context.Context, key string, rev uint64, rec *record) error {
	if err := s.markUnpublish(ctx, key, rec.Attempts); err != nil {
		return err
	}
	uids := attemptUIDs(rec)
	for _, uid := range uids {
		if err := s.forgetPointer(ctx, pointerPrefix+uid); err != nil {
			return errors.Join(err, s.restorePointers(ctx, key, uids))
		}
	}
	if err := s.kv.Purge(ctx, key, jetstream.LastRevision(rev)); err != nil {
		if rerr := s.restorePointers(ctx, key, uids); rerr != nil {
			// Not a conflict to skip: the record stays, without pointers.
			return fmt.Errorf("restore pointers after purge failed (%v): %w", err, rerr)
		}
		return err
	}
	if err := s.dropMarker(ctx, key); err != nil {
		return err
	}
	for _, uid := range uids {
		// The pointers again: another replica whose purge of an older
		// revision failed may have written them back before this purge.
		// restorePointers writes a pointer before it checks the record, so a
		// pointer it writes after this removal is one it then removes itself.
		if err := s.forgetPointer(ctx, pointerPrefix+uid); err != nil {
			return err
		}
		if err := s.forgetPointer(ctx, reconcilePrefix+uid); err != nil {
			return err
		}
		if err := s.forgetPointer(ctx, publishPrefix+uid); err != nil {
			return err
		}
		// Whether or not emails are on: a mark left while they are off is
		// never claimed, and would outlive its record.
		if err := s.forgetPointer(ctx, emailPrefix+uid); err != nil {
			return err
		}
		if err := s.forgetPointer(ctx, noticePrefix+uid); err != nil {
			return err
		}
	}
	return s.forgetAttendees(ctx, key, rec)
}
