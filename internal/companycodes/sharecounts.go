// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package companycodes

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/nats-io/nats.go/jetstream"
	"golang.org/x/sync/errgroup"

	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// The summary of a company's shares without a code reads one counter per
// event (#172), not every share. A counter names the addresses by the keyed
// hashes the share records are kept under, so that syncing it twice counts an
// address once. A counter is split by the first character of the hash, so that
// no record outgrows what one KV value holds.
const (
	counterPrefix = "eventsharecount."
	// countedPrefix marks a company whose counters were built from the shares
	// made before there were any.
	countedPrefix = "eventsharecounted."
)

type shareCounter struct {
	EventUID string   `json:"event_uid"`
	Shared   []string `json:"shared,omitempty"`
}

// counterSync is, for each counter (companyHash.eventHash), the address hashes to bring it up to date for.
type counterSync map[string]map[string]bool

// add notes the share under key, an event share's.
func (c counterSync) add(shareKey string) {
	rest := strings.TrimPrefix(shareKey, eventSharePrefix)
	i := strings.LastIndexByte(rest, '.')
	if i < 0 {
		return
	}
	if c[rest[:i]] == nil {
		c[rest[:i]] = map[string]bool{}
	}
	c[rest[:i]][rest[i+1:]] = true
}

// syncCounter sets whether each address is in its part of the counter to
// whether its share is shown now. The addresses all belong to one part. The counter is read before the shares and always written, so a
// sync that read a share before it changed loses the write to the one after.
func (s *Store) syncCounter(ctx context.Context, counter string, emails []string) error {
	key := counterKey(counter, emails[0])
	for range casRetries {
		var current shareCounter
		rev, found, err := s.getJSON(ctx, key, &current)
		if err != nil {
			return err
		}
		shares := make([]*shareRecord, len(emails))
		group, gctx := errgroup.WithContext(ctx)
		group.SetLimit(shareReads)
		for i, email := range emails {
			group.Go(func() error {
				var share shareRecord
				_, ok, err := s.getJSON(gctx, eventSharePrefix+counter+"."+email, &share)
				if ok {
					shares[i] = &share
				}
				return err
			})
		}
		if err := group.Wait(); err != nil {
			return err
		}
		members := map[string]bool{}
		for _, email := range current.Shared {
			members[email] = true
		}
		for i, email := range emails {
			if share := shares[i]; share != nil && share.shown() {
				members[email], current.EventUID = true, share.EventUID
			} else {
				delete(members, email)
			}
		}
		current.Shared = slices.Sorted(maps.Keys(members))
		value, err := json.Marshal(current)
		if err != nil {
			return err
		}
		if found {
			_, err = s.kv.Update(ctx, key, value, rev)
		} else {
			_, err = s.kv.Create(ctx, key, value)
		}
		if !conflict(err) {
			return err
		}
	}
	return errors.New("company event share counter kept changing")
}

// counterKey is the part of the counter that holds the address hash.
func counterKey(counter, email string) string {
	return counterPrefix + counter + "." + email[:min(1, len(email))]
}

func (s *Store) syncCounters(ctx context.Context, sync counterSync) error {
	var errs []error
	for counter, emails := range sync {
		parts := map[string][]string{}
		for _, email := range slices.Sorted(maps.Keys(emails)) {
			parts[counterKey(counter, email)] = append(parts[counterKey(counter, email)], email)
		}
		for _, part := range parts {
			errs = append(errs, s.syncCounter(ctx, counter, part))
		}
	}
	return errors.Join(errs...)
}

// countShare brings the counter of an event share up to date; a code share
// has none. A failure is not the send's: the daily pass repairs the counter.
func (s *Store) countShare(ctx context.Context, shareKey string) {
	if !strings.HasPrefix(shareKey, eventSharePrefix) {
		return
	}
	sync := counterSync{}
	sync.add(shareKey)
	if err := s.syncCounters(context.WithoutCancel(ctx), sync); err != nil {
		slog.WarnContext(ctx, "company event share not counted", log.ErrKey, err)
	}
}

// resyncCounters brings every counter up to date with the shares and drops the ones left empty. It runs daily, for
// what a stopped replica did not count and what retention deleted.
func (s *Store) resyncCounters(ctx context.Context) error {
	sync := counterSync{}
	shares, err := s.keys(ctx, eventSharePrefix+">")
	if err != nil {
		return err
	}
	for _, key := range shares {
		sync.add(key)
	}
	counters, err := s.keys(ctx, counterPrefix+">")
	if err != nil {
		return err
	}
	var errs []error
	for _, key := range counters {
		var current shareCounter
		if _, _, err := s.getJSON(ctx, key, &current); err != nil {
			errs = append(errs, err)
			continue
		}
		counter := strings.TrimPrefix(key, counterPrefix)
		counter = counter[:strings.LastIndexByte(counter, '.')]
		for _, email := range current.Shared {
			sync.add(eventSharePrefix + counter + "." + email)
		}
	}
	errs = append(errs, s.syncCounters(ctx, sync))
	for _, key := range counters {
		var current shareCounter
		rev, found, err := s.getJSON(ctx, key, &current)
		if err != nil || !found || len(current.Shared) > 0 {
			errs = append(errs, err)
			continue
		}
		if err := s.kv.Purge(ctx, key, jetstream.LastRevision(rev)); err != nil && !conflict(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// backfillCounters builds a company's counters once, from its shares.
func (s *Store) backfillCounters(ctx context.Context, companyUID string) error {
	company := s.companyKey(companyUID)
	_, err := s.kv.Get(ctx, countedPrefix+company)
	if !errors.Is(err, jetstream.ErrKeyNotFound) {
		return err
	}
	keys, err := s.keys(ctx, eventSharePrefix+company+".>")
	if err != nil {
		return err
	}
	sync := counterSync{}
	for _, key := range keys {
		sync.add(key)
	}
	if err := s.syncCounters(ctx, sync); err != nil {
		return err
	}
	_, err = s.kv.Put(ctx, countedPrefix+company, []byte("1"))
	return err
}
