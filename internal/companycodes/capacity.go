// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package companycodes

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// Uses are added to a company's code by raising its capacity (#170): a
// company has one code per event, so it is not issued a second.

const (
	// capacityOpPrefix records each request to add uses, so its key is not
	// reused for another.
	capacityOpPrefix = "capop."
	// capacityLease lets one request at a time write a code's capacity, so a
	// smaller one cannot overtake a larger one in Cvent. It is past
	// createTimeout.
	capacityLease = createTimeout + 10*time.Second
)

var (
	// ErrNotIncreased means the capacity asked for is not above the code's.
	ErrNotIncreased = errors.New("the capacity of a company code only goes up")
	// ErrBelowInUse means the capacity asked for is below what is used or held.
	ErrBelowInUse = errors.New("the capacity is below the uses taken and held")
	// ErrExpired means uses cannot be added to an expired code.
	ErrExpired = errors.New("the company code has expired")
)

// CapacityRequest raises a code's capacity to Capacity. Principal is the
// issuer's, from their token.
type CapacityRequest struct {
	EventUID, UID             string
	IdempotencyKey, Principal string
	Capacity                  int
}

type capacityOp struct {
	CodeUID     string `json:"code_uid"`
	Fingerprint string `json:"fingerprint"`
	Done        bool   `json:"done,omitempty"`
}

// RaiseCapacity raises a ready code's capacity in Cvent and then in its
// record. The same Idempotency-Key and request raise nothing twice; one that
// did not finish may be sent again.
func (c *Codes) RaiseCapacity(ctx context.Context, req CapacityRequest) (*Code, error) {
	eventUID, cventID, err := c.recordsOf(req.EventUID)
	if err != nil {
		return nil, err
	}
	if !cvent.IsID(req.UID) {
		return nil, ErrNotFound
	}
	if req.IdempotencyKey == "" || req.Principal == "" || req.Capacity < 1 || req.Capacity > cvent.MaxDiscountCapacity {
		return nil, ErrInvalid
	}
	uid := strings.ToLower(req.UID)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), createTimeout)
	defer cancel()

	// Claimed before the record is read, so what is checked is what is written.
	claimed := c.now()
	claim, err := c.store.claimCount(ctx, "capacity/"+uid, claimed, claimed.Add(capacityLease))
	if err != nil {
		return nil, unavailable(ctx, "company code not claimed", uid, err)
	}
	if claim == nil {
		return nil, ErrUnavailable
	}
	defer func() {
		if err := claim.renew(context.WithoutCancel(ctx), c.now()); err != nil {
			slog.WarnContext(ctx, "company code claim not released", "code_uid", uid, log.ErrKey, err)
		}
	}()

	key := c.store.recordKey(eventUID, uid)
	r, _, err := c.store.get(ctx, key)
	if err != nil {
		return nil, unavailable(ctx, "company code not read", uid, err)
	}
	if r == nil || r.State != stateReady {
		return nil, ErrNotFound
	}

	opKey := capacityOpPrefix + c.store.sealer.Hash("capacity_op", eventUID, uid, req.Principal, req.IdempotencyKey)[:32]
	fingerprint := c.store.sealer.Hash("capacity_request", strconv.Itoa(req.Capacity))
	op := &capacityOp{}
	_, found, err := c.store.getJSON(ctx, opKey, op)
	if err != nil {
		return nil, unavailable(ctx, "company code request not read", uid, err)
	}
	switch {
	case found && op.Fingerprint != fingerprint:
		return nil, ErrConflict
	// Done, or passed since by a larger request.
	case found && (op.Done || r.Capacity >= req.Capacity):
		return c.open(r)
	}
	// Checked again for a request that did not finish: the code may have
	// expired since.
	if err := c.checkCapacity(r, req.Capacity); err != nil {
		return nil, err
	}
	if !found {
		if _, err := c.store.createJSON(ctx, opKey, &capacityOp{CodeUID: uid, Fingerprint: fingerprint}); err != nil {
			return nil, unavailable(ctx, "company code request not recorded", uid, err)
		}
	}

	if err := c.checkStillIssued(ctx, r, cventID); err != nil {
		return nil, err
	}
	code, err := c.store.sealer.Open(r.Code, r.UID+"/code")
	if err != nil {
		return nil, unavailable(ctx, "company code cannot be opened", uid, err)
	}
	discount := discountOf(r, code)
	discount.Capacity = req.Capacity
	if err := c.cvent.RaiseDiscountCapacity(ctx, r.DiscountID, discount); err != nil {
		logCvent(ctx, "company code capacity not raised", uid, err)
		return nil, updateError(err)
	}
	if err := c.relink(ctx, r); err != nil {
		return nil, err
	}
	r, err = c.store.update(ctx, key, func(current *record) bool {
		if current.Capacity >= req.Capacity {
			return false
		}
		current.Capacity, current.UpdatedAt = req.Capacity, c.now().UTC()
		current.Revision++
		return true
	})
	if err != nil {
		return nil, unavailable(ctx, "company code not recorded", uid, err)
	}
	if err := updateJSON(ctx, c.store, opKey, func(op *capacityOp) bool {
		op.Done = true
		return true
	}); err != nil {
		slog.WarnContext(ctx, "company code request not marked done", "code_uid", uid, log.ErrKey, err)
	}
	slog.InfoContext(ctx, "company code capacity raised", "code_uid", uid, "event_uid", r.EventUID)
	return c.open(r)
}

// updateError is what a refused or failed discount update means to the caller.
func updateError(err error) error {
	switch {
	case cvent.IsReason(err, cvent.ReasonRejected), cvent.IsReason(err, cvent.ReasonInvalidInput):
		return ErrInvalid
	case cvent.IsReason(err, cvent.ReasonNotFound):
		return ErrNotFound
	}
	return ErrUnavailable
}

// relink links a code's admission items again after an update: Cvent does not
// say that its update keeps them, and linking again is harmless. Cvent has the
// change by then, so a link it refuses for good, such as one to a removed
// item, does not leave the record behind.
func (c *Codes) relink(ctx context.Context, r *record) error {
	for _, item := range r.AdmissionItemIDs {
		if err := c.cvent.LinkDiscountItem(ctx, r.CventEventID, r.DiscountID, item); err != nil {
			logCvent(ctx, "company code admission item not linked", r.UID, err)
			if !cvent.IsReason(err, cvent.ReasonRejected) && !cvent.IsReason(err, cvent.ReasonInvalidInput) &&
				!cvent.IsReason(err, cvent.ReasonNotFound) {
				return ErrUnavailable
			}
		}
	}
	return nil
}

// checkStillIssued refuses to write to an event, not configured, that codes
// are no longer issued on, as replay does for a pending code.
func (c *Codes) checkStillIssued(ctx context.Context, r *record, cventID string) error {
	if _, configured := c.events.ServedAs(r.EventUID); configured {
		return nil
	}
	if !cvent.SameID(cventID, r.CventEventID) {
		return ErrNotAvailable
	}
	event, err := c.cvent.GetEvent(ctx, r.CventEventID)
	if err != nil {
		logCvent(ctx, "company code event not read", r.UID, err)
		if cvent.IsReason(err, cvent.ReasonNotFound) {
			return ErrNotAvailable
		}
		return ErrUnavailable
	}
	if event.Status != cvent.EventStatusActive {
		return ErrNotAvailable
	}
	return nil
}

// checkCapacity refuses a new request that cannot be made of the record.
func (c *Codes) checkCapacity(r *record, capacity int) error {
	now := c.now()
	if r.ExpiresOn < today(now, r.Timezone) {
		return ErrExpired
	}
	// Holds that have lapsed take no use. r is the caller's copy.
	lapse(r, now.UTC())
	if inUse := r.Capacity - usesLeft(r) + outstanding(r); capacity < inUse {
		return ErrBelowInUse
	}
	if capacity <= r.Capacity {
		return ErrNotIncreased
	}
	return nil
}
