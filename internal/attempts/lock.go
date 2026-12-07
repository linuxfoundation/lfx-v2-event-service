// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package attempts

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
)

const (
	contactLockPrefix = "contact-locks."
	contactLockDomain = "contact-lock/v1"
	// ContactLockTTL bounds how long a contact lock blocks others when its
	// holder dies without releasing it.
	ContactLockTTL = time.Minute
	// contactLockWait bounds how long LockContact waits for another holder.
	contactLockWait = time.Minute
	contactLockPoll = 200 * time.Millisecond
	// After ContactAbsentLookups empty contact lookups, each at least
	// ContactLookupSpacing after the unknown create or the previous one, the
	// create needs an operator. Even then it is not taken as failed: Cvent may
	// still be processing it, so no other contact is created meanwhile.
	ContactAbsentLookups = 3
	ContactLookupSpacing = 20 * time.Minute
)

// contactLock is the value of a contact lock key, which is a keyed hash of
// the principal. While a contact create's outcome is unknown it also holds the
// principal, sealed with the service key, so it is personal data: Store.Erase
// refuses while it exists, ExportContactCreate reports it and
// EraseContactCreate removes it.
type contactLock struct {
	Token   string    `json:"token"`
	Expires time.Time `json:"expires"`
	// CreatingSince is set before a contact create is sent and kept, past
	// the lock's expiry, while its outcome is unknown.
	CreatingSince time.Time `json:"creating_since,omitzero"`
	// EmptyLookups are the counted contact lookups since CreatingSince that
	// did not find the contact.
	EmptyLookups []time.Time `json:"empty_lookups,omitempty"`
	// Escalated is set once the create was handed to an operator.
	Escalated bool `json:"escalated,omitempty"`
	// Principal is sealed, and kept only while CreatingSince is set, so the
	// contact can be looked for without waiting for the person to come back.
	Principal string `json:"principal,omitempty"`
}

// ErrLockLost means a contact lock expired and was taken over: its holder
// must not create the contact.
var ErrLockLost = errors.New("contact lock lost")

// ErrContactCreateUnresolved means the person has a contact create whose
// outcome is unknown. Erase refuses until an operator resolves it and calls
// EraseContactCreate, so erasure is never reported complete while the
// contact lock still holds their sealed principal.
var ErrContactCreateUnresolved = errors.New("contact create outcome unresolved")

// ContactLock is a held contact lock.
type ContactLock struct {
	s         *Store
	key       string
	token     string
	principal string
	rev       uint64
	// creatingSince is when a contact create whose outcome is not known was
	// sent, by this holder or an earlier one.
	creatingSince time.Time
	emptyLookups  []time.Time
	escalated     bool
}

// LockContact takes the person's contact lock, across events and replicas,
// waiting while another holder has it. The caller holds it while it looks up
// and creates the person's Cvent contact, so two attempts cannot both create
// one. A lock left by a holder that died expires after ContactLockTTL. It
// fails with ErrContention if the lock stays held longer than the wait.
func (s *Store) LockContact(ctx context.Context, principal string) (*ContactLock, error) {
	if principal == "" {
		return nil, ErrInvalidRequest
	}
	key := contactLockPrefix + s.p.hash(contactLockDomain, principal)
	wait, cancel := context.WithTimeout(ctx, contactLockWait)
	defer cancel()
	for {
		lock, err := s.tryLock(wait, key, principal)
		if err != nil || lock != nil {
			return lock, err
		}
		select {
		case <-wait.Done():
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, ErrContention
		case <-time.After(contactLockPoll):
		}
	}
}

// tryLock takes the lock if it is free or expired, or returns nil while
// another holder has it. Taking over an expired lock keeps its record of a
// contact create whose outcome is unknown.
func (s *Store) tryLock(ctx context.Context, key, principal string) (*ContactLock, error) {
	now := s.now().UTC()
	lock := &ContactLock{s: s, key: key, token: uuid.NewString(), principal: principal}
	value, err := lock.value(now.Add(ContactLockTTL))
	if err != nil {
		return nil, err
	}
	lock.rev, err = s.kv.Create(ctx, key, value)
	if err == nil {
		return lock, nil
	}
	if !conflict(err) {
		return nil, err
	}
	entry, err := s.kv.Get(ctx, key)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		// Released in between.
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var held contactLock
	if json.Unmarshal(entry.Value(), &held) != nil {
		// Unreadable: whether a create was in flight is unknown.
		held = contactLock{CreatingSince: now}
	} else if now.Before(held.Expires) {
		return nil, nil
	}
	lock.creatingSince = held.CreatingSince
	lock.emptyLookups = held.EmptyLookups
	lock.escalated = held.Escalated
	if value, err = lock.value(now.Add(ContactLockTTL)); err != nil {
		return nil, err
	}
	// Take it over, unless someone else just did.
	lock.rev, err = s.kv.Update(ctx, key, value, entry.Revision())
	if conflict(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return lock, nil
}

func (l *ContactLock) value(expires time.Time) ([]byte, error) {
	v := contactLock{Token: l.token, Expires: expires, CreatingSince: l.creatingSince,
		EmptyLookups: l.emptyLookups, Escalated: l.escalated}
	if !l.creatingSince.IsZero() {
		var err error
		if v.Principal, err = l.s.p.seal(l.principal, l.key); err != nil {
			return nil, err
		}
	}
	return json.Marshal(v)
}

// CheckDue reports whether a background lookup for the unresolved create is
// due: no operator has been asked and ContactLookupSpacing has passed since
// the create or the last counted lookup. A holder checks it under the lock, as
// another replica may have looked since UnresolvedContactCreates listed it.
func (l *ContactLock) CheckDue() bool {
	return checkDue(l.creatingSince, l.emptyLookups, l.escalated, l.s.now().UTC())
}

func checkDue(creatingSince time.Time, emptyLookups []time.Time, escalated bool, now time.Time) bool {
	if creatingSince.IsZero() || escalated {
		return false
	}
	last := creatingSince
	if n := len(emptyLookups); n > 0 {
		last = emptyLookups[n-1]
	}
	return !now.Before(last.Add(ContactLookupSpacing))
}

// RecordEmptyLookup records that a contact lookup made under the lock did not
// find the contact. It counts towards ContactAbsentLookups only when made
// ContactLookupSpacing after the unknown create or the previous counted one.
// The record is saved when the lock is released.
func (l *ContactLock) RecordEmptyLookup() {
	if now := l.s.now().UTC(); checkDue(l.creatingSince, l.emptyLookups, false, now) {
		l.emptyLookups = append(l.emptyLookups, now)
	}
}

// CreateBlocked reports whether a contact create whose outcome is unknown may
// still take effect. The holder must not create another contact until the
// contact turns up, or an operator who has checked Cvent deletes the lock's
// Key.
func (l *ContactLock) CreateBlocked() bool {
	return !l.creatingSince.IsZero()
}

// NeedsAttention reports whether ContactAbsentLookups spaced lookups have not
// found the contact and no operator has been asked yet. The caller asks one,
// then calls Escalated.
func (l *ContactLock) NeedsAttention() bool {
	return !l.creatingSince.IsZero() && !l.escalated && len(l.emptyLookups) >= ContactAbsentLookups
}

// MarkEscalated records that an operator is asked to resolve the create, and
// saves it at once, so no later check asks again. The caller asks only once
// it returns nil; on an error nothing is recorded and a later check retries.
func (l *ContactLock) MarkEscalated(ctx context.Context) error {
	l.escalated = true
	if err := l.update(ctx, l.s.now().UTC().Add(ContactLockTTL)); err != nil {
		l.escalated = false
		return err
	}
	return nil
}

// Key is the lock's key in the state bucket. It names no person.
func (l *ContactLock) Key() string { return l.key }

// MarkCreating records, before the contact create is sent, that it may take
// effect, and extends the lock to ContactLockTTL from now. It returns when the
// lock then expires; the create must end before that. It fails with
// ErrLockLost if the lock expired and was taken over.
func (l *ContactLock) MarkCreating(ctx context.Context) (time.Time, error) {
	now := l.s.now().UTC()
	l.creatingSince = now
	l.emptyLookups = nil
	l.escalated = false
	expires := now.Add(ContactLockTTL)
	if err := l.update(ctx, expires); err != nil {
		return time.Time{}, err
	}
	return expires, nil
}

// Resolve records that the outcome of any contact create is known: the
// contact was found or created, or Cvent refused the create.
func (l *ContactLock) Resolve() {
	l.creatingSince = time.Time{}
	l.emptyLookups = nil
	l.escalated = false
}

// Release frees the lock unless it expired and was taken over since. It
// removes it, leaving no marker, unless a contact create may still take
// effect: that record is kept, with the lock expired, so the next holder sees
// it.
func (l *ContactLock) Release(ctx context.Context) {
	if !l.creatingSince.IsZero() {
		_ = l.update(ctx, l.s.now().UTC())
		return
	}
	if err := l.s.kv.Delete(ctx, l.key, jetstream.LastRevision(l.rev)); err != nil {
		return
	}
	_ = l.s.dropMarker(ctx, l.key)
}

// ContactCreate is what the contact lock records about a person's contact
// create whose outcome is unknown.
type ContactCreate struct {
	CreatingSince time.Time
	EmptyLookups  int
	Escalated     bool
}

// ExportContactCreate returns what is recorded about the person's unresolved
// contact create, or nil when nothing is.
func (s *Store) ExportContactCreate(ctx context.Context, principal string) (*ContactCreate, error) {
	if principal == "" {
		return nil, ErrInvalidRequest
	}
	entry, err := s.kv.Get(ctx, contactLockPrefix+s.p.hash(contactLockDomain, principal))
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var held contactLock
	if err := json.Unmarshal(entry.Value(), &held); err != nil {
		return nil, err
	}
	if held.CreatingSince.IsZero() {
		return nil, nil
	}
	return &ContactCreate{CreatingSince: held.CreatingSince, EmptyLookups: len(held.EmptyLookups),
		Escalated: held.Escalated}, nil
}

// EraseContactCreate removes the person's contact lock, with any record of an
// unresolved contact create, leaving no marker. It also lifts the block that
// record puts on creating another contact for the person, so a contact the
// create may have made can be duplicated later. A holder that still has the
// lock loses it and creates nothing.
func (s *Store) EraseContactCreate(ctx context.Context, principal string) error {
	if principal == "" {
		return ErrInvalidRequest
	}
	key := contactLockPrefix + s.p.hash(contactLockDomain, principal)
	if err := s.kv.Purge(ctx, key); err != nil && !errors.Is(err, jetstream.ErrKeyNotFound) {
		return err
	}
	return s.dropMarker(ctx, key)
}

// UnresolvedContactCreates returns the principals whose contact create has an
// unknown outcome, no operator yet, and is due another lookup: no one holds
// the lock and ContactLookupSpacing has passed since the create or the last
// counted lookup. An unreadable entry is skipped; LockContact still honours
// it.
func (s *Store) UnresolvedContactCreates(ctx context.Context) ([]string, error) {
	lister, err := s.kv.ListKeysFiltered(ctx, contactLockPrefix+">")
	if err != nil {
		return nil, err
	}
	defer func() { _ = lister.Stop() }()
	now := s.now().UTC()
	var principals []string
	for key := range lister.Keys() {
		entry, err := s.kv.Get(ctx, key)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var held contactLock
		if json.Unmarshal(entry.Value(), &held) != nil || now.Before(held.Expires) ||
			!checkDue(held.CreatingSince, held.EmptyLookups, held.Escalated, now) {
			continue
		}
		principal, err := s.p.open(held.Principal, key)
		if err != nil || principal == "" {
			continue
		}
		principals = append(principals, principal)
	}
	return principals, ctx.Err()
}

func (l *ContactLock) update(ctx context.Context, expires time.Time) error {
	value, err := l.value(expires)
	if err != nil {
		return err
	}
	rev, err := l.s.kv.Update(ctx, l.key, value, l.rev)
	if conflict(err) || errors.Is(err, jetstream.ErrKeyNotFound) {
		return ErrLockLost
	}
	if err != nil {
		return err
	}
	l.rev = rev
	return nil
}

// CheckLease fails with ErrLeaseLost unless the claimant still holds the
// started attempt's lease. A caller checks it right before a Cvent write that
// must not be made once the attempt may have been superseded.
func (s *Store) CheckLease(ctx context.Context, uid, leaseToken string) error {
	key, err := s.pointer(ctx, uid)
	if err != nil {
		return err
	}
	rec, _, err := s.load(ctx, key)
	if err != nil {
		return err
	}
	if rec == nil {
		return ErrNotFound
	}
	i := slices.IndexFunc(rec.Attempts, func(a stored) bool { return a.UID == uid })
	if i < 0 {
		return ErrNotFound
	}
	return checkLease(&rec.Attempts[i], leaseToken, s.now().UTC())
}
