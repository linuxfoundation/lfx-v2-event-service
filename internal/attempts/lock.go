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
	// ContactAbsentLookups empty contact lookups, each at least
	// ContactLookupSpacing after the unknown create or the previous one,
	// establish that the create did not take effect. A single empty lookup
	// proves nothing: Cvent may still be processing the create.
	ContactAbsentLookups = 3
	ContactLookupSpacing = 20 * time.Minute
)

// contactLock is the value of a contact lock key. It names no person: the key
// is a keyed hash of the principal.
type contactLock struct {
	Token   string    `json:"token"`
	Expires time.Time `json:"expires"`
	// CreatingSince is set before a contact create is sent and kept, past
	// the lock's expiry, while its outcome is unknown.
	CreatingSince time.Time `json:"creating_since,omitzero"`
	// EmptyLookups are the counted contact lookups since CreatingSince that
	// did not find the contact.
	EmptyLookups []time.Time `json:"empty_lookups,omitempty"`
}

// ErrLockLost means a contact lock expired and was taken over: its holder
// must not create the contact.
var ErrLockLost = errors.New("contact lock lost")

// ContactLock is a held contact lock.
type ContactLock struct {
	s     *Store
	key   string
	token string
	rev   uint64
	// creatingSince is when a contact create whose outcome is not known was
	// sent, by this holder or an earlier one.
	creatingSince time.Time
	emptyLookups  []time.Time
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
		lock, err := s.tryLock(wait, key)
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
func (s *Store) tryLock(ctx context.Context, key string) (*ContactLock, error) {
	now := s.now().UTC()
	lock := &ContactLock{s: s, key: key, token: uuid.NewString()}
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
	return json.Marshal(contactLock{Token: l.token, Expires: expires, CreatingSince: l.creatingSince,
		EmptyLookups: l.emptyLookups})
}

// RecordEmptyLookup records that a contact lookup made under the lock did not
// find the contact. It counts towards ContactAbsentLookups only when made
// ContactLookupSpacing after the unknown create or the previous counted one.
// The record is saved when the lock is released.
func (l *ContactLock) RecordEmptyLookup() {
	if l.creatingSince.IsZero() {
		return
	}
	last := l.creatingSince
	if n := len(l.emptyLookups); n > 0 {
		last = l.emptyLookups[n-1]
	}
	if now := l.s.now().UTC(); !now.Before(last.Add(ContactLookupSpacing)) {
		l.emptyLookups = append(l.emptyLookups, now)
	}
}

// CreateBlocked reports whether a contact create whose outcome is unknown may
// still take effect: until the contact turns up, or ContactAbsentLookups
// spaced lookups have not found it. The holder must not create another
// contact meanwhile. An operator who has checked Cvent can also delete the
// lock's Key to allow a create.
func (l *ContactLock) CreateBlocked() bool {
	return !l.creatingSince.IsZero() && len(l.emptyLookups) < ContactAbsentLookups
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
