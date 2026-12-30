// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"time"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// FormCache keeps each Cvent event's latest form read, shared by every
// replica: the state bucket (attempts.Store). LoadForm fails with
// attempts.ErrNotFound when none is kept.
type FormCache interface {
	LoadForm(ctx context.Context, cventEventID string) ([]byte, time.Time, error)
	SaveForm(ctx context.Context, cventEventID string, data []byte, readAt time.Time) error
	ForgetForm(ctx context.Context, cventEventID string) error
}

// formCacheTimeout bounds one use of the form cache, which runs on a
// request's path; a cache that does not answer in time is not used.
const formCacheTimeout = 2 * time.Second

// maxFormReadDecoded bounds a decoded form read, so a corrupt entry cannot
// take more memory than any real form.
const maxFormReadDecoded = 8 << 20

// WithFormReuse makes the form open and the submission check reuse the
// event's latest form read, from any replica, while it is less than window
// old, instead of reading the form from Cvent again: a form open reuses
// another's read, and a submission the read of the form it was opened
// from. Each read from Cvent is kept for the next. Zero window, or a nil
// cache, reads Cvent every time.
func (t *Tickets) WithFormReuse(cache FormCache, window time.Duration) *Tickets {
	t.cache, t.reuse = cache, window
	return t
}

// storedForm is a form read as kept in the cache.
type storedForm struct {
	Event     cvent.Event              `json:"event"`
	Types     []cvent.RegistrationType `json:"types"`
	Items     []cvent.AdmissionItem    `json:"items"`
	Fees      []cvent.FeeItem          `json:"fees"`
	Questions []cvent.Question         `json:"questions"`
}

// recent returns the event's form read kept in the cache, when it began less
// than the reuse window ago, or nil. A read that cannot be loaded or decoded
// is not used: the form is then read from Cvent.
func (t *Tickets) recent(ctx context.Context, cventEventID string) *cventData {
	if t.cache == nil || t.reuse <= 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, formCacheTimeout)
	defer cancel()
	raw, readAt, err := t.cache.LoadForm(ctx, cventEventID)
	if errors.Is(err, attempts.ErrNotFound) {
		return nil
	}
	if err != nil {
		slog.WarnContext(ctx, "kept form read not loaded; reading the form from Cvent", "cvent_event_id", cventEventID, log.ErrKey, err)
		return nil
	}
	// A read from another replica's clock a little ahead is still recent.
	if age := t.now().Sub(readAt); age >= t.reuse || age <= -t.reuse {
		return nil
	}
	d, err := decodeForm(raw)
	if err == nil {
		err = d.checkRead()
	}
	if err != nil {
		slog.WarnContext(ctx, "kept form read not usable; reading the form from Cvent", "cvent_event_id", cventEventID, log.ErrKey, err)
		return nil
	}
	return d
}

// remember keeps d, a read from Cvent begun at readAt, for the next form open
// or submission. It is best effort: a read not kept is read again next time.
func (t *Tickets) remember(ctx context.Context, cventEventID string, d *cventData, readAt time.Time) {
	if t.cache == nil || t.reuse <= 0 {
		return
	}
	raw, err := encodeForm(d)
	if err == nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), formCacheTimeout)
		defer cancel()
		err = t.cache.SaveForm(ctx, cventEventID, raw, readAt)
	}
	if err != nil {
		slog.WarnContext(ctx, "form read not kept for reuse", "cvent_event_id", cventEventID, log.ErrKey, err)
	}
}

// Forget drops the event's kept form read, so the next form open or
// submission reads Cvent: Cvent refused a write built from it, which a
// change in Cvent since the read could explain.
func (t *Tickets) Forget(ctx context.Context, cventEventID string) {
	if t == nil || t.cache == nil || t.reuse <= 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), formCacheTimeout)
	defer cancel()
	if err := t.cache.ForgetForm(ctx, cventEventID); err != nil {
		slog.WarnContext(ctx, "kept form read not dropped", "cvent_event_id", cventEventID, log.ErrKey, err)
	}
}

func encodeForm(d *cventData) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	// The form does not use the description, which could make the record too
	// large to keep.
	event := *d.event
	event.Description = ""
	if err := json.NewEncoder(zw).Encode(storedForm{Event: event, Types: d.types, Items: d.items, Fees: d.fees,
		Questions: d.questions}); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func decodeForm(raw []byte) (*cventData, error) {
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	plain, err := io.ReadAll(io.LimitReader(zr, maxFormReadDecoded+1))
	if err != nil {
		return nil, err
	}
	if len(plain) > maxFormReadDecoded {
		return nil, errors.New("kept form read too large")
	}
	var f storedForm
	if err := json.Unmarshal(plain, &f); err != nil {
		return nil, err
	}
	if f.Event.ID == "" {
		return nil, errors.New("kept form read has no event")
	}
	return &cventData{event: &f.Event, types: f.Types, items: f.Items, fees: f.Fees, questions: f.Questions}, nil
}
