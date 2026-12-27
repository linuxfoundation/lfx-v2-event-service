// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package companycodes

import (
	"context"
	"errors"
	"slices"
	"strings"
)

// A share is marked Registered when someone registers here with the code and
// the address it was shared with. Registrations made on Cvent's own pages are
// not seen: order lines carry no address.

// RegistrationStates says what became of a registration made here.
type RegistrationStates interface {
	// RegistrationState reports whether the registration is confirmed, and
	// whether it is over and will never be.
	RegistrationState(ctx context.Context, uid string) (confirmed, over bool, err error)
}

// WithRegistrationStates lets the use count settle shares whose registration
// was not confirmed when made.
func (c *Codes) WithRegistrationStates(states RegistrationStates) *Codes {
	c.registrations = states
	return c
}

// Redeemed records that email registered for the event with code, when that
// code was shared with it. A registration not yet confirmed is remembered for
// the use count to settle.
func (c *Codes) Redeemed(ctx context.Context, eventUID, code, email, registrationUID string, confirmed bool) error {
	store := c.store
	if code == "" || normalizeEmail(email) == "" {
		return nil
	}
	// A registration names the event as it was asked for, which may be an
	// alias of the key its codes are kept under.
	if canonical, _, err := c.recordsOf(eventUID); err == nil {
		eventUID = canonical
	}
	keys, err := store.keys(ctx, sharePrefix+store.emailKey(email)+"."+store.eventKey(eventUID)+".*")
	if err != nil {
		return err
	}
	for _, key := range keys {
		uid := key[strings.LastIndexByte(key, '.')+1:]
		r, _, err := store.get(ctx, store.recordKey(eventUID, uid))
		if err != nil {
			return err
		}
		if r == nil {
			continue
		}
		shared, err := store.sealer.Open(r.Code, r.UID+"/code")
		if err != nil || !strings.EqualFold(shared, code) {
			continue
		}
		if confirmed {
			return c.markRegistered(ctx, key)
		}
		return updateJSON(ctx, store, key, func(s *shareRecord) bool {
			if !s.RegisteredAt.IsZero() {
				return false
			}
			s.RegistrationUID = registrationUID
			return true
		})
	}
	return nil
}

func (c *Codes) markRegistered(ctx context.Context, shareKey string) error {
	store := c.store
	var share shareRecord
	if _, found, err := store.getJSON(ctx, shareKey, &share); err != nil || !found {
		return err
	}
	emailKey, _, _ := strings.Cut(strings.TrimPrefix(shareKey, sharePrefix), ".")
	// The code first: a failure between the two is retried, as the share does
	// not yet say Registered.
	if _, err := store.update(ctx, store.recordKey(share.EventUID, share.CodeUID), func(r *record) bool {
		if slices.Contains(r.RegisteredTo, emailKey) || (!slices.Contains(r.SharedTo, emailKey) && r.Sending[emailKey] == 0) {
			return false
		}
		r.RegisteredTo = append(r.RegisteredTo, emailKey)
		return true
	}); err != nil {
		return err
	}
	return updateJSON(ctx, store, shareKey, func(s *shareRecord) bool {
		if !s.RegisteredAt.IsZero() {
			return false
		}
		s.RegisteredAt, s.RegistrationUID = c.now().UTC(), ""
		return true
	})
}

// settleRedemptions marks the shares whose registration has been confirmed
// since, from the service's own records: it calls nothing on Cvent.
func (c *Codes) settleRedemptions(ctx context.Context) error {
	if c.registrations == nil {
		return nil
	}
	keys, err := c.store.keys(ctx, sharePrefix+">")
	if err != nil {
		return err
	}
	var errs []error
	for _, key := range keys {
		var share shareRecord
		_, found, err := c.store.getJSON(ctx, key, &share)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !found || share.RegistrationUID == "" || !share.RegisteredAt.IsZero() {
			continue
		}
		confirmed, over, err := c.registrations.RegistrationState(ctx, share.RegistrationUID)
		switch {
		case err != nil:
			errs = append(errs, err)
		case confirmed:
			errs = append(errs, c.markRegistered(ctx, key))
		case over:
			errs = append(errs, updateJSON(ctx, c.store, key, func(s *shareRecord) bool {
				// A registration made since is left pending.
				if s.RegistrationUID != share.RegistrationUID {
					return false
				}
				s.RegistrationUID = ""
				return true
			}))
		}
	}
	return errors.Join(errs...)
}
