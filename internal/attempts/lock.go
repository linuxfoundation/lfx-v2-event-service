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

// LockContact takes the person's contact lock, across events and replicas,
// waiting while another holder has it. The caller holds it while it looks up
// and creates the person's Cvent contact, so two attempts cannot both create
// one. A lock left by a holder that died expires after ContactLockTTL. It
// fails with ErrContention if the lock stays held longer than the wait.
//
// release removes the lock unless it expired and was taken over since. It
// leaves no marker in the bucket.
func (s *Store) LockContact(ctx context.Context, principal string) (release func(context.Context), err error) {
	if principal == "" {
		return nil, ErrInvalidRequest
	}
	key := contactLockPrefix + s.p.hash(contactLockDomain, principal)
	wait, cancel := context.WithTimeout(ctx, contactLockWait)
	defer cancel()
	for {
		rev, err := s.tryLock(wait, key)
		if err != nil {
			return nil, err
		}
		if rev != 0 {
			return func(ctx context.Context) { s.unlock(ctx, key, rev) }, nil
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

// tryLock takes the lock if it is free or expired, returning its revision, or
// 0 while another holder has it.
func (s *Store) tryLock(ctx context.Context, key string) (uint64, error) {
	now := s.now().UTC()
	value, err := json.Marshal(contactLock{Token: uuid.NewString(), Expires: now.Add(ContactLockTTL)})
	if err != nil {
		return 0, err
	}
	rev, err := s.kv.Create(ctx, key, value)
	if err == nil {
		return rev, nil
	}
	if !conflict(err) {
		return 0, err
	}
	entry, err := s.kv.Get(ctx, key)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		// Released in between.
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var held contactLock
	if json.Unmarshal(entry.Value(), &held) == nil && now.Before(held.Expires) {
		return 0, nil
	}
	// Expired, or unreadable: take it over, unless someone else just did.
	rev, err = s.kv.Update(ctx, key, value, entry.Revision())
	if conflict(err) {
		return 0, nil
	}
	return rev, err
}

func (s *Store) unlock(ctx context.Context, key string, rev uint64) {
	// Only the revision this holder wrote is deleted, so a lock taken over
	// after it expired is kept.
	if err := s.kv.Delete(ctx, key, jetstream.LastRevision(rev)); err != nil {
		return
	}
	_ = s.dropMarker(ctx, key)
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
