// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package companycodes

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// A code's last day is moved later (#173), so a company keeps using its one
// code, an expired one included.

// expiryOpPrefix records each request to move a code's last day, so its key
// is not reused for another.
const expiryOpPrefix = "expop."

var (
	// ErrNotLater means the date asked for is not after the code's.
	ErrNotLater = errors.New("the expiry of a company code only moves later")
	// ErrAfterEventEnd means the date asked for is past the event's last day.
	ErrAfterEventEnd = errors.New("the expiry is after the event ends")
)

// ExpiryRequest moves a code's last day to ExpiresOn (YYYY-MM-DD). Principal
// is the issuer's, from their token.
type ExpiryRequest struct {
	EventUID, UID             string
	IdempotencyKey, Principal string
	ExpiresOn                 string
}

// ExtendExpiry moves a ready code's last day later, in Cvent and then in its
// record. The same Idempotency-Key and request change nothing twice; one that
// did not finish may be sent again.
func (c *Codes) ExtendExpiry(ctx context.Context, req ExpiryRequest) (*Code, error) {
	eventUID, cventID, err := c.recordsOf(req.EventUID)
	if err != nil {
		return nil, err
	}
	if !cvent.IsID(req.UID) {
		return nil, ErrNotFound
	}
	if _, err := time.Parse(time.DateOnly, req.ExpiresOn); err != nil ||
		req.IdempotencyKey == "" || req.Principal == "" {
		return nil, ErrInvalid
	}
	uid := strings.ToLower(req.UID)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), createTimeout)
	defer cancel()

	// The claim adding uses takes: each replaces the whole discount in Cvent.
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

	opKey := expiryOpPrefix + c.store.sealer.Hash("expiry_op", eventUID, uid, req.Principal, req.IdempotencyKey)[:32]
	fingerprint := c.store.sealer.Hash("expiry_request", req.ExpiresOn)
	op := &capacityOp{}
	_, found, err := c.store.getJSON(ctx, opKey, op)
	if err != nil {
		return nil, unavailable(ctx, "company code request not read", uid, err)
	}
	switch {
	case found && op.Fingerprint != fingerprint:
		return nil, ErrConflict
	// Done, or passed since by a later date.
	case found && (op.Done || r.ExpiresOn >= req.ExpiresOn):
		return c.open(r)
	}
	// Checked again for a request that did not finish: the date may have
	// passed since.
	switch {
	// Cvent may hold an unfinished extension's date, which it is never moved
	// back from: an earlier one would be recorded and not be what works.
	case req.ExpiresOn <= r.ExpiresOn, req.ExpiresOn < r.ExtendingTo:
		return nil, ErrNotLater
	case req.ExpiresOn < today(c.now(), r.Timezone):
		return nil, ErrInvalid
	}

	// Held for every extension: a code live now may expire before the date is
	// kept, and a create must not slip in between.
	release, err := c.claimCompany(ctx, eventUID, r.CompanyUID, uid)
	if err != nil {
		return nil, err
	}
	defer release()
	// A code made live again must be the company's only one. One already live
	// is not held back by another issued before that was enforced.
	if !r.Active || r.ExpiresOn < today(c.now(), r.Timezone) {
		if err := c.checkNoLiveCode(ctx, eventUID, r.CompanyUID, uid); err != nil {
			return nil, err
		}
	}
	if err := c.checkEventEnd(ctx, r, cventID, req.ExpiresOn); err != nil {
		return nil, err
	}
	if !found {
		if _, err := c.store.createJSON(ctx, opKey, &capacityOp{CodeUID: uid, Fingerprint: fingerprint}); err != nil {
			return nil, unavailable(ctx, "company code request not recorded", uid, err)
		}
	}

	code, err := c.store.sealer.Open(r.Code, r.UID+"/code")
	if err != nil {
		return nil, unavailable(ctx, "company code cannot be opened", uid, err)
	}
	discount := discountOf(r, code)
	discount.EffectiveTo = req.ExpiresOn
	// Kept before Cvent is written: whatever becomes of this request, the
	// company is not given a second code while this one may work.
	unfinished := r.ExtendingTo
	if err := c.setExtending(ctx, key, req.ExpiresOn); err != nil {
		return nil, unavailable(ctx, "company code not recorded", uid, err)
	}
	active, err := c.cvent.ExtendDiscountExpiry(ctx, r.DiscountID, discount)
	if err != nil {
		logCvent(ctx, "company code expiry not moved", uid, err)
		mapped := updateError(err)
		// Refused for good on a request never sent before: Cvent did not move
		// it, and whatever an earlier one left unfinished stands. A request
		// sent again keeps its date, which the first sending may have moved.
		if !found && (errors.Is(mapped, ErrInvalid) || errors.Is(mapped, ErrNotFound)) {
			c.forgetExtension(ctx, key, opKey, unfinished, uid)
		}
		return nil, mapped
	}
	if err := c.relink(ctx, r); err != nil {
		return nil, err
	}
	r, err = c.store.update(ctx, key, func(current *record) bool {
		if current.ExpiresOn >= req.ExpiresOn {
			return false
		}
		current.ExtendingTo = ""
		current.ExpiresOn, current.UpdatedAt = req.ExpiresOn, c.now().UTC()
		// The use count cleared this when the code expired.
		current.Active = active == nil || *active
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
	slog.InfoContext(ctx, "company code expiry moved", "code_uid", uid, "event_uid", r.EventUID)
	return c.open(r)
}

// forgetExtension drops a refused request, so that sending it again is a
// first sending, and puts back the date left unfinished before it.
func (c *Codes) forgetExtension(ctx context.Context, key, opKey, unfinished, uid string) {
	err := c.store.kv.Purge(ctx, opKey)
	if err == nil {
		err = c.setExtending(ctx, key, unfinished)
	}
	if err != nil {
		slog.WarnContext(ctx, "company code not recorded", "code_uid", uid, log.ErrKey, err)
	}
}

func (c *Codes) setExtending(ctx context.Context, key, date string) error {
	_, err := c.store.update(ctx, key, func(r *record) bool {
		if r.ExtendingTo == date {
			return false
		}
		r.ExtendingTo = date
		return true
	})
	return err
}

// checkEventEnd refuses a date past the last day of the code's event, in the
// event's time zone, and, as checkStillIssued does, an event not configured
// that codes are no longer issued on. An event whose end cannot be read is
// not guessed at.
func (c *Codes) checkEventEnd(ctx context.Context, r *record, cventID, expiresOn string) error {
	_, configured := c.events.ServedAs(r.EventUID)
	if !configured && !cvent.SameID(cventID, r.CventEventID) {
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
	if !configured && event.Status != cvent.EventStatusActive {
		return ErrNotAvailable
	}
	end, err := time.Parse(time.RFC3339, event.EndDate)
	if err != nil {
		slog.WarnContext(ctx, "company code event has no readable end", "code_uid", r.UID)
		return ErrUnavailable
	}
	if expiresOn > today(end, event.Timezone) {
		return ErrAfterEventEnd
	}
	return nil
}
