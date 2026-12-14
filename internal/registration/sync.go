// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/webhook"
)

// EventAttendees lists an event's accepted attendees, for the daily sync.
type EventAttendees interface {
	ListEventAttendees(ctx context.Context, eventID string) ([]cvent.Attendee, error)
}

// SyncClaims shares between replicas which of them syncs an event.
type SyncClaims interface {
	ClaimEventSync(ctx context.Context, cventEventID string, every time.Duration) (bool, error)
}

// WithCventSync turns on the daily sync of registrations made in Cvent,
// the fallback for webhooks Cvent did not send (see "Missed-webhook sync"
// in docs/registration-contract-decisions.md).
func WithCventSync(attendees EventAttendees, claims SyncClaims) Option {
	return func(r *Registrar) { r.attendees, r.syncClaims = attendees, claims }
}

// syncClaimInterval is how long after one replica synced an event another
// may sync it again. It is shorter than the daily scan, so the event is
// synced once a day even when the replicas' scans drift.
const syncClaimInterval = 20 * time.Hour

// syncMessage is the type given to the work a sync finds, for the link it
// shares with webhooks: neither a check-in nor a cancellation.
const syncMessage = "LFXDailySync"

// SyncCventRegistrations is the fallback for Cvent webhooks that never
// arrived: once a day, one replica lists each configured event's accepted
// attendees and links those no LFX record holds, as a webhook would have.
// An event is synced while its Cvent event is configured for exactly one
// LFX event, native registration on or not, until a week after it ends,
// like the daily check of confirmed registrations. The list carries each
// attendee's contact, so only an attendee whose contact carries an LFID and
// that no record holds is read: the attendee and its contact, as for a
// webhook. Nothing is written to Cvent. It stops while Cvent's daily quota is
// exhausted, and an event whose sync fails waits for the next day.
func (r *Registrar) SyncCventRegistrations(ctx context.Context) error {
	if r.attendees == nil {
		return nil
	}
	var errs []error
	for _, e := range r.tickets.events.CventEvents() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if r.paused() {
			break
		}
		eventUID, ok := r.tickets.events.EventForCvent(e.CventEventID)
		if !ok {
			// Linking needs the one LFX event the Cvent event belongs to.
			continue
		}
		// An alias's Cvent event is synced, logged and reported under the
		// event it names.
		ok, err := r.syncClaims.ClaimEventSync(ctx, e.CventEventID, syncClaimInterval)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !ok {
			continue
		}
		if err := r.syncEvent(ctx, eventUID, e.CventEventID); err != nil {
			if r.quotaExhausted(ctx, err) || errors.Is(err, ErrQuotaPaused) {
				break
			}
			errs = append(errs, fmt.Errorf("syncing event %s: %w", eventUID, err))
		}
	}
	return errors.Join(errs...)
}

// syncCounts are what one event's sync found, for its log line.
type syncCounts struct {
	listed, held, guest, noLFID, linked, duplicate, external, failed int
}

func (r *Registrar) syncEvent(ctx context.Context, eventUID, cventEventID string) error {
	listed, ended, err := r.listForSync(ctx, cventEventID)
	if notFound(err) {
		// A configured Cvent event that is gone or mistyped: the
		// configuration is wrong, not the sync, so it is not retried as a
		// failure every day.
		slog.WarnContext(ctx, "cvent registrations not synced: cvent does not find the event",
			"event_uid", eventUID)
		return nil
	}
	if err != nil || ended {
		return err
	}
	c := syncCounts{listed: len(listed)}
	failures := 0
	for _, at := range listed {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if at.Guest {
			// Never linked, and Cvent lists a guest's contact without its
			// sourceId anyway.
			c.guest++
			continue
		}
		if !isLFID(at.ContactSourceID) {
			// Not linkable, so not worth a read.
			c.noLFID++
			continue
		}
		held, err := r.heldHere(ctx, at.ID)
		if err != nil {
			return err
		}
		if held {
			c.held++
			continue
		}
		outcome, err := r.handleExternal(ctx, webhook.Item{Type: syncMessage, AttendeeID: at.ID, EventID: cventEventID})
		switch {
		case err == nil:
			failures = 0
		case r.quotaExhausted(ctx, err), errors.Is(err, ErrQuotaPaused):
			r.logSync(ctx, eventUID, c)
			return err
		default:
			// A stale read or an attendee Cvent shows no longer is tried
			// again the next day.
			c.failed++
			if failures++; failures >= reconcileMaxFailures {
				r.logSync(ctx, eventUID, c)
				return fmt.Errorf("sync stopped after %d failed links in a row: %w", failures, err)
			}
			continue
		}
		switch outcome {
		case WebhookLinked:
			c.linked++
		case WebhookDuplicate:
			c.duplicate++
		default:
			c.external++
		}
	}
	r.logSync(ctx, eventUID, c)
	return nil
}

// listForSync reads whether the event ended and, if not, its accepted
// attendees: the sync's own Cvent calls, counted together.
func (r *Registrar) listForSync(ctx context.Context, cventEventID string) ([]cvent.Attendee, bool, error) {
	ctx, done := r.metrics.measure(ctx, opCventSync)
	defer done()
	ended, err := r.eventEnded(ctx, cventEventID)
	if err != nil || ended {
		return nil, ended, err
	}
	listed, err := r.attendees.ListEventAttendees(ctx, cventEventID)
	return listed, false, err
}

// heldHere reports whether an LFX record holds the attendee: one made here,
// or one already linked. A cancelled one does not, so an attendee reinstated
// in Cvent is linked again, as a webhook would.
func (r *Registrar) heldHere(ctx context.Context, attendeeID string) (bool, error) {
	a, err := r.store.ByAttendee(ctx, attendeeID)
	switch {
	case errors.Is(err, attempts.ErrNotFound):
		return false, nil
	case err != nil:
		return false, err
	}
	return a.State != attempts.StateCancelled, nil
}

func (r *Registrar) logSync(ctx context.Context, eventUID string, c syncCounts) {
	slog.InfoContext(ctx, "cvent registrations synced", "event_uid", eventUID,
		"listed", c.listed, "held", c.held, "guest", c.guest, "no_lfid", c.noLFID, "linked", c.linked,
		"duplicate", c.duplicate, "external", c.external, "failed", c.failed)
}
