// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package attempts

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
)

// Store keeps attempts in a NATS KV bucket.
//
// Each person and event has one reservation record holding all their
// attempts. Every claim and state change is a compare-and-set of that one
// record, so the reservation, idempotency keys and attempt state always change
// together and a crash can never leave a partial claim.
//
// A second key per attempt, registrations.<uid>, points to the record so an
// attempt can be read by its UID. It is written before the claim that adds the
// attempt. If the process dies in between, the pointer names an attempt the
// record does not have, and reads treat it as not found; it never grants or
// blocks anything.
//
// The reservation only covers writes made through this service. Cvent itself
// and other integrations can still register the same person independently.
type Store struct {
	kv jetstream.KeyValue
	// stream is the bucket's stream, used to remove deleted keys entirely:
	// a KV delete or purge leaves a marker message behind forever.
	stream   jetstream.Stream
	subjects string
	p        *protector
	now      func() time.Time
	lease    time.Duration
	// emails marks confirmed registrations made here for their
	// confirmation email (#17).
	emails bool
}

const (
	// DefaultLease is how long a started attempt holds the reservation before
	// it must have marked creating_in_cvent.
	DefaultLease = 2 * time.Minute
	// maxAttempts bounds one record. Beyond it, the oldest released attempts
	// are dropped; their idempotency keys are then forgotten.
	maxAttempts = 20
	// casRetries bounds retries after a concurrent update of the record.
	casRetries = 16
	// maxIdempotencyKeyLength bounds the caller-generated key.
	maxIdempotencyKeyLength = 255

	recordVersion = 1
	recordPrefix  = "reservations."
	pointerPrefix = "registrations."
	// Hash domains keep the keyed hashes of different inputs apart.
	reservationDomain = "reservation/v1"
	idempotencyDomain = "idempotency/v1"
	fingerprintDomain = "fingerprint/v1"
	registrarDomain   = "registrar/v1"
)

// Open binds the store to an existing bucket, provisioned by the Helm chart.
func Open(ctx context.Context, js jetstream.JetStream, bucket string, key []byte, opts ...Option) (*Store, error) {
	kv, err := js.KeyValue(ctx, bucket)
	if err != nil {
		return nil, fmt.Errorf("registration state bucket %q: %w", bucket, err)
	}
	stream, err := js.Stream(ctx, "KV_"+bucket)
	if err != nil {
		return nil, fmt.Errorf("registration state bucket %q stream: %w", bucket, err)
	}
	return New(kv, stream, key, opts...)
}

// Option configures a Store.
type Option func(*Store)

// WithClock makes the store read the time from now instead of time.Now.
func WithClock(now func() time.Time) Option {
	return func(s *Store) { s.now = now }
}

// New returns a store on the given bucket and its stream.
func New(kv jetstream.KeyValue, stream jetstream.Stream, key []byte, opts ...Option) (*Store, error) {
	// A TTL counts from each key's last write, so attempt pointers would
	// expire while their records live on. PurgeExpired applies retention.
	if info := stream.CachedInfo(); info != nil && info.Config.MaxAge > 0 {
		return nil, fmt.Errorf("registration state bucket %q has a TTL; it must have none", kv.Bucket())
	}
	p, err := newProtector(key)
	if err != nil {
		return nil, err
	}
	s := &Store{
		kv: kv, stream: stream, subjects: "$KV." + kv.Bucket() + ".",
		p: p, now: time.Now, lease: DefaultLease,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s, nil
}

// record is the stored reservation of one person for one event.
type record struct {
	Version  int    `json:"v"`
	EventUID string `json:"event_uid"`
	// Principal is sealed.
	Principal string   `json:"principal"`
	Attempts  []stored `json:"attempts"`
}

// stored is an attempt as stored.
type stored struct {
	UID                string `json:"uid"`
	KeyHash            string `json:"key_hash"`
	Fingerprint        string `json:"fingerprint"`
	State              State  `json:"state"`
	ErrorCode          string `json:"error_code,omitempty"`
	RegistrationTypeID string `json:"registration_type_id"`
	AdmissionItemID    string `json:"admission_item_id"`
	// Origin is OriginCvent for a registration made in Cvent, empty for one
	// made through this service.
	Origin     string `json:"origin,omitempty"`
	ContactID  string `json:"contact_id,omitempty"`
	AttendeeID string `json:"attendee_id,omitempty"`
	// ReferenceID is the attribution sent with the attendee create, which
	// identifies its attendee when the create's outcome is unknown. It can
	// hold ad click IDs, so it is sealed.
	ReferenceID string `json:"reference_id,omitempty"`
	// RegisteredByHash is a keyed hash of who registered the person, when
	// someone else did. It only scopes that registrar's status read; their
	// identity is not kept.
	RegisteredByHash string `json:"registered_by_hash,omitempty"`
	// RegistrarEmail is sealed: where the registrar's notice goes. It is kept
	// only while that notice can still be sent (#161).
	RegistrarEmail string `json:"registrar_email,omitempty"`
	// ConfirmationNumber is sealed.
	ConfirmationNumber string    `json:"confirmation_number,omitempty"`
	LeaseToken         string    `json:"lease_token,omitempty"`
	LeaseExpires       time.Time `json:"lease_expires,omitzero"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
	// ChangedAt is when the attempt last changed in more than reconciliation
	// and publishing bookkeeping (Progress), which UpdatedAt also counts.
	// Retention counts from it. Zero in records saved before it was added,
	// which count from UpdatedAt.
	ChangedAt time.Time `json:"changed_at,omitzero"`
	// ReacceptAttendeeID is the person's cancelled Cvent attendee the
	// attempt registers again rather than creating one (MarkReaccepting).
	ReacceptAttendeeID string `json:"reaccept_attendee_id,omitempty"`
	// DiscountCode is sealed, and dropped once the attempt is confirmed.
	DiscountCode string   `json:"discount_code,omitempty"`
	Progress     Progress `json:"progress,omitzero"`
}

// changed returns when the attempt last changed in more than bookkeeping.
func (a *stored) changed() time.Time {
	if a.ChangedAt.IsZero() {
		return a.UpdatedAt
	}
	return a.ChangedAt
}

// substantive reports whether a change turned before into after in more
// than bookkeeping.
func substantive(before, after stored) bool {
	before.Progress, after.Progress = Progress{}, Progress{}
	// The notice's address is bookkeeping too: clearing it must not restart
	// retention.
	before.RegistrarEmail, after.RegistrarEmail = "", ""
	return before != after
}

func (a *stored) leaseLive(now time.Time) bool {
	return a.State == StateStarted && now.Before(a.LeaseExpires)
}

// holds reports whether the attempt currently blocks a new one.
func (a *stored) holds(now time.Time) bool {
	if a.State == StateStarted {
		return a.leaseLive(now)
	}
	return a.State.holdsReservation()
}

func validate(req Request) error {
	switch {
	case strings.TrimSpace(req.Principal) == "", strings.TrimSpace(req.EventUID) == "":
		return fmt.Errorf("%w: principal and event are required", ErrInvalidRequest)
	case req.IdempotencyKey == "" || len(req.IdempotencyKey) > maxIdempotencyKeyLength ||
		strings.ContainsFunc(req.IdempotencyKey, func(r rune) bool { return !unicode.IsPrint(r) || unicode.IsSpace(r) }):
		return fmt.Errorf("%w: idempotency key must be 1-%d printable characters without spaces",
			ErrInvalidRequest, maxIdempotencyKeyLength)
	case req.RegistrationTypeID == "" || req.AdmissionItemID == "" || req.FormRevision == "":
		return fmt.Errorf("%w: ticket and form revision are required", ErrInvalidRequest)
	}
	return nil
}

func (s *Store) recordKey(principal, eventUID string) string {
	return recordPrefix + s.p.hash(reservationDomain, principal, eventUID)
}

func (s *Store) keyHash(req Request) string {
	parts := []string{req.Principal, req.EventUID, req.IdempotencyKey}
	if req.RegisteredBy != "" {
		// Another caller's same key is not a replay of theirs. Appended only
		// when set, so earlier attempts keep their hash.
		parts = append(parts, req.RegisteredBy)
	}
	return s.p.hash(idempotencyDomain, parts...)
}

// registrarHash is per attempt, so attempts made by one registrar cannot be
// linked to each other.
func (s *Store) registrarHash(uid, principal string) string {
	return s.p.hash(registrarDomain, uid, principal)
}

// IsRegistrar reports whether the principal is the one who registered the
// person of this attempt.
func (s *Store) IsRegistrar(a *Attempt, principal string) bool {
	return principal != "" && a.RegisteredByHash != "" &&
		hmac.Equal([]byte(a.RegisteredByHash), []byte(s.registrarHash(a.UID, principal)))
}

// fingerprint covers the non-sensitive fields a replay must repeat. Answers
// are deliberately not part of it: a hash of answers could confirm guesses
// about them, so a replay with different answers cannot be detected.
func (s *Store) fingerprint(req Request) string {
	parts := []string{strings.ToLower(req.RegistrationTypeID), strings.ToLower(req.AdmissionItemID),
		req.FormRevision, req.ReferenceID}
	if req.DiscountCode != "" {
		// Only when there is one, so attempts recorded before codes existed
		// keep their fingerprint.
		parts = append(parts, "discount", req.DiscountCode)
	}
	return s.p.hash(fingerprintDomain, parts...)
}

// Lookup returns the attempt made with this idempotency key, without
// changing anything. It needs no Cvent data, so a replay is answered even
// when Cvent is down or the form has changed since. It fails with ErrNotFound
// for an unused key and ErrIdempotencyConflict for a reused one.
func (s *Store) Lookup(ctx context.Context, req Request) (*Attempt, error) {
	if err := validate(req); err != nil {
		return nil, err
	}
	key := s.recordKey(req.Principal, req.EventUID)
	rec, _, err := s.load(ctx, key)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return nil, ErrNotFound
	}
	a, err := s.byKey(rec, req)
	if err != nil {
		return nil, err
	}
	if a == nil {
		return nil, ErrNotFound
	}
	return s.attempt(key, rec, a)
}

// Claim atomically claims the person's reservation for the event with a new
// started attempt, before any Cvent write. A replay of the idempotency key
// returns the earlier attempt with New false. When another attempt holds the
// reservation it fails with *BusyError; a started attempt whose lease expired
// is closed as rejected (abandoned_before_create) and superseded.
func (s *Store) Claim(ctx context.Context, req Request) (*Claim, error) {
	if err := validate(req); err != nil {
		return nil, err
	}
	key := s.recordKey(req.Principal, req.EventUID)
	uid := uuid.NewString()
	// The pointer is removed again unless the claim was saved, or its save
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
			return nil, err
		}
		now := s.now().UTC()
		if rec == nil {
			sealed, err := s.p.seal(req.Principal, key)
			if err != nil {
				return nil, err
			}
			rec = &record{Version: recordVersion, EventUID: req.EventUID, Principal: sealed}
		}
		closed := closeAbandoned(rec, now)
		if prior, err := s.byKey(rec, req); err != nil {
			return nil, err
		} else if prior != nil {
			// A replay of an attempt whose lease expired before any write
			// gets it closed, not a started attempt that will never move.
			if closed {
				if err := s.save(ctx, key, rec, rev); conflict(err) {
					continue
				} else if err != nil {
					return nil, err
				}
			}
			a, err := s.attempt(key, rec, prior)
			if err != nil {
				return nil, err
			}
			return &Claim{Attempt: a}, nil
		}
		for i := range rec.Attempts {
			if a := &rec.Attempts[i]; a.holds(now) {
				busy, err := s.attempt(key, rec, a)
				if err != nil {
					return nil, err
				}
				return nil, &BusyError{Attempt: busy}
			}
		}
		reference, err := s.p.seal(req.ReferenceID, key+"/"+uid+"/reference")
		if err != nil {
			return nil, err
		}
		if !pointerWritten {
			if _, err := s.kv.Create(ctx, pointerPrefix+uid, []byte(key)); err != nil {
				return nil, err
			}
			pointerWritten = true
		}
		discount, err := s.p.seal(req.DiscountSend, key+"/"+uid+"/discount")
		if err != nil {
			return nil, err
		}
		var registeredByHash string
		var registrarEmail string
		if req.RegisteredBy != "" {
			registeredByHash = s.registrarHash(uid, req.RegisteredBy)
			// Kept only for a notice this store would send.
			if s.emails {
				if registrarEmail, err = s.p.seal(req.RegistrarEmail, registrarEmailAAD(key, uid)); err != nil {
					return nil, err
				}
			}
		}
		var progress Progress
		if req.DiscountSend != "" {
			progress.Discount.Step = DiscountPlanned
			progress.Discount.PriceMinor, progress.Discount.Currency = req.DiscountPriceMinor, req.DiscountCurrency
		}
		token := uuid.NewString()
		rec.Attempts = append(rec.Attempts, stored{
			DiscountCode:       discount,
			RegisteredByHash:   registeredByHash,
			RegistrarEmail:     registrarEmail,
			Progress:           progress,
			UID:                uid,
			KeyHash:            s.keyHash(req),
			Fingerprint:        s.fingerprint(req),
			State:              StateStarted,
			RegistrationTypeID: req.RegistrationTypeID,
			AdmissionItemID:    req.AdmissionItemID,
			ReferenceID:        reference,
			LeaseToken:         token,
			LeaseExpires:       now.Add(s.lease),
			CreatedAt:          now,
			UpdatedAt:          now,
			ChangedAt:          now,
		})
		dropped, err := s.prune(ctx, key, rec)
		if err != nil {
			return nil, err
		}
		if err := s.save(ctx, key, rec, rev); conflict(err) {
			// Definitely not saved: another update won the race.
			continue
		} else if err != nil {
			keepPointer = true
			return nil, err
		}
		keepPointer = true
		// An erase that found no record may have removed the pointer as an
		// orphan before this save; it is written again if so (see Erase).
		if err := s.restorePointers(ctx, key, []string{uid}); err != nil {
			return nil, err
		}
		s.dropPointers(ctx, dropped)
		a, err := s.attempt(key, rec, &rec.Attempts[len(rec.Attempts)-1])
		if err != nil {
			return nil, err
		}
		return &Claim{Attempt: a, New: true, LeaseToken: token}, nil
	}
	return nil, ErrContention
}

// Get returns an attempt by UID. Callers check the principal before showing
// it to anyone.
func (s *Store) Get(ctx context.Context, uid string) (*Attempt, error) {
	key, err := s.pointer(ctx, uid)
	if err != nil {
		return nil, err
	}
	rec, _, err := s.load(ctx, key)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return nil, ErrNotFound
	}
	i := slices.IndexFunc(rec.Attempts, func(a stored) bool { return a.UID == uid })
	if i < 0 {
		return nil, ErrNotFound
	}
	return s.attempt(key, rec, &rec.Attempts[i])
}

// RecordContact records the Cvent contact of a started attempt, before the
// attendee write. It needs the claimant's live lease.
func (s *Store) RecordContact(ctx context.Context, uid, leaseToken, contactID string) (*Attempt, error) {
	if contactID == "" {
		return nil, fmt.Errorf("%w: contact ID is required", ErrInvalidRequest)
	}
	return s.update(ctx, uid, func(a *stored, now time.Time) error {
		if err := checkLease(a, leaseToken, now); err != nil {
			return err
		}
		a.ContactID = contactID
		return nil
	})
}

// MarkCreating records that the attendee POST is about to be sent. The caller
// sends it only if this succeeds: it needs the claimant's live lease, so a
// request whose lease expired, and was possibly superseded, cannot write.
// From here on the reservation is kept until the outcome is known.
func (s *Store) MarkCreating(ctx context.Context, uid, leaseToken string) (*Attempt, error) {
	return s.update(ctx, uid, func(a *stored, now time.Time) error {
		if err := checkLease(a, leaseToken, now); err != nil {
			return err
		}
		a.State, a.LeaseToken, a.LeaseExpires = StateCreatingInCvent, "", time.Time{}
		return nil
	})
}

// MarkAwaiting records the attendee ID Cvent returned, or that reconciliation
// found, pending read-back.
func (s *Store) MarkAwaiting(ctx context.Context, uid, attendeeID string) (*Attempt, error) {
	if attendeeID == "" {
		return nil, fmt.Errorf("%w: attendee ID is required", ErrInvalidRequest)
	}
	return s.move(ctx, uid, StateAwaitingConfirmation, "", func(a *stored) error {
		if a.AttendeeID != "" && a.AttendeeID != attendeeID {
			return fmt.Errorf("%w: attendee ID differs from the recorded one", ErrInvalidTransition)
		}
		a.AttendeeID = attendeeID
		return nil
	})
}

// MarkReaccepting is MarkCreating for an attempt that registers the person's
// cancelled Cvent attendee again instead of creating one. The attendee is
// recorded before it is written, so reconciliation reads it back even if the
// outcome is never recorded; it becomes the attempt's attendee only with
// MarkAwaiting, so a refused write can still be rejected.
func (s *Store) MarkReaccepting(ctx context.Context, uid, leaseToken, attendeeID string) (*Attempt, error) {
	if attendeeID == "" {
		return nil, fmt.Errorf("%w: attendee ID is required", ErrInvalidRequest)
	}
	return s.update(ctx, uid, func(a *stored, now time.Time) error {
		if err := checkLease(a, leaseToken, now); err != nil {
			return err
		}
		a.State, a.LeaseToken, a.LeaseExpires = StateCreatingInCvent, "", time.Time{}
		a.ReacceptAttendeeID = attendeeID
		return nil
	})
}

// Confirm records a registration verified in Cvent, with its confirmation
// number, which is stored encrypted.
func (s *Store) Confirm(ctx context.Context, uid, confirmationNumber string) (*Attempt, error) {
	if confirmationNumber == "" {
		return nil, fmt.Errorf("%w: confirmation number is required", ErrInvalidRequest)
	}
	var key string
	return s.updateWithKey(ctx, uid, &key, func(a *stored, now time.Time) error {
		if a.State == StateConfirmed {
			return nil
		}
		if !allowed(a.State, StateConfirmed) {
			return fmt.Errorf("%w: %s to %s", ErrInvalidTransition, a.State, StateConfirmed)
		}
		if a.AttendeeID == "" {
			return fmt.Errorf("%w: no attendee ID recorded", ErrInvalidTransition)
		}
		sealed, err := s.p.seal(confirmationNumber, key+"/"+a.UID)
		if err != nil {
			return err
		}
		a.State, a.ErrorCode, a.ConfirmationNumber = StateConfirmed, "", sealed
		// The code is no longer needed to finish anything.
		a.DiscountCode = ""
		// Only a registration made here is confirmed here: one made in
		// Cvent is recorded confirmed, and owes no email. One confirmed
		// while emails are off owes none either, so turning them on does
		// not email registrations made before.
		if s.emails {
			a.Progress.EmailDueSince = now
		} else {
			a.RegistrarEmail = ""
		}
		return nil
	})
}

// Reject records that no attendee was created, with a safe error code. It
// releases the reservation, so it is refused once an attendee is recorded.
func (s *Store) Reject(ctx context.Context, uid, code string) (*Attempt, error) {
	return s.move(ctx, uid, StateRejected, code, func(a *stored) error {
		// An attendee that exists in Cvent keeps the reservation until its
		// cancellation is confirmed.
		if a.AttendeeID != "" {
			return fmt.Errorf("%w: an attendee is recorded", ErrInvalidTransition)
		}
		return nil
	})
}

// MarkOutcomeUnknown records that Cvent may have created the attendee. The
// reservation is kept until reconciliation establishes the outcome.
func (s *Store) MarkOutcomeUnknown(ctx context.Context, uid, code string) (*Attempt, error) {
	return s.move(ctx, uid, StateOutcomeUnknown, code, nil)
}

// MarkNeedsAttention records that automated recovery could not establish a
// safe result. The reservation is kept for an operator.
func (s *Store) MarkNeedsAttention(ctx context.Context, uid, code string) (*Attempt, error) {
	return s.move(ctx, uid, StateFailedNeedsAttention, code, nil)
}

// MarkCancelled records a confirmed Cvent cancellation. It releases the
// reservation and forgets the confirmation number, which admits no one now.
func (s *Store) MarkCancelled(ctx context.Context, uid string) (*Attempt, error) {
	return s.move(ctx, uid, StateCancelled, "", func(a *stored) error {
		a.ConfirmationNumber = ""
		return nil
	})
}

// RecordReconciliation counts one reconciliation pass over the attempt.
func (s *Store) RecordReconciliation(ctx context.Context, uid string) (*Attempt, error) {
	return s.update(ctx, uid, func(a *stored, now time.Time) error {
		a.Progress.ReconcileCount++
		a.Progress.LastReconciledAt = now
		return nil
	})
}

// Export returns every stored attempt of one person for one event, with
// identity decrypted, for a data subject access request. It returns none
// when nothing is stored. Records are keyed by person and event, so a request
// covering several events is answered per event.
func (s *Store) Export(ctx context.Context, principal, eventUID string) ([]*Attempt, error) {
	if strings.TrimSpace(principal) == "" || strings.TrimSpace(eventUID) == "" {
		return nil, fmt.Errorf("%w: principal and event are required", ErrInvalidRequest)
	}
	key := s.recordKey(principal, eventUID)
	rec, _, err := s.load(ctx, key)
	if err != nil || rec == nil {
		return nil, err
	}
	out := make([]*Attempt, 0, len(rec.Attempts))
	for i := range rec.Attempts {
		a, err := s.attempt(key, rec, &rec.Attempts[i])
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

// Erase removes everything stored about one person for one event: the
// reservation record, with its history, every pointer to it, including
// ones left by an interrupted claim, and its attendees' index entries. Erasing releases the reservation, so it
// fails with *BusyError while an attempt still holds it; an attendee that may
// exist in Cvent is cancelled (MarkCancelled) or rejected first. Erasing
// nothing succeeds, and an interrupted erase is completed by calling it again.
// It also fails with ErrContactCreateUnresolved while the person has a contact
// create whose outcome is unknown (see EraseContactCreate).
//
// A claim may create a new record while an erase runs. Erase removes only
// pointers whose attempt is not in the record, then writes back the pointers
// of the record's attempts; Claim writes its pointer again after saving. One
// of the two always sees the other, so a new attempt keeps its pointer. If an
// erase is interrupted between removing such a pointer and writing it back,
// the attempt may already hold the reservation; a retry that fails with
// *BusyError still writes back the pointers of the record's attempts.
func (s *Store) Erase(ctx context.Context, principal, eventUID string) error {
	if strings.TrimSpace(principal) == "" || strings.TrimSpace(eventUID) == "" {
		return fmt.Errorf("%w: principal and event are required", ErrInvalidRequest)
	}
	if pending, err := s.ExportContactCreate(ctx, principal); err != nil {
		return err
	} else if pending != nil {
		return ErrContactCreateUnresolved
	}
	key := s.recordKey(principal, eventUID)
	erased := false
	for range casRetries {
		rec, rev, err := s.load(ctx, key)
		if err != nil {
			return err
		}
		if rec == nil {
			erased = true
			break
		}
		now := s.now().UTC()
		for i := range rec.Attempts {
			if a := &rec.Attempts[i]; a.holds(now) {
				busy, err := s.attempt(key, rec, a)
				if err != nil {
					return err
				}
				uids := make([]string, 0, len(rec.Attempts))
				for _, a := range rec.Attempts {
					uids = append(uids, a.UID)
				}
				if err := s.restorePointers(ctx, key, uids); err != nil {
					return err
				}
				return &BusyError{Attempt: busy}
			}
		}
		if err := s.markUnpublish(ctx, key, rec.Attempts); err != nil {
			return err
		}
		if err := s.kv.Purge(ctx, key, jetstream.LastRevision(rev)); conflict(err) {
			// A concurrent claim or update: check the reservation again.
			continue
		} else if err != nil {
			return err
		}
		erased = true
		break
	}
	if !erased {
		return ErrContention
	}
	// Also on a retry after an interrupted erase.
	if err := s.dropMarker(ctx, key); err != nil {
		return err
	}
	if err := s.purgePointers(ctx, key); err != nil {
		return err
	}
	if err := s.purgeAttendees(ctx, key); err != nil {
		return err
	}
	if err := s.purgeMarks(ctx, publishPrefix, key); err != nil {
		return err
	}
	// Whether or not emails are on, as for a purge.
	if err := s.purgeMarks(ctx, emailPrefix, key); err != nil {
		return err
	}
	if err := s.purgeMarks(ctx, noticePrefix, key); err != nil {
		return err
	}
	return s.purgeMarks(ctx, reconcilePrefix, key)
}

// dropMarker removes the delete or purge marker left on a key, and anything
// before it. A record written after the marker, by a new claim, is kept.
func (s *Store) dropMarker(ctx context.Context, key string) error {
	msg, err := s.stream.GetLastMsgForSubject(ctx, s.subjects+key)
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if op := msg.Header.Get("KV-Operation"); op != "DEL" && op != "PURGE" {
		return nil
	}
	return s.stream.Purge(ctx, jetstream.WithPurgeSubject(s.subjects+key), jetstream.WithPurgeSequence(msg.Sequence+1))
}

// forgetPointer removes a pointer without leaving a marker. Attempt UIDs are
// never reused, so nothing can be written to the key afterwards.
func (s *Store) forgetPointer(ctx context.Context, key string) error {
	return s.stream.Purge(ctx, jetstream.WithPurgeSubject(s.subjects+key))
}

// purgePointers removes every pointer to the record key whose attempt is not
// in the record, then writes back any pointer of an attempt that a concurrent
// claim saved in the meantime. Pointers name no person directly, so they are
// only found by scanning; erasure is rare.
func (s *Store) purgePointers(ctx context.Context, key string) error {
	lister, err := s.kv.ListKeysFiltered(ctx, pointerPrefix+">")
	if err != nil {
		return err
	}
	defer func() { _ = lister.Stop() }()
	var matched []string
	for k := range lister.Keys() {
		entry, err := s.kv.Get(ctx, k)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if string(entry.Value()) == key {
			matched = append(matched, strings.TrimPrefix(k, pointerPrefix))
		}
	}
	// The lister stops quietly when ctx ends, which would look like a
	// complete scan.
	if err := ctx.Err(); err != nil {
		return err
	}
	live, err := s.liveUIDs(ctx, key)
	if err != nil {
		return err
	}
	for _, uid := range matched {
		if live[uid] {
			continue
		}
		if err := s.forgetPointer(ctx, pointerPrefix+uid); err != nil {
			return err
		}
	}
	// A claim saved after liveUIDs may have had its pointer removed above.
	live, err = s.liveUIDs(ctx, key)
	if err != nil {
		return err
	}
	return s.restorePointers(ctx, key, slices.Collect(maps.Keys(live)))
}

// liveUIDs returns the UIDs of the attempts in the record, if there is one.
func (s *Store) liveUIDs(ctx context.Context, key string) (map[string]bool, error) {
	rec, _, err := s.load(ctx, key)
	if err != nil || rec == nil {
		return nil, err
	}
	live := make(map[string]bool, len(rec.Attempts))
	for _, a := range rec.Attempts {
		live[a.UID] = true
	}
	return live, nil
}

// restorePointers writes back the missing pointers of attempts read from the
// record. An erase may have removed the attempts since that read, so a pointer
// written back is removed again unless its attempt is still in the record. If
// the erase removes the record after this check, its own pointer scan, which
// comes after its record purge, finds and removes the pointer.
func (s *Store) restorePointers(ctx context.Context, key string, uids []string) error {
	var restored []string
	for _, uid := range uids {
		_, err := s.kv.Create(ctx, pointerPrefix+uid, []byte(key))
		if errors.Is(err, jetstream.ErrKeyExists) {
			continue
		}
		if err != nil {
			return err
		}
		restored = append(restored, uid)
	}
	if len(restored) == 0 {
		return nil
	}
	live, err := s.liveUIDs(ctx, key)
	if err != nil {
		return err
	}
	for _, uid := range restored {
		if !live[uid] {
			if err := s.forgetPointer(ctx, pointerPrefix+uid); err != nil {
				return err
			}
		}
	}
	return nil
}

// closeAbandoned closes started attempts whose lease expired as rejected
// (abandoned_before_create): their lease ended before creating_in_cvent was
// recorded, so no attendee write can have begun. It reports whether any was.
func closeAbandoned(rec *record, now time.Time) bool {
	closed := false
	for i := range rec.Attempts {
		if a := &rec.Attempts[i]; a.State == StateStarted && !a.leaseLive(now) {
			a.State, a.ErrorCode, a.LeaseToken, a.LeaseExpires, a.UpdatedAt, a.ChangedAt =
				StateRejected, ErrorAbandonedBeforeCreate, "", time.Time{}, now, now
			closed = true
		}
	}
	return closed
}

func checkLease(a *stored, token string, now time.Time) error {
	if a.State != StateStarted || token == "" || a.LeaseToken != token || !a.leaseLive(now) {
		return ErrLeaseLost
	}
	return nil
}

func allowed(from, to State) bool {
	return slices.Contains(transitions[from], to)
}

// move changes the state, or does nothing if the attempt is already in it.
func (s *Store) move(ctx context.Context, uid string, to State, code string, apply func(*stored) error) (*Attempt, error) {
	if code != "" && !safeCode.MatchString(code) {
		return nil, fmt.Errorf("%w: error codes are short lower-case tokens", ErrInvalidRequest)
	}
	return s.update(ctx, uid, func(a *stored, _ time.Time) error {
		if a.State != to && !allowed(a.State, to) {
			return fmt.Errorf("%w: %s to %s", ErrInvalidTransition, a.State, to)
		}
		if apply != nil {
			if err := apply(a); err != nil {
				return err
			}
		}
		a.State, a.ErrorCode = to, code
		if to != StateStarted {
			a.LeaseToken, a.LeaseExpires = "", time.Time{}
		}
		return nil
	})
}

func (s *Store) update(ctx context.Context, uid string, change func(*stored, time.Time) error) (*Attempt, error) {
	var key string
	return s.updateWithKey(ctx, uid, &key, change)
}

// updateWithKey applies change to the attempt with a compare-and-set of its
// record, retrying on concurrent updates. key is set to the record key before
// change runs.
func (s *Store) updateWithKey(ctx context.Context, uid string, key *string, change func(*stored, time.Time) error) (*Attempt, error) {
	k, err := s.pointer(ctx, uid)
	if err != nil {
		return nil, err
	}
	*key = k
	for range casRetries {
		rec, rev, err := s.load(ctx, k)
		if err != nil {
			return nil, err
		}
		if rec == nil {
			return nil, ErrNotFound
		}
		i := slices.IndexFunc(rec.Attempts, func(a stored) bool { return a.UID == uid })
		if i < 0 {
			return nil, ErrNotFound
		}
		a := &rec.Attempts[i]
		from, before := a.State, *a
		now := s.now().UTC()
		if err := checkPass(ctx, a, now); err != nil {
			return nil, err
		}
		if err := change(a, now); err != nil {
			return nil, err
		}
		if substantive(before, *a) {
			a.ChangedAt = now
		} else if a.ChangedAt.IsZero() {
			// Saved before ChangedAt was added: its last change is no later
			// than its last save, which this save must not move.
			a.ChangedAt = before.UpdatedAt
		}
		if a.State != from {
			// Reconciliation passes, and their backoff, count per state.
			a.Progress.ReconcileCount, a.Progress.Misses = 0, 0
		}
		if ctx.Value(keepScheduleKey{}) == nil {
			a.UpdatedAt = now
		}
		if err := s.save(ctx, k, rec, rev); conflict(err) {
			continue
		} else if err != nil {
			return nil, err
		}
		s.markReconcile(ctx, k, uid, from, a.State)
		s.markPublish(ctx, k, uid, a, from)
		s.markEmail(ctx, k, uid, a, from)
		s.markNotice(ctx, k, uid, a, before)
		if a.AttendeeID != "" && !strings.EqualFold(a.AttendeeID, before.AttendeeID) {
			s.indexAttendee(ctx, k, a.AttendeeID)
		}
		return s.attempt(k, rec, a)
	}
	return nil, ErrContention
}

func (s *Store) pointer(ctx context.Context, uid string) (string, error) {
	if _, err := uuid.Parse(uid); err != nil {
		return "", ErrNotFound
	}
	entry, err := s.kv.Get(ctx, pointerPrefix+uid)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	return string(entry.Value()), nil
}

// load returns the record and its revision, or nil and 0 if there is none.
func (s *Store) load(ctx context.Context, key string) (*record, uint64, error) {
	entry, err := s.kv.Get(ctx, key)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	var rec record
	if err := json.Unmarshal(entry.Value(), &rec); err != nil || rec.Version != recordVersion {
		return nil, 0, fmt.Errorf("registration state record is unreadable (version %d)", rec.Version)
	}
	return &rec, entry.Revision(), nil
}

// save writes the record if it is still at revision rev; rev 0 creates it.
// A concurrent change fails with an error that conflict reports.
func (s *Store) save(ctx context.Context, key string, rec *record, rev uint64) error {
	// A rejected or cancelled attempt is never confirmed again, so no notice
	// follows: its registrar's address goes, however it got there.
	for i := range rec.Attempts {
		if a := &rec.Attempts[i]; !a.State.holdsReservation() {
			a.RegistrarEmail = ""
		}
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if rev == 0 {
		_, err = s.kv.Create(ctx, key, data)
	} else {
		_, err = s.kv.Update(ctx, key, data, rev)
	}
	return err
}

// conflict reports whether a write lost a compare-and-set race, so nothing
// was written. Create reports it as ErrKeyExists; Update and Purge report
// ErrKeyRevisionMismatch, which on replicated buckets does not match
// ErrKeyExists.
func conflict(err error) bool {
	return errors.Is(err, jetstream.ErrKeyExists) || errors.Is(err, jetstream.ErrKeyRevisionMismatch)
}

func (s *Store) byKey(rec *record, req Request) (*stored, error) {
	hash := s.keyHash(req)
	i := slices.IndexFunc(rec.Attempts, func(a stored) bool { return a.KeyHash == hash })
	if i < 0 {
		return nil, nil
	}
	if rec.Attempts[i].Fingerprint != s.fingerprint(req) {
		return nil, ErrIdempotencyConflict
	}
	return &rec.Attempts[i], nil
}

// prune keeps the record bounded by dropping the oldest released attempts,
// and returns the UIDs dropped. Their published documents and access are
// marked for deletion first, before the record is saved without them; a mark
// of an attempt the save did not drop is discarded unused.
func (s *Store) prune(ctx context.Context, key string, rec *record) ([]string, error) {
	var dropped []stored
	for len(rec.Attempts) > maxAttempts {
		i := slices.IndexFunc(rec.Attempts, func(a stored) bool { return !a.State.holdsReservation() })
		if i < 0 {
			break
		}
		dropped = append(dropped, rec.Attempts[i])
		rec.Attempts = slices.Delete(rec.Attempts, i, i+1)
	}
	if err := s.markUnpublish(ctx, key, dropped); err != nil {
		return nil, err
	}
	uids := make([]string, 0, len(dropped))
	for _, a := range dropped {
		uids = append(uids, a.UID)
	}
	return uids, nil
}

// dropPointers removes the pointers of pruned attempts. A pointer left behind
// by a failure here resolves to not found.
func (s *Store) dropPointers(ctx context.Context, uids []string) {
	for _, uid := range uids {
		_ = s.forgetPointer(ctx, pointerPrefix+uid)
	}
}

func (s *Store) attempt(key string, rec *record, a *stored) (*Attempt, error) {
	principal, err := s.p.open(rec.Principal, key)
	if err != nil {
		return nil, err
	}
	confirmation, err := s.p.open(a.ConfirmationNumber, key+"/"+a.UID)
	if err != nil {
		return nil, err
	}
	reference, err := s.p.open(a.ReferenceID, key+"/"+a.UID+"/reference")
	if err != nil {
		return nil, err
	}
	discount, err := s.p.open(a.DiscountCode, key+"/"+a.UID+"/discount")
	if err != nil {
		return nil, err
	}
	state, code, lease := a.State, a.ErrorCode, a.LeaseExpires
	if state == StateStarted && !a.leaseLive(s.now().UTC()) {
		// Not yet closed in KV; reads report what the next claim will record.
		state, code, lease = StateRejected, ErrorAbandonedBeforeCreate, time.Time{}
	}
	return &Attempt{
		UID:                a.UID,
		EventUID:           rec.EventUID,
		Principal:          principal,
		RegisteredByHash:   a.RegisteredByHash,
		State:              state,
		ErrorCode:          code,
		RegistrationTypeID: a.RegistrationTypeID,
		AdmissionItemID:    a.AdmissionItemID,
		Origin:             a.Origin,
		ContactID:          a.ContactID,
		AttendeeID:         a.AttendeeID,
		ReferenceID:        reference,
		ConfirmationNumber: confirmation,
		CreatedAt:          a.CreatedAt,
		UpdatedAt:          a.UpdatedAt,
		LeaseExpires:       lease,
		ReacceptAttendeeID: a.ReacceptAttendeeID,
		DiscountCode:       discount,
		Progress:           a.Progress,
	}, nil
}

// RecordDiscount moves the attempt's discount to step, recording the order
// item once it is known. send says a write of this step is about to be sent:
// it stamps the time and counts the send, and is recorded before the write so
// an outcome that is never recorded still shows a send may have happened. A
// step never moves back.
func (s *Store) RecordDiscount(ctx context.Context, uid string, step DiscountStep, itemID string, send bool) (*Attempt, error) {
	if step.rank() == 0 {
		return nil, fmt.Errorf("%w: unknown discount step", ErrInvalidRequest)
	}
	return s.update(ctx, uid, func(a *stored, now time.Time) error {
		d := &a.Progress.Discount
		if d.Step == "" {
			return fmt.Errorf("%w: the attempt has no discount code", ErrInvalidTransition)
		}
		if step.rank() < d.Step.rank() {
			return fmt.Errorf("%w: discount %s to %s", ErrInvalidTransition, d.Step, step)
		}
		if step != d.Step && send {
			// A new step's own write starts its count. A step recorded
			// without one keeps the last send's time, which a refund that
			// shows only later is still waited for by.
			d.Tries, d.SentAt = 0, time.Time{}
		}
		d.Step = step
		if itemID != "" {
			d.ItemID = itemID
		}
		if send {
			d.SentAt, d.Tries = now, d.Tries+1
		}
		return nil
	})
}

// ClearDiscountSend undoes the stamp of a discount write that Cvent did not
// process (a rate limit, the daily quota), so the next pass may send it.
func (s *Store) ClearDiscountSend(ctx context.Context, uid string) (*Attempt, error) {
	return s.update(ctx, uid, func(a *stored, _ time.Time) error {
		d := &a.Progress.Discount
		if d.Step == "" {
			return fmt.Errorf("%w: the attempt has no discount code", ErrInvalidTransition)
		}
		d.SentAt, d.Tries = time.Time{}, max(0, d.Tries-1)
		return nil
	})
}
