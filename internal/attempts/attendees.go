// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package attempts

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/nats-io/nats.go/jetstream"
)

// The attendee index finds an attempt from its Cvent attendee ID, which is
// all a Cvent webhook names (#11). attendees.<hash> holds the key of the
// record whose attempt recorded the attendee. The hash is keyed, like the
// record key, so the bucket does not list attendee IDs.
//
// The index is only a hint: a lookup reads the record and returns nothing
// unless an attempt in it still records the attendee. It is written once an
// attempt records its attendee, written again by the retention scan if that
// failed, and removed with the record by a purge or an erasure; an entry left
// by an interrupted removal is swept as an orphan.
const (
	attendeePrefix = "attendees."
	attendeeDomain = "attendee/v1"
)

// attendeeKey returns the index key of a Cvent attendee ID. Cvent IDs are
// UUIDs, which it writes in either case.
func (s *Store) attendeeKey(attendeeID string) string {
	return attendeePrefix + s.p.hash(attendeeDomain, strings.ToLower(attendeeID))
}

// ByAttendee returns the newest attempt that recorded the Cvent attendee, or
// ErrNotFound when none did.
func (s *Store) ByAttendee(ctx context.Context, attendeeID string) (*Attempt, error) {
	entry, err := s.kv.Get(ctx, s.attendeeKey(attendeeID))
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	key := string(entry.Value())
	rec, _, err := s.load(ctx, key)
	if err != nil {
		return nil, err
	}
	if a := recorded(rec, attendeeID); a != nil {
		return s.attempt(key, rec, a)
	}
	return nil, ErrNotFound
}

// recorded returns the newest attempt of the record that recorded the
// attendee, or nil. A record lists its attempts oldest first. An empty
// attendee ID is never indexed, so it is never looked up.
func recorded(rec *record, attendeeID string) *stored {
	if rec == nil {
		return nil
	}
	for i := len(rec.Attempts) - 1; i >= 0; i-- {
		if a := &rec.Attempts[i]; strings.EqualFold(a.AttendeeID, attendeeID) {
			return a
		}
	}
	return nil
}

// indexAttendee points the attendee's entry at the record, after an attempt
// in it recorded the attendee. An erasure or purge may have removed the
// record since, so the entry is removed again unless the record still holds
// the attendee. Failures are left to the retention scan, which writes missing
// entries.
func (s *Store) indexAttendee(ctx context.Context, key, attendeeID string) {
	k := s.attendeeKey(attendeeID)
	rev, err := s.kv.Put(ctx, k, []byte(key))
	if err != nil {
		return
	}
	_ = s.recheckAttendee(ctx, k, rev, key, attendeeID)
}

// recheckAttendee removes the entry written at rev unless the record still
// holds the attendee: an erasure or purge may have removed the record, and
// swept its entries, since the record was read.
func (s *Store) recheckAttendee(ctx context.Context, k string, rev uint64, key, attendeeID string) error {
	rec, _, err := s.load(ctx, key)
	if err != nil {
		return err
	}
	if recorded(rec, attendeeID) == nil {
		return s.forgetRevision(ctx, k, rev)
	}
	return nil
}

// forgetRevision removes an index entry up to the revision read, without
// leaving a marker. A newer write, made after that read, is kept.
func (s *Store) forgetRevision(ctx context.Context, k string, rev uint64) error {
	return s.stream.Purge(ctx, jetstream.WithPurgeSubject(s.subjects+k), jetstream.WithPurgeSequence(rev+1))
}

// ensureAttendees writes the missing index entries of the record's attempts,
// such as those of attempts recorded before the index existed. An entry that
// exists is left as it is. rec may be stale, so each entry written is
// checked against the record as it now is.
func (s *Store) ensureAttendees(ctx context.Context, key string, rec *record) error {
	for _, a := range rec.Attempts {
		if a.AttendeeID == "" {
			continue
		}
		k := s.attendeeKey(a.AttendeeID)
		rev, err := s.kv.Create(ctx, k, []byte(key))
		if errors.Is(err, jetstream.ErrKeyExists) {
			continue
		}
		if err != nil {
			return err
		}
		if err := s.recheckAttendee(ctx, k, rev, key, a.AttendeeID); err != nil {
			return err
		}
	}
	return nil
}

// forgetAttendees removes the index entries of the purged record's attempts
// that still point at it, unless a record claimed since at the same key
// holds the attendee.
func (s *Store) forgetAttendees(ctx context.Context, key string, rec *record) error {
	held, err := s.heldAttendees(ctx, key)
	if err != nil {
		return err
	}
	for _, a := range rec.Attempts {
		if a.AttendeeID == "" {
			continue
		}
		k := s.attendeeKey(a.AttendeeID)
		if held[k] {
			continue
		}
		entry, err := s.kv.Get(ctx, k)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if string(entry.Value()) != key {
			continue
		}
		if err := s.forgetRevision(ctx, k, entry.Revision()); err != nil {
			return err
		}
	}
	return nil
}

// purgeAttendees removes every index entry pointing at the record key whose
// attendee the record no longer holds. Entries name no person directly, so
// they are only found by scanning; erasure is rare, and a retried erasure no
// longer has the record that would name them.
func (s *Store) purgeAttendees(ctx context.Context, key string) error {
	return s.sweepAttendees(ctx, func(entry jetstream.KeyValueEntry) bool { return string(entry.Value()) == key })
}

// purgeOrphanAttendees removes every index entry older than pointerGrace
// whose record does not hold its attendee: one left by a purge or erasure
// that stopped partway.
func (s *Store) purgeOrphanAttendees(ctx context.Context) error {
	now := s.now()
	return s.sweepAttendees(ctx, func(entry jetstream.KeyValueEntry) bool {
		return now.Sub(entry.Created()) >= pointerGrace
	})
}

// sweepAttendees removes the selected index entries whose record does not
// hold their attendee. The hash cannot be reversed, so an entry is matched
// against the hashes of the attendee IDs its record holds.
func (s *Store) sweepAttendees(ctx context.Context, selected func(jetstream.KeyValueEntry) bool) error {
	keys, err := s.listKeys(ctx, attendeePrefix)
	if err != nil {
		return fmt.Errorf("list attendee index: %w", err)
	}
	held := map[string]map[string]bool{}
	var errs []error
	for _, name := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		k := attendeePrefix + name
		entry, err := s.kv.Get(ctx, k)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("read attendee index: %w", err))
			continue
		}
		if !selected(entry) {
			continue
		}
		key := string(entry.Value())
		h, ok := held[key]
		if !ok {
			if h, err = s.heldAttendees(ctx, key); err != nil {
				errs = append(errs, fmt.Errorf("read %s: %w", key, err))
				continue
			}
			held[key] = h
		}
		if !h[k] {
			// A record recreated since the cached read may hold it now.
			if h, err = s.heldAttendees(ctx, key); err != nil {
				errs = append(errs, fmt.Errorf("read %s: %w", key, err))
				continue
			}
			held[key] = h
		}
		if h[k] {
			continue
		}
		if err := s.forgetRevision(ctx, k, entry.Revision()); err != nil {
			errs = append(errs, fmt.Errorf("remove attendee index entry: %w", err))
		}
	}
	return errors.Join(errs...)
}

// heldAttendees returns the index keys of the attendees the record's
// attempts hold, if there is a record.
func (s *Store) heldAttendees(ctx context.Context, key string) (map[string]bool, error) {
	rec, _, err := s.load(ctx, key)
	if err != nil || rec == nil {
		return nil, err
	}
	held := map[string]bool{}
	for _, a := range rec.Attempts {
		if a.AttendeeID != "" {
			held[s.attendeeKey(a.AttendeeID)] = true
		}
	}
	return held, nil
}
