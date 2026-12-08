// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package attempts

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
)

// OriginCvent marks an attempt recorded from a registration made in Cvent,
// not through this service (#13).
const OriginCvent = "cvent"

// ErrReservationHeld means another attempt of the person holds the
// reservation for the event, so a registration made in Cvent is not linked
// to them: they would hold two.
var ErrReservationHeld = errors.New("another registration holds the reservation")

// ErrAttendeePending means an attempt of the person on the same Cvent
// contact holds the reservation and has not recorded its attendee yet: the
// registration made in Cvent may be its own, which reconciliation settles.
var ErrAttendeePending = errors.New("an attempt on the contact has not recorded its attendee yet")

// ErrStaleRead means the attendee's record or index changed after Cvent was
// read for it: the link is not recorded, and the work is retried with fresh
// reads.
var ErrStaleRead = errors.New("the attendee changed since Cvent was read")

// ErrLinkedElsewhere means the attendee is linked to another person, whose
// link stands until reconciliation finds it no longer theirs.
var ErrLinkedElsewhere = errors.New("the attendee is linked to another person")

// Seen is the attendee's state here when Cvent was read for it, so a link
// made from those reads is refused if it has changed since.
type Seen struct {
	indexRev  uint64
	key       string
	recordRev uint64
}

// SeenAttendee records the attendee's index entry, and the revision of the
// record it points to, before Cvent is read for it.
func (s *Store) SeenAttendee(ctx context.Context, attendeeID string) (Seen, error) {
	entry, err := s.kv.Get(ctx, s.attendeeKey(attendeeID))
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return Seen{}, nil
	}
	if err != nil {
		return Seen{}, err
	}
	seen := Seen{indexRev: entry.Revision(), key: string(entry.Value())}
	seen.recordRev, err = s.revision(ctx, seen.key)
	return seen, err
}

// revision returns the key's revision, 0 when it does not exist.
func (s *Store) revision(ctx context.Context, key string) (uint64, error) {
	entry, err := s.kv.Get(ctx, key)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return entry.Revision(), nil
}

// unchanged fails with ErrStaleRead if the attendee's index entry, or the
// record it pointed to, changed since seen. It fails with
// ErrLinkedElsewhere while another person's record holds the attendee in a
// registration not cancelled.
func (s *Store) unchanged(ctx context.Context, attendeeID, key string, seen Seen) error {
	if rev, err := s.revision(ctx, s.attendeeKey(attendeeID)); err != nil {
		return err
	} else if rev != seen.indexRev {
		return ErrStaleRead
	}
	if seen.key == "" {
		return nil
	}
	if rev, err := s.revision(ctx, seen.key); err != nil {
		return err
	} else if rev != seen.recordRev {
		return ErrStaleRead
	}
	if seen.key == key {
		return nil
	}
	other, _, err := s.load(ctx, seen.key)
	if err != nil {
		return err
	}
	if a := recorded(other, attendeeID); a != nil && a.State != StateCancelled {
		return ErrLinkedElsewhere
	}
	return nil
}

// External is a registration made in Cvent whose contact carries the
// person's LFID.
type External struct {
	Principal          string
	EventUID           string
	AttendeeID         string
	ContactID          string
	AdmissionItemID    string
	ConfirmationNumber string
}

// RecordExternal links a registration made in Cvent to the person: it is
// recorded as a confirmed attempt of theirs for the event, so it holds the
// reservation, is published to the index for them, is compared with Cvent
// daily like any confirmed registration, and is exported, erased and purged
// with their other attempts. It returns the attempt and whether it was
// recorded now. It records nothing, failing with ErrStaleRead, when the
// attendee changed here since seen was taken, before Cvent was read, and
// with ErrLinkedElsewhere while it is linked to someone else. An attendee
// already recorded returns its attempt, whose
// attendee index and publication are written again in case a failure left
// them out. An attendee whose newest attempt in the record is cancelled,
// reinstated in Cvent since, is recorded anew. It fails with
// ErrAttendeePending while an attempt on the same contact has yet to record
// its attendee, and with ErrReservationHeld while another attempt holds the
// reservation.
func (s *Store) RecordExternal(ctx context.Context, e External, seen Seen) (*Attempt, bool, error) {
	switch {
	case strings.TrimSpace(e.Principal) == "", strings.TrimSpace(e.EventUID) == "":
		return nil, false, fmt.Errorf("%w: principal and event are required", ErrInvalidRequest)
	case e.AttendeeID == "", e.ConfirmationNumber == "":
		return nil, false, fmt.Errorf("%w: attendee and confirmation number are required", ErrInvalidRequest)
	}
	attendeeID := strings.ToLower(e.AttendeeID)
	key := s.recordKey(e.Principal, e.EventUID)
	uid := uuid.NewString()
	// The pointer is removed again unless the attempt was saved, or its save
	// failed in a way that may still have stored it.
	pointerWritten, keepPointer := false, false
	defer func() {
		if pointerWritten && !keepPointer {
			s.dropPointers(context.WithoutCancel(ctx), []string{uid})
		}
	}()
	for range casRetries {
		if err := s.unchanged(ctx, attendeeID, key, seen); err != nil {
			return nil, false, err
		}
		rec, rev, err := s.load(ctx, key)
		if err != nil {
			return nil, false, err
		}
		if seen.key == key && rev != seen.recordRev {
			return nil, false, ErrStaleRead
		}
		now := s.now().UTC()
		if rec == nil {
			sealed, err := s.p.seal(e.Principal, key)
			if err != nil {
				return nil, false, err
			}
			rec = &record{Version: recordVersion, EventUID: e.EventUID, Principal: sealed}
		}
		if a := recorded(rec, attendeeID); a != nil && a.State != StateCancelled {
			got, err := s.attempt(key, rec, a)
			if err != nil {
				return nil, false, err
			}
			s.indexAttendee(ctx, key, attendeeID)
			if err := s.ensurePublishMarks(ctx, key, rec); err != nil {
				return nil, false, err
			}
			return got, false, nil
		}
		if pendingOn(rec.Attempts, e.ContactID, now) {
			return nil, false, ErrAttendeePending
		}
		if holdsAny(rec.Attempts, now) {
			return nil, false, ErrReservationHeld
		}
		confirmation, err := s.p.seal(e.ConfirmationNumber, key+"/"+uid)
		if err != nil {
			return nil, false, err
		}
		if !pointerWritten {
			if _, err := s.kv.Create(ctx, pointerPrefix+uid, []byte(key)); err != nil {
				return nil, false, err
			}
			pointerWritten = true
		}
		rec.Attempts = append(rec.Attempts, stored{
			UID:                uid,
			State:              StateConfirmed,
			Origin:             OriginCvent,
			AdmissionItemID:    e.AdmissionItemID,
			ContactID:          e.ContactID,
			AttendeeID:         attendeeID,
			ConfirmationNumber: confirmation,
			CreatedAt:          now,
			UpdatedAt:          now,
			ChangedAt:          now,
		})
		dropped, err := s.prune(ctx, key, rec)
		if err != nil {
			return nil, false, err
		}
		if err := s.save(ctx, key, rec, rev); conflict(err) {
			if seen.key == key {
				// The record changed since Cvent was read.
				return nil, false, ErrStaleRead
			}
			continue
		} else if err != nil {
			keepPointer = true
			return nil, false, err
		}
		keepPointer = true
		if err := s.restorePointers(ctx, key, []string{uid}); err != nil {
			return nil, false, err
		}
		s.dropPointers(ctx, dropped)
		s.indexAttendee(ctx, key, attendeeID)
		// A lost mark is written again by the retention scan.
		_, _ = s.kv.Put(ctx, publishPrefix+uid, []byte(key))
		a, err := s.attempt(key, rec, &rec.Attempts[len(rec.Attempts)-1])
		return a, true, err
	}
	return nil, false, ErrContention
}

// pendingOn reports whether an attempt on the contact holds the reservation
// without having recorded its attendee.
func pendingOn(attempts []stored, contactID string, now time.Time) bool {
	for i := range attempts {
		a := &attempts[i]
		if a.holds(now) && a.AttendeeID == "" && contactID != "" && strings.EqualFold(a.ContactID, contactID) {
			return true
		}
	}
	return false
}

// holdsAny reports whether any of the attempts holds the reservation.
func holdsAny(attempts []stored, now time.Time) bool {
	for i := range attempts {
		if attempts[i].holds(now) {
			return true
		}
	}
	return false
}

// Unlink removes a registration made in Cvent from the person it was linked
// to, when its contact no longer carries their LFID or is gone (#13): it was
// never theirs, so nothing of it is kept for them: neither the attempt nor
// any earlier one made in Cvent for the same attendee, such as one cancelled
// before a reinstatement. Their documents and access are deleted from the
// index when a publication was sent, their pointers, marks and the
// attendee's index entry are removed, and the attendee can be linked to the
// person now on the contact. An attempt not made in Cvent fails with
// ErrInvalidTransition. Within a reconciliation pass it needs the pass's
// lease.
func (s *Store) Unlink(ctx context.Context, uid string) error {
	key, err := s.pointer(ctx, uid)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	for range casRetries {
		rec, rev, err := s.load(ctx, key)
		if err != nil {
			return err
		}
		i := -1
		if rec != nil {
			i = slices.IndexFunc(rec.Attempts, func(a stored) bool { return a.UID == uid })
		}
		if i < 0 {
			return nil
		}
		removed := rec.Attempts[i]
		if removed.Origin != OriginCvent {
			return fmt.Errorf("%w: only a registration made in Cvent is unlinked", ErrInvalidTransition)
		}
		if err := checkPass(ctx, &removed, s.now()); err != nil {
			return err
		}
		var gone []stored
		rec.Attempts = slices.DeleteFunc(rec.Attempts, func(a stored) bool {
			if a.Origin == OriginCvent && strings.EqualFold(a.AttendeeID, removed.AttendeeID) {
				gone = append(gone, a)
				return true
			}
			return false
		})
		if err := s.markUnpublish(ctx, key, gone); err != nil {
			return err
		}
		if err := s.save(ctx, key, rec, rev); conflict(err) {
			continue
		} else if err != nil {
			return err
		}
		for _, a := range gone {
			s.dropPointers(ctx, []string{a.UID})
			_ = s.forgetPointer(ctx, reconcilePrefix+a.UID)
			_ = s.forgetPointer(ctx, publishPrefix+a.UID)
		}
		k := s.attendeeKey(removed.AttendeeID)
		if entry, err := s.kv.Get(ctx, k); err == nil && string(entry.Value()) == key {
			_ = s.forgetRevision(ctx, k, entry.Revision())
		}
		return nil
	}
	return ErrContention
}
