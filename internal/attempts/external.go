// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package attempts

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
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
// recorded now: an attendee already recorded returns its attempt, whose
// attendee index and publication are written again in case a failure left
// them out. An attendee whose newest attempt in the record is cancelled,
// reinstated in Cvent since, is recorded anew. It fails with
// ErrAttendeePending while an attempt on the same contact has yet to record
// its attendee, and with ErrReservationHeld while another attempt holds the
// reservation.
func (s *Store) RecordExternal(ctx context.Context, e External) (*Attempt, bool, error) {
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
		rec, rev, err := s.load(ctx, key)
		if err != nil {
			return nil, false, err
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
