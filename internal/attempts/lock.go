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
)

// contactLock is the value of a contact lock key. It names no person: the key
// is a keyed hash of the principal.
type contactLock struct {
	Token   string    `json:"token"`
	Expires time.Time `json:"expires"`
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
// another holder has it.
func (s *Store) tryLock(ctx context.Context, key string) (*ContactLock, error) {
	lock := &ContactLock{s: s, key: key, token: uuid.NewString()}
	value, err := lock.value(s.now().UTC().Add(ContactLockTTL))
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
	if json.Unmarshal(entry.Value(), &held) == nil && s.now().Before(held.Expires) {
		return nil, nil
	}
	// Expired, or unreadable: take it over, unless someone else just did.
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
	return json.Marshal(contactLock{Token: l.token, Expires: expires})
}

// Renew extends the lock to ContactLockTTL from now and returns when it then
// expires. It fails with ErrLockLost if the lock expired and was taken over.
// The holder renews right before the contact create and finishes it before
// the returned time.
func (l *ContactLock) Renew(ctx context.Context) (time.Time, error) {
	expires := l.s.now().UTC().Add(ContactLockTTL)
	value, err := l.value(expires)
	if err != nil {
		return time.Time{}, err
	}
	rev, err := l.s.kv.Update(ctx, l.key, value, l.rev)
	if conflict(err) || errors.Is(err, jetstream.ErrKeyNotFound) {
		return time.Time{}, ErrLockLost
	}
	if err != nil {
		return time.Time{}, err
	}
	l.rev = rev
	return expires, nil
}

// Release removes the lock unless it expired and was taken over since. It
// leaves no marker in the bucket.
func (l *ContactLock) Release(ctx context.Context) {
	if err := l.s.kv.Delete(ctx, l.key, jetstream.LastRevision(l.rev)); err != nil {
		return
	}
	_ = l.s.dropMarker(ctx, l.key)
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
