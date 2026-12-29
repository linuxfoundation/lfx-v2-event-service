// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package companycodes

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/confirmation"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// A company may email an event's registration link without a code (#170),
// under the same rules as a code share. A share is kept under keyed hashes of
// the company, the event and the address. It holds no use and no discount.
const (
	eventSharePrefix   = "eventshare."
	eventShareOpPrefix = "eventshareop."
	maxSlugBytes       = 200
)

// eventSlug is a page slug that can go in a registration link.
var eventSlug = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// EventShareRequest is an event to share. Principal is the sharer's, from
// their token, and SenderName their name. EventSlug may be empty.
type EventShareRequest struct {
	EventUID, CompanyUID, EventSlug       string
	IdempotencyKey, Principal, SenderName string
	Emails                                []string
	Message                               string
}

// shareReads is how many share records are read at once.
const shareReads = 16

// EventShareCount is how many addresses a company shared an event with.
type EventShareCount struct {
	EventUID    string
	SharedCount int
}

func (s *Store) companyKey(companyUID string) string {
	return s.sealer.Hash("company", companyUID)[:32]
}

// eventShareContext is what an event share's sealed values are bound to.
func eventShareContext(companyUID, eventUID string) string {
	return "eventshare/" + companyUID + "/" + eventUID
}

// ShareEvent emails an event's registration link to each recipient on the
// company's domains. The same Idempotency-Key and request send nothing twice.
// It answers the same whether or not an address has an LFX account.
func (s *Sharing) ShareEvent(ctx context.Context, req EventShareRequest) (*ShareResult, error) {
	eventUID, cventID, err := s.codes.event(req.EventUID)
	if err != nil {
		return nil, err
	}
	message, ok := cleanMessage(req.Message)
	if !ok || req.IdempotencyKey == "" || req.Principal == "" || !companyUID.MatchString(req.CompanyUID) ||
		len(req.Emails) == 0 || len(req.Emails) > MaxRecipients ||
		(req.EventSlug != "" && (len(req.EventSlug) > maxSlugBytes || !eventSlug.MatchString(req.EventSlug))) {
		return nil, ErrInvalid
	}
	if s.cfg.RegisterBaseURL == "" {
		slog.ErrorContext(ctx, "event not shared: no registration site is configured", "event_uid", eventUID)
		return nil, ErrUnavailable
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shareBudget)
	defer cancel()

	emails := distinctEmails(req.Emails)
	store := s.codes.store
	body, err := json.Marshal([]any{emails, message, req.EventSlug})
	if err != nil {
		return nil, err
	}
	fingerprint := store.sealer.Hash("share_request", string(body))
	opKey := eventShareOpPrefix +
		store.sealer.Hash("event_share_op", eventUID, req.CompanyUID, req.Principal, req.IdempotencyKey)[:32]
	sealAs := eventShareContext(req.CompanyUID, eventUID) + "/recipient"

	op := &shareOp{}
	_, found, err := store.getJSON(ctx, opKey, op)
	if err != nil {
		return nil, unavailable(ctx, "event share not read", "", err)
	}
	var event *cvent.Event
	if !found {
		name, items, err := s.recipients(ctx, req.CompanyUID, "", sealAs, emails)
		if err != nil {
			return nil, err
		}
		// The request keeps the event's end, for retention when Cvent can no
		// longer be read.
		if event, err = s.sharedEvent(ctx, eventUID, cventID); err != nil {
			return nil, err
		}
		op = &shareOp{EventUID: eventUID, Fingerprint: fingerprint, Items: items, CventEventID: cventID,
			End: event.EndDate, CreatedAt: s.codes.now().UTC(), CompanyName: truncate(name, maxNameRunes)}
		created, err := store.createJSON(ctx, opKey, op)
		if err != nil {
			return nil, unavailable(ctx, "event share not recorded", "", err)
		}
		if !created {
			// Another request with this key got there first.
			op = &shareOp{}
			if _, found, err = store.getJSON(ctx, opKey, op); err != nil || !found {
				return nil, unavailable(ctx, "event share not read", "", err)
			}
		}
	}
	if op.Fingerprint != fingerprint {
		return nil, ErrConflict
	}
	if slices.ContainsFunc(op.Items, func(i shareItem) bool { return i.State == itemNew }) {
		// The request's retention and history are of the Cvent event it was
		// made for: one since remapped is not sent for another.
		if !cvent.SameID(op.CventEventID, cventID) {
			return nil, ErrNotAvailable
		}
		if event == nil {
			if event, err = s.sharedEvent(ctx, eventUID, cventID); err != nil {
				return nil, err
			}
		}
		// An event since postponed keeps the request as long as the shares it
		// is about to make.
		if err := updateJSON(ctx, store, opKey, func(o *shareOp) bool {
			if !endsAfter(event.EndDate, o.End) {
				return false
			}
			o.End = event.EndDate
			return true
		}); err != nil {
			return nil, unavailable(ctx, "event share not recorded", "", err)
		}
		req.EventUID, req.Message = eventUID, message
		if err := s.sendEvent(ctx, req, event, cventID, opKey, op); err != nil {
			return nil, err
		}
		op = &shareOp{}
		if _, found, err = store.getJSON(ctx, opKey, op); err != nil || !found {
			return nil, unavailable(ctx, "event share not read", "", err)
		}
	}
	return s.result(ctx, "", sealAs, op)
}

// endsAfter reports that the end date to is readable and later than from, or
// that from is not readable.
func endsAfter(to, from string) bool {
	end, err := time.Parse(time.RFC3339, to)
	if err != nil {
		return false
	}
	kept, err := time.Parse(time.RFC3339, from)
	return err != nil || end.After(kept)
}

// sharedEvent reads the event to be shared. As for a new code, an event that is
// not configured is shared only while Cvent says it is Active.
func (s *Sharing) sharedEvent(ctx context.Context, eventUID, cventID string) (*cvent.Event, error) {
	event, err := s.codes.cvent.GetEvent(ctx, cventID)
	if err != nil {
		logCvent(ctx, "event share: event not read", "", err)
		if cvent.IsReason(err, cvent.ReasonNotFound) {
			return nil, ErrNotAvailable
		}
		return nil, ErrUnavailable
	}
	if _, configured := s.codes.events.ServedAs(eventUID); !configured && event.Status != cvent.EventStatusActive {
		return nil, ErrNotAvailable
	}
	return event, nil
}

// sendEvent sends the request's unsent recipients one at a time. req holds the
// event's own UID and the cleaned message.
func (s *Sharing) sendEvent(ctx context.Context, req EventShareRequest, event *cvent.Event, cventID, opKey string,
	op *shareOp,
) error {
	store := s.codes.store
	sender := truncate(strings.Join(strings.Fields(req.SenderName), " "), maxSenderRunes)
	if sender == "" {
		sender = "A colleague"
	}
	page := req.EventSlug
	if page == "" {
		page = req.EventUID
	}
	mail, err := confirmation.EventShareMessage(event, confirmation.EventShare{
		SenderName: sender, CompanyName: op.CompanyName, Message: req.Message,
		RegisterURL: s.cfg.RegisterBaseURL + "/events/" + url.PathEscape(page) + "/register",
	})
	if err != nil {
		return unavailable(ctx, "event share email not rendered", "", err)
	}
	mail.From, mail.FromName, mail.ReplyTo = s.cfg.From, s.cfg.FromName, s.cfg.ReplyTo

	sealAs := eventShareContext(req.CompanyUID, req.EventUID)
	for i, item := range op.Items {
		if item.State != itemNew {
			continue
		}
		email, err := store.sealer.Open(item.Email, sealAs+"/recipient")
		if err != nil {
			return unavailable(ctx, "event share cannot be opened", "", err)
		}
		shareKey := eventSharePrefix + store.companyKey(req.CompanyUID) + "." + store.eventKey(req.EventUID) +
			"." + store.emailKey(email)
		share := &shareRecord{Version: 1, EventUID: req.EventUID, CventEventID: cventID,
			SentAt: s.codes.now().UTC(), Start: event.StartDate, End: event.EndDate}
		if share.Email, err = store.sealer.Seal(email, sealAs+"/share/email"); err == nil {
			share.SentByName, err = store.sealer.Seal(sender, sealAs+"/share/sender")
		}
		if err == nil && req.Message != "" {
			share.Message, err = store.sealer.Seal(req.Message, sealAs+"/share/message")
		}
		if err == nil {
			err = s.startShare(ctx, shareKey, share)
		}
		if err == nil {
			err = s.markSending(ctx, shareKey)
		}
		if err != nil {
			return unavailable(ctx, "event share not recorded", "", err)
		}
		finish := func(delivered bool) {
			if err := s.finishShare(context.WithoutCancel(ctx), shareKey, share, delivered); err != nil {
				slog.WarnContext(ctx, "event share outcome not recorded", "event_uid", req.EventUID, log.ErrKey, err)
			}
		}
		mail.To = email
		if err := s.sendClaimed(ctx, "", opKey, i, mail, finish); err != nil {
			return err
		}
	}
	return nil
}

// shownShares reads the shares under a key filter that were or may have been
// sent.
func (s *Sharing) shownShares(ctx context.Context, filter string) ([]shareRecord, error) {
	store := s.codes.store
	keys, err := store.keys(ctx, filter)
	if err != nil {
		return nil, unavailable(ctx, "event shares not listed", "", err)
	}
	// One read per recipient, several at a time.
	records := make([]*shareRecord, len(keys))
	group, gctx := errgroup.WithContext(ctx)
	group.SetLimit(shareReads)
	for i, key := range keys {
		group.Go(func() error {
			var share shareRecord
			_, found, err := store.getJSON(gctx, key, &share)
			if err == nil && found && share.shown() {
				records[i] = &share
			}
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return nil, unavailable(ctx, "event share not read", "", err)
	}
	var out []shareRecord
	for _, share := range records {
		if share != nil {
			out = append(out, *share)
		}
	}
	return out, nil
}

// EventHistory lists who a company shared an event with, newest first.
func (s *Sharing) EventHistory(ctx context.Context, eventKey, company string) ([]*Share, error) {
	// An event no longer shared, such as one that has closed, is still read.
	eventUID, _, err := s.codes.recordsOf(eventKey)
	if err != nil {
		return nil, err
	}
	store := s.codes.store
	records, err := s.shownShares(ctx, eventSharePrefix+store.companyKey(company)+"."+store.eventKey(eventUID)+".*")
	if err != nil {
		return nil, err
	}
	sealAs := eventShareContext(company, eventUID)
	out := []*Share{}
	for _, share := range records {
		email, emailErr := store.sealer.Open(share.Email, sealAs+"/share/email")
		sender, senderErr := store.sealer.Open(share.SentByName, sealAs+"/share/sender")
		if err := errors.Join(emailErr, senderErr); err != nil {
			slog.ErrorContext(ctx, "event share cannot be opened", "event_uid", eventUID)
			continue
		}
		out = append(out, &Share{Email: email, SentByName: sender, SentAt: share.SentAt})
	}
	slices.SortFunc(out, func(a, b *Share) int { return b.SentAt.Compare(a.SentAt) })
	return out, nil
}

// CompanyEventShares counts the addresses a company shared each event with,
// from the event counters. While nothing can be shared it answers
// ErrNotAvailable, so a client offers no share.
func (s *Sharing) CompanyEventShares(ctx context.Context, company string) ([]EventShareCount, error) {
	if s.cfg.RegisterBaseURL == "" {
		return nil, ErrNotAvailable
	}
	store := s.codes.store
	if err := store.backfillCounters(ctx, company); err != nil {
		return nil, unavailable(ctx, "event shares not counted", "", err)
	}
	keys, err := store.keys(ctx, counterPrefix+store.companyKey(company)+".>")
	if err != nil {
		return nil, unavailable(ctx, "event shares not listed", "", err)
	}
	counted := map[string]int{}
	for _, key := range keys {
		var counter shareCounter
		if _, _, err := store.getJSON(ctx, key, &counter); err != nil {
			return nil, unavailable(ctx, "event shares not read", "", err)
		}
		if len(counter.Shared) > 0 {
			counted[counter.EventUID] += len(counter.Shared)
		}
	}
	out := make([]EventShareCount, 0, len(counted))
	for event, count := range counted {
		out = append(out, EventShareCount{EventUID: event, SharedCount: count})
	}
	slices.SortFunc(out, func(a, b EventShareCount) int { return strings.Compare(a.EventUID, b.EventUID) })
	return out, nil
}
