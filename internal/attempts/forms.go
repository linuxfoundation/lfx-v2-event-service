// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package attempts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// formReadPrefix keys each Cvent event's latest form read, as the
// registration package encodes it: the event, its registration types,
// admission items, fees and questions as Cvent returned them. It names no
// person, so it is neither encrypted nor purged: there is one key per event,
// replaced by each newer read.
const formReadPrefix = "form-reads."

// MaxFormRead bounds a stored form read, below the state bucket's value size
// (64 KiB in the Helm chart) less the record's own fields.
const MaxFormRead = 60 << 10

// ErrFormReadTooLarge means a form read is larger than MaxFormRead: it is
// not kept, and the event's form is read from Cvent each time.
var ErrFormReadTooLarge = errors.New("form read too large to keep")

// formRead is a stored form read. Empty Data is a read forgotten at ReadAt.
type formRead struct {
	ReadAt time.Time `json:"read_at"`
	Data   []byte    `json:"data,omitempty"`
}

// formReadKey returns the event's key. A Cvent event ID is a UUID; anything
// else is refused rather than allowed to name another key.
func formReadKey(cventEventID string) (string, error) {
	id := strings.ToLower(cventEventID)
	if id == "" || strings.ContainsFunc(id, func(r rune) bool { return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' }) {
		return "", fmt.Errorf("invalid cvent event id for a form read")
	}
	return formReadPrefix + id, nil
}

// LoadForm returns the event's latest form read and when that read began. It
// fails with ErrNotFound when none is kept, or it was forgotten.
func (s *Store) LoadForm(ctx context.Context, cventEventID string) ([]byte, time.Time, error) {
	key, err := formReadKey(cventEventID)
	if err != nil {
		return nil, time.Time{}, err
	}
	e, err := s.kv.Get(ctx, key)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil, time.Time{}, ErrNotFound
	}
	if err != nil {
		return nil, time.Time{}, err
	}
	var f formRead
	if err := json.Unmarshal(e.Value(), &f); err != nil {
		return nil, time.Time{}, fmt.Errorf("decoding a form read: %w", err)
	}
	if len(f.Data) == 0 {
		return nil, time.Time{}, ErrNotFound
	}
	return f.Data, f.ReadAt, nil
}

// SaveForm keeps data as the event's latest form read, begun at readAt,
// unless a read begun later, or a later ForgetForm, is already kept: replicas
// reading the form at once never replace a newer read with an older one.
func (s *Store) SaveForm(ctx context.Context, cventEventID string, data []byte, readAt time.Time) error {
	if len(data) == 0 {
		return errors.New("empty form read")
	}
	if len(data) > MaxFormRead {
		return ErrFormReadTooLarge
	}
	return s.putForm(ctx, cventEventID, formRead{ReadAt: readAt, Data: data})
}

// ForgetForm drops the event's form read, so the next one comes from Cvent.
// A read begun before it, and saved after it, is not kept either.
func (s *Store) ForgetForm(ctx context.Context, cventEventID string) error {
	return s.putForm(ctx, cventEventID, formRead{ReadAt: s.now()})
}

func (s *Store) putForm(ctx context.Context, cventEventID string, f formRead) error {
	key, err := formReadKey(cventEventID)
	if err != nil {
		return err
	}
	value, err := json.Marshal(f)
	if err != nil {
		return err
	}
	for range casRetries {
		e, err := s.kv.Get(ctx, key)
		switch {
		case errors.Is(err, jetstream.ErrKeyNotFound):
			_, err = s.kv.Create(ctx, key, value)
		case err != nil:
			return err
		default:
			var kept formRead
			if json.Unmarshal(e.Value(), &kept) == nil && !kept.ReadAt.Before(f.ReadAt) {
				// A newer read, or a later forget, is kept.
				return nil
			}
			_, err = s.kv.Update(ctx, key, value, e.Revision())
		}
		if err == nil {
			return nil
		}
		if !conflict(err) {
			return err
		}
	}
	return errors.New("form read not kept: too many concurrent updates")
}
