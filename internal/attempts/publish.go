// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package attempts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
)

// Publication of registrations to the LFX index and FGA (#12).
//
// A confirmed registration, and its later cancellation, is published for its
// registrant to read. publish.<uid> marks an attempt whose state has not been
// published yet; the value is its record key. When a published attempt's
// record is purged or erased, unpublish.<uid> marks the document and access
// for deletion; it holds only when the deletion may start. Marks name no
// person. A mark lost between saving the attempt and writing it is written
// again by the retention scan.
const (
	publishPrefix   = "publish."
	unpublishPrefix = "unpublish."
	// PublishLease is how long a claimed publication holds the attempt, so
	// replicas publish one attempt's states one at a time, in order: the
	// index keeps whichever write arrives last. It must outlast the wait for
	// the indexer's reply.
	PublishLease = 3 * time.Minute
	// UnpublishRecheck is how long after a deletion was applied it is sent
	// once more: a publication can wait in the indexer's queue before its
	// own timeout starts, and land after the first deletion.
	UnpublishRecheck = time.Hour
)

// ErrPublishInFlight means another replica is publishing the attempt.
var ErrPublishInFlight = errors.New("registration publication in flight")

// toPublish reports whether the attempt's state is one to publish that has
// not been published: a confirmation, or the cancellation of a registration
// whose publication may have reached the index. A registration cancelled
// before any publication was sent never is.
func toPublish(a *stored) bool {
	if a.State == a.Progress.PublishedState {
		return false
	}
	switch a.State {
	case StateConfirmed:
		return true
	case StateCancelled:
		return a.Progress.PublishSent
	}
	return false
}

// markPublish writes the attempt's mark after a change that left it to
// publish. Failures are left to the retention scan.
func (s *Store) markPublish(ctx context.Context, key, uid string, a *stored, from State) {
	if a.State != from && toPublish(a) {
		_, _ = s.kv.Put(ctx, publishPrefix+uid, []byte(key))
	}
}

// ensurePublishMarks writes the missing marks of the record's attempts left
// to publish, such as one lost to a crash.
func (s *Store) ensurePublishMarks(ctx context.Context, key string, rec *record) error {
	for i := range rec.Attempts {
		if a := &rec.Attempts[i]; toPublish(a) {
			_, err := s.kv.Create(ctx, publishPrefix+a.UID, []byte(key))
			if err != nil && !errors.Is(err, jetstream.ErrKeyExists) {
				return err
			}
		}
	}
	return nil
}

// ToPublish returns the UIDs of the attempts marked for publication.
func (s *Store) ToPublish(ctx context.Context) ([]string, error) {
	return s.listKeys(ctx, publishPrefix)
}

// markRevision returns the revision of a mark, 0 when there is none, so it
// can be removed without removing a newer one written meanwhile.
func (s *Store) markRevision(ctx context.Context, k string) uint64 {
	entry, err := s.kv.Get(ctx, k)
	if err != nil {
		return 0
	}
	return entry.Revision()
}

// Publication is a claimed publication of one attempt's state.
type Publication struct {
	s     *Store
	token string
	// Attempt is the attempt to publish, as read when claimed.
	Attempt *Attempt
	// Published is the state last published for it, empty if none was.
	Published State
}

// ClaimPublication claims the publication of the attempt's state. It returns
// ErrPublishInFlight while another claim holds the attempt; and false,
// removing the mark, when there is nothing to publish or the attempt is
// gone. A claim records that a publication was sent (PublishSent), so
// removal of the attempt deletes what may have landed. A claim is
// bookkeeping: it does not postpone reconciliation.
func (s *Store) ClaimPublication(ctx context.Context, uid string) (*Publication, bool, error) {
	token := uuid.NewString()
	var published State
	rev := s.markRevision(ctx, publishPrefix+uid)
	a, err := s.update(keepSchedule(ctx), uid, func(a *stored, now time.Time) error {
		// The claim in flight is checked first, so its mark is left to it.
		// A claimed attempt is always still to publish, since the claim
		// records PublishSent; the order is a safeguard.
		switch {
		case now.Before(a.Progress.PublishExpires):
			return ErrPublishInFlight
		case !toPublish(a):
			return errNotDue
		}
		published = a.Progress.PublishedState
		a.Progress.PublishToken, a.Progress.PublishExpires = token, now.Add(PublishLease)
		a.Progress.PublishSent = true
		return nil
	})
	switch {
	case errors.Is(err, errNotDue), errors.Is(err, ErrNotFound):
		// Only the mark read before: a change since may have written it anew.
		_ = s.forgetRevision(ctx, publishPrefix+uid, rev)
		return nil, false, nil
	case err != nil:
		return nil, false, err
	}
	return &Publication{s: s, token: token, Attempt: a, Published: published}, true, nil
}

// Done records the claimed state as published and releases the claim. The
// mark is removed unless the attempt changed since and needs publishing
// again, when it is written, in case another replica removed it while the
// claim held the attempt.
func (p *Publication) Done(ctx context.Context) error {
	again := false
	var key string
	rev := p.s.markRevision(ctx, publishPrefix+p.Attempt.UID)
	_, err := p.s.updateWithKey(keepSchedule(ctx), p.Attempt.UID, &key, func(a *stored, _ time.Time) error {
		if a.Progress.PublishToken != p.token {
			return ErrPublishInFlight
		}
		a.Progress.PublishedState = p.Attempt.State
		a.Progress.PublishToken, a.Progress.PublishExpires = "", time.Time{}
		again = toPublish(a)
		return nil
	})
	if err != nil {
		return err
	}
	if again {
		_, err := p.s.kv.Put(ctx, publishPrefix+p.Attempt.UID, []byte(key))
		return err
	}
	return p.s.forgetRevision(ctx, publishPrefix+p.Attempt.UID, rev)
}

// unpublishMark is the value of an unpublish mark.
type unpublishMark struct {
	// NotBefore is when the deletion may start: once a publication in
	// flight when the record was removed has ended, so its write cannot land
	// after the deletion; and, once claimed, once the deletion sent has.
	NotBefore time.Time `json:"not_before"`
	// Record is the key of the record the attempt was removed from, which
	// is read to tell that it is gone.
	Record string `json:"record"`
	// Again is set once the deletion was applied, for its second sending.
	Again bool `json:"again,omitempty"`
}

// markUnpublish marks the attempts of a record about to be purged
// or erased for deletion from the index and FGA. It is written before the
// record is removed, so a removal that stops partway leaves the mark; a mark
// whose attempt still exists is dropped unused (see Unpublishable).
func (s *Store) markUnpublish(ctx context.Context, key string, attempts []stored) error {
	data, err := json.Marshal(unpublishMark{NotBefore: s.now().UTC().Add(PublishLease), Record: key})
	if err != nil {
		return err
	}
	for _, a := range attempts {
		// Sent, not just recorded: a publication may have landed without
		// being recorded, or be in flight.
		if !a.Progress.PublishSent {
			continue
		}
		if _, err := s.kv.Put(ctx, unpublishPrefix+a.UID, data); err != nil {
			return err
		}
	}
	return nil
}

// DueUnpublications returns the UIDs of the removed attempts whose documents
// and access are due for deletion. A mark of an attempt that still exists,
// left by a removal that did not complete, is dropped. Marks that cannot be
// read are skipped and reported in the error.
func (s *Store) DueUnpublications(ctx context.Context) ([]string, error) {
	uids, err := s.listKeys(ctx, unpublishPrefix)
	if err != nil {
		return nil, err
	}
	var due []string
	var errs []error
	for _, uid := range uids {
		_, _, ok, err := s.dueUnpublication(ctx, uid)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if ok {
			due = append(due, uid)
		}
	}
	return due, errors.Join(errs...)
}

// ClaimUnpublication claims the deletion of the attempt's document and
// access for this replica to send now, holding it for PublishLease: after
// that, one not recorded done is due again, so a deletion that may still be
// applied is not sent twice at once. It returns the claim, to pass to
// UnpublishDone, and false when the deletion is not due, is done, or
// another replica claimed it.
func (s *Store) ClaimUnpublication(ctx context.Context, uid string) (uint64, bool, error) {
	entry, m, ok, err := s.dueUnpublication(ctx, uid)
	if err != nil || !ok {
		return 0, false, err
	}
	held, err := json.Marshal(unpublishMark{NotBefore: s.now().UTC().Add(PublishLease), Record: m.Record, Again: m.Again})
	if err != nil {
		return 0, false, err
	}
	claim, err := s.kv.Update(ctx, unpublishPrefix+uid, held, entry.Revision())
	if err != nil {
		// Claimed by another replica, or written anew by a removal.
		if conflict(err) {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("claim unpublish mark: %w", err)
	}
	return claim, true, nil
}

// dueUnpublication reads the attempt's unpublish mark and reports whether
// its deletion is due. It is not while the attempt is still in its record:
// the removal that wrote the mark may yet complete, or the attempt be
// removed later, when the mark is due. The record is read, not the
// attempt's pointer, which a removal deletes first.
func (s *Store) dueUnpublication(ctx context.Context, uid string) (jetstream.KeyValueEntry, unpublishMark, bool, error) {
	var m unpublishMark
	entry, err := s.kv.Get(ctx, unpublishPrefix+uid)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil, m, false, nil
	}
	if err != nil {
		return nil, m, false, fmt.Errorf("read unpublish mark: %w", err)
	}
	if err := json.Unmarshal(entry.Value(), &m); err != nil || m.Record == "" {
		return nil, m, false, fmt.Errorf("unpublish mark of %s is unreadable", uid)
	}
	if s.now().UTC().Before(m.NotBefore) {
		return nil, m, false, nil
	}
	rec, _, err := s.load(ctx, m.Record)
	if err != nil {
		return nil, m, false, err
	}
	if rec != nil && slices.ContainsFunc(rec.Attempts, func(a stored) bool { return a.UID == uid }) {
		return nil, m, false, nil
	}
	return entry, m, true, nil
}

// UnpublishDone records that the deletion claimed was applied: the first
// time, it is due once more after UnpublishRecheck; the second, its mark is
// removed. A claim that has since expired, and been taken by another
// replica, records nothing.
func (s *Store) UnpublishDone(ctx context.Context, uid string, claim uint64) error {
	entry, err := s.kv.Get(ctx, unpublishPrefix+uid)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if entry.Revision() != claim {
		return nil
	}
	var m unpublishMark
	if err := json.Unmarshal(entry.Value(), &m); err != nil || m.Again {
		return s.forgetRevision(ctx, unpublishPrefix+uid, entry.Revision())
	}
	m.NotBefore, m.Again = s.now().UTC().Add(UnpublishRecheck), true
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if _, err := s.kv.Update(ctx, unpublishPrefix+uid, data, entry.Revision()); err != nil && !conflict(err) {
		return err
	}
	return nil
}
