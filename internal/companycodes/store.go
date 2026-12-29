// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package companycodes issues Cvent discount codes to companies (#145): it
// creates them in Cvent, owns the record of which company each belongs to,
// counts their uses and publishes them, without the code, to the LFX index.
//
// The code is a secret of its company: it is kept sealed, and is never
// logged, counted in a metric, published or put in an error.
package companycodes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
)

// sealDomain derives this store's keys from the registration state key.
const sealDomain = "lfx-event-company-codes"

// Key prefixes of the bucket: the records, and the leases that let one
// replica count an event's uses at a time.
const (
	recordPrefix = "code."
	countPrefix  = "count."
)

// Record states. Only a ready record is listed, revealed, counted and
// published.
const (
	// statePending means the code was sent to Cvent and is not yet known to
	// exist there with its admission items.
	statePending = "pending"
	stateReady   = "ready"
	// stateFailed means the code was given up: it is never revealed.
	stateFailed = "failed"
)

// casRetries bounds retrying a record write that lost a race.
const casRetries = 8

// record is one company code as stored. Code is sealed, and so are the
// issuer's username and name, which staff read. The issuer's keyed hash says
// whether a known principal issued the code.
type record struct {
	Version       int     `json:"v"`
	UID           string  `json:"uid"`
	EventUID      string  `json:"event_uid"`
	CventEventID  string  `json:"cvent_event_id"`
	EventSlug     string  `json:"event_slug"`
	EventName     string  `json:"event_name"`
	CompanyUID    string  `json:"company_uid"`
	CompanyName   string  `json:"company_name"`
	Method        string  `json:"method"`
	Value         float64 `json:"value"`
	Currency      string  `json:"currency,omitempty"`
	Capacity      int     `json:"capacity"`
	Used          int     `json:"used"`
	ExpiresOn     string  `json:"expires_on"`
	Timezone      string  `json:"timezone,omitempty"`
	Active        bool    `json:"active"`
	CodeHint      string  `json:"code_hint"`
	Code          string  `json:"code"`
	CreatedByHash string  `json:"created_by_hash"`
	IssuedBy      string  `json:"issued_by,omitempty"`
	IssuedByName  string  `json:"issued_by_name,omitempty"`
	// SharedTo and RegisteredTo are the keyed hashes of the addresses the code
	// was shared with, and of those of them who registered. Sending holds the
	// sends in flight to an address, each a use for it meanwhile.
	SharedTo     []string `json:"shared_to,omitempty"`
	RegisteredTo []string `json:"registered_to,omitempty"`
	// Counted is how many of RegisteredTo there were when Used was last
	// counted: later ones are not in Used yet.
	Counted int               `json:"counted,omitempty"`
	Sending map[string][]hold `json:"sending,omitempty"`
	// PurgedShared is how many of SharedTo retention has deleted.
	PurgedShared int `json:"purged_shared,omitempty"`
	// ExtendingTo is an expiry sent to Cvent and not yet recorded: the code
	// may work until then.
	ExtendingTo      string    `json:"extending_to,omitempty"`
	AdmissionItemIDs []string  `json:"admission_item_ids,omitempty"`
	DiscountID       string    `json:"discount_id,omitempty"`
	State            string    `json:"state"`
	Rejected         bool      `json:"rejected,omitempty"`
	Fingerprint      string    `json:"fingerprint"`
	SentAt           time.Time `json:"sent_at"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
	// Revision counts the changes to what the index holds; Published is the
	// revision the index last accepted, and PublishLease holds it for the
	// replica sending it.
	Revision     uint64    `json:"revision"`
	Published    uint64    `json:"published"`
	PublishLease time.Time `json:"publish_lease"`
}

// errExists means a record is already stored under the key.
var errExists = errors.New("company code record exists")

// Store keeps company code records in a KV bucket with no TTL.
type Store struct {
	kv     jetstream.KeyValue
	sealer *attempts.Sealer
}

// Open opens the bucket, which must exist and have no TTL.
func Open(ctx context.Context, js jetstream.JetStream, bucket string, key []byte) (*Store, error) {
	kv, err := js.KeyValue(ctx, bucket)
	if err != nil {
		return nil, fmt.Errorf("company codes bucket %q: %w", bucket, err)
	}
	stream, err := js.Stream(ctx, "KV_"+bucket)
	if err != nil {
		return nil, fmt.Errorf("company codes bucket %q stream: %w", bucket, err)
	}
	if info := stream.CachedInfo(); info != nil && info.Config.MaxAge > 0 {
		return nil, fmt.Errorf("company codes bucket %q has a TTL; it must have none", bucket)
	}
	return NewStore(kv, key)
}

// NewStore returns a store on the bucket, sealing with keys derived from key.
func NewStore(kv jetstream.KeyValue, key []byte) (*Store, error) {
	sealer, err := attempts.NewSealer(key, sealDomain)
	if err != nil {
		return nil, err
	}
	return &Store{kv: kv, sealer: sealer}, nil
}

func (s *Store) eventKey(eventUID string) string { return s.sealer.Hash("event", eventUID)[:32] }

func (s *Store) recordKey(eventUID, uid string) string {
	return recordPrefix + s.eventKey(eventUID) + "." + uid
}

// uid is the record's id: a keyed hash of the event, the issuer and their
// Idempotency-Key, shaped as a version 8 UUID (RFC 9562), so storing the
// record reserves the key. The path validation refuses any other shape.
func (s *Store) uid(eventUID, principal, idempotencyKey string) string {
	h := s.sealer.Hash("uid", eventUID, principal, idempotencyKey)
	return h[:8] + "-" + h[8:12] + "-8" + h[13:16] + "-a" + h[17:20] + "-" + h[20:32]
}

// get returns the record, or nil when there is none.
func (s *Store) get(ctx context.Context, key string) (*record, uint64, error) {
	entry, err := s.kv.Get(ctx, key)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	var r record
	if err := json.Unmarshal(entry.Value(), &r); err != nil {
		return nil, 0, errors.New("company code record cannot be read")
	}
	return &r, entry.Revision(), nil
}

// create stores a new record, or returns errExists.
func (s *Store) create(ctx context.Context, r *record) error {
	value, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = s.kv.Create(ctx, s.recordKey(r.EventUID, r.UID), value)
	if conflict(err) {
		return errExists
	}
	return err
}

// update applies change to the current record, retrying a lost race. change
// returns false to leave the record as it is.
func (s *Store) update(ctx context.Context, key string, change func(*record) bool) (*record, error) {
	for range casRetries {
		r, rev, err := s.get(ctx, key)
		if err != nil {
			return nil, err
		}
		if r == nil {
			return nil, errors.New("company code record is gone")
		}
		if !change(r) {
			return r, nil
		}
		value, err := json.Marshal(r)
		if err != nil {
			return nil, err
		}
		_, err = s.kv.Update(ctx, key, value, rev)
		if conflict(err) {
			continue
		}
		return r, err
	}
	return nil, errors.New("company code record kept changing")
}

// remove drops a record Cvent never created.
func (s *Store) remove(ctx context.Context, key string) error {
	return s.kv.Delete(ctx, key)
}

// records returns every record whose key starts with prefix. One that cannot
// be read is reported and left out, so it does not hide the others.
func (s *Store) records(ctx context.Context, prefix string) ([]*record, error) {
	return s.readRecords(ctx, prefix, false)
}

// allRecords is records for a check that must miss none: one that cannot be
// read fails the call.
func (s *Store) allRecords(ctx context.Context, prefix string) ([]*record, error) {
	return s.readRecords(ctx, prefix, true)
}

func (s *Store) readRecords(ctx context.Context, prefix string, strict bool) ([]*record, error) {
	lister, err := s.kv.ListKeysFiltered(ctx, prefix+">")
	if err != nil {
		return nil, err
	}
	var keys []string
	for key := range lister.Keys() {
		keys = append(keys, key)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make([]*record, 0, len(keys))
	for _, key := range keys {
		r, _, err := s.get(ctx, key)
		if err != nil && strict {
			return nil, err
		}
		if err != nil {
			uid := key[strings.LastIndexByte(key, '.')+1:]
			slog.ErrorContext(ctx, "company code record left out", "code_uid", uid)
			continue
		}
		if r != nil {
			out = append(out, r)
		}
	}
	return out, nil
}

// countClaim is a replica's hold on an event's counting.
type countClaim struct {
	kv  jetstream.KeyValue
	key string
	mu  sync.Mutex
	rev uint64
}

// claimCount takes the event's counting lease until the given time. It returns
// nil when another replica holds it.
func (s *Store) claimCount(ctx context.Context, eventUID string, now, until time.Time) (*countClaim, error) {
	key := countPrefix + s.eventKey(eventUID)
	value := leaseValue(until)
	var rev uint64
	entry, err := s.kv.Get(ctx, key)
	switch {
	case errors.Is(err, jetstream.ErrKeyNotFound):
		rev, err = s.kv.Create(ctx, key, value)
	case err != nil:
		return nil, err
	default:
		if held, perr := time.Parse(time.RFC3339, string(entry.Value())); perr == nil && held.After(now) {
			return nil, nil
		}
		rev, err = s.kv.Update(ctx, key, value, entry.Revision())
	}
	if conflict(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &countClaim{kv: s.kv, key: key, rev: rev}, nil
}

// renew extends the lease, and fails if another replica has taken it since.
func (c *countClaim) renew(ctx context.Context, until time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	rev, err := c.kv.Update(ctx, c.key, leaseValue(until), c.rev)
	if err != nil {
		return fmt.Errorf("company code counting lease not held: %w", err)
	}
	c.rev = rev
	return nil
}

func leaseValue(until time.Time) []byte { return []byte(until.UTC().Format(time.RFC3339)) }

// conflict reports a write that lost a race. Replicated buckets report an
// Update as ErrKeyRevisionMismatch, which does not match ErrKeyExists.
func conflict(err error) bool {
	return errors.Is(err, jetstream.ErrKeyExists) || errors.Is(err, jetstream.ErrKeyRevisionMismatch)
}
