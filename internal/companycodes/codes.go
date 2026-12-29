// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package companycodes

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// Errors the API maps to responses. None carries a submitted value or a code.
var (
	// ErrNotAvailable means the event is not one company codes are issued for.
	ErrNotAvailable = errors.New("company codes are not available for this event")
	ErrNotFound     = errors.New("no such company code")
	ErrInvalid      = errors.New("the company code request is not valid")
	// ErrConflict means the Idempotency-Key was used for another request.
	ErrConflict = errors.New("the idempotency key was used for a different request")
	// ErrExists means the company already has a code for the event. It comes
	// as an ExistsError, which names that code.
	ErrExists = errors.New("the company already has a code for this event")
	// ErrUnavailable means Cvent or the store could not complete the call.
	// The same request may be sent again with the same Idempotency-Key.
	ErrUnavailable = errors.New("the company code could not be completed")
)

// ExistsError names the code a company already has for an event.
type ExistsError struct{ UID string }

func (e *ExistsError) Error() string { return ErrExists.Error() }

// Is reports whether target is ErrExists.
func (e *ExistsError) Is(target error) bool { return target == ErrExists }

// Methods a code takes its value off with.
const (
	MethodPercent = "percent"
	MethodAmount  = "amount"
)

const (
	codePrefix = "LFX-"
	// codeAlphabet leaves out 0, O, 1, I and L, which are read for each other.
	codeAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"
	codeRandom   = 14
	hintLength   = 4

	maxNameRunes = 200
	maxItems     = 20
	maxAmount    = 1_000_000

	// createTimeout bounds creating a code, which goes on after the caller
	// leaves so what Cvent did is recorded.
	createTimeout = 60 * time.Second
	// giveUpAfter is how long a code Cvent may have created is looked for
	// before it is given up.
	giveUpAfter = 5 * time.Minute
	// companyLease lets one request at a time give a company a live code for
	// an event. It is past createTimeout.
	companyLease = createTimeout + 10*time.Second
)

// companyUID is a Salesforce account id in its 18-character form, the b2b_org
// uid. It is put in an FGA object and an index tag, so nothing else passes.
var companyUID = regexp.MustCompile(`^[A-Za-z0-9]{18}$`)

// Events says which events are configured, and their Cvent events.
type Events interface {
	ServedAs(key string) (string, bool)
	CventEventID(eventUID string) (string, bool)
}

// Platform names the Cvent event of an LFX event that is not configured, when
// codes may be issued for it. It answers from memory.
type Platform interface {
	ActiveCventEvent(eventUID string) (string, bool)
}

// Cvent is what company codes need of Cvent.
type Cvent interface {
	GetEvent(ctx context.Context, eventID string) (*cvent.Event, error)
	ListAdmissionItems(ctx context.Context, eventID string) ([]cvent.AdmissionItem, error)
	ListFeeItems(ctx context.Context, eventID string) ([]cvent.FeeItem, error)
	CreateDiscount(ctx context.Context, discount cvent.NewDiscount) (string, error)
	RaiseDiscountCapacity(ctx context.Context, discountID string, discount cvent.NewDiscount) error
	ExtendDiscountExpiry(ctx context.Context, discountID string, discount cvent.NewDiscount) (*bool, error)
	LinkDiscountItem(ctx context.Context, eventID, discountID, admissionItemID string) error
	ListDiscountStates(ctx context.Context, eventID string) ([]cvent.DiscountState, error)
	ListDiscountedItems(ctx context.Context, eventID string) ([]cvent.DiscountedItem, error)
}

// Request is a code to issue. CreatedBy is the issuer's principal, from
// their token.
type Request struct {
	EventUID, IdempotencyKey, CreatedBy string
	// CreatedByName is the issuer's name, for staff; it may be empty.
	CreatedByName           string
	CompanyUID, CompanyName string
	EventSlug, EventName    string
	Method                  string
	Value                   float64
	Capacity                int
	ExpiresOn               string
	AdmissionItemIDs        []string
}

// Code is a company code as its issuer and its company's admins read it.
type Code struct {
	UID, EventUID, EventSlug, EventName string
	CompanyUID, CompanyName             string
	Method                              string
	Value                               float64
	Currency                            string
	Capacity, Used                      int
	ExpiresOn                           string
	Active                              bool
	CodeHint                            string
	CreatedAt, UpdatedAt                time.Time
	// Code is the discount code itself: never log it.
	Code string
	// SharedCount is how many addresses the code was shared with.
	SharedCount int
	// IssuedBy and IssuedByName are who issued it, for staff only; empty for
	// codes issued before they were kept.
	IssuedBy, IssuedByName string
}

// Codes issues and reads company codes.
type Codes struct {
	store  *Store
	events Events
	// platform serves events that are not configured; nil serves none.
	platform Platform
	cvent    Cvent
	// registrations settles shares awaiting a confirmation; nil settles none.
	registrations RegistrationStates
	now           func() time.Time
}

// New returns a Codes on the store, calling Cvent with client.
func New(store *Store, events Events, client Cvent) *Codes {
	return &Codes{store: store, events: events, cvent: client, now: time.Now}
}

// today is the date now in the event's time zone, or in UTC when it has none
// Go knows, as registration judges a code's dates.
func today(now time.Time, timezone string) string {
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		loc = time.UTC
	}
	return now.In(loc).Format(time.DateOnly)
}

// WithPlatformEvents also issues codes for events that are not configured,
// those platform names a Cvent event for.
func (c *Codes) WithPlatformEvents(platform Platform) *Codes {
	c.platform = platform
	return c
}

// event returns the event a key is served under and the Cvent event a code is
// created on. A configured key is answered by the configuration alone.
func (c *Codes) event(key string) (string, string, error) {
	if uid, ok := c.events.ServedAs(key); ok {
		cventID, ok := c.events.CventEventID(uid)
		if !ok {
			return "", "", ErrNotAvailable
		}
		return uid, cventID, nil
	}
	if c.platform != nil {
		if cventID, ok := c.platform.ActiveCventEvent(key); ok {
			return key, cventID, nil
		}
	}
	return "", "", ErrNotAvailable
}

// recordsOf returns the event a key's records are kept under, and the Cvent
// event a new code is created on, empty when codes are not issued for the
// event now. Records name their own Cvent event,
// so those of an event no longer issued for, such as one that has closed, are
// still read. A configured event without a Cvent event has none.
func (c *Codes) recordsOf(key string) (string, string, error) {
	eventUID, cventID, err := c.event(key)
	if err == nil {
		return eventUID, cventID, nil
	}
	if _, configured := c.events.ServedAs(key); configured {
		return "", "", err
	}
	return key, "", nil
}

// Create issues a code. The same Idempotency-Key and request return the same
// code; a create whose outcome is unknown is looked up in Cvent and never
// sent again.
func (c *Codes) Create(ctx context.Context, req Request) (*Code, error) {
	eventUID, cventID, err := c.recordsOf(req.EventUID)
	if err != nil {
		return nil, err
	}
	req.EventUID = eventUID
	req.AdmissionItemIDs = slices.Compact(slices.Sorted(slices.Values(req.AdmissionItemIDs)))
	if err := c.check(req); err != nil {
		// No record was made from a request that cannot be a code, so an
		// event codes are not issued for answers as for any request.
		if cventID == "" {
			return nil, ErrNotAvailable
		}
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), createTimeout)
	defer cancel()

	uid := c.store.uid(eventUID, req.CreatedBy, req.IdempotencyKey)
	key := c.store.recordKey(eventUID, uid)
	fingerprint, err := c.fingerprint(req)
	if err != nil {
		return nil, err
	}
	existing, _, err := c.store.get(ctx, key)
	if err != nil {
		return nil, unavailable(ctx, "company code not read", uid, err)
	}
	if existing != nil {
		return c.replay(ctx, key, existing, fingerprint, cventID)
	}
	if cventID == "" {
		return nil, ErrNotAvailable
	}

	event, err := c.cvent.GetEvent(ctx, cventID)
	if err != nil {
		logCvent(ctx, "company code event not read", uid, err)
		return nil, ErrUnavailable
	}
	// The event list is read at intervals: an event not configured that has
	// closed since is refused by what Cvent says now.
	if _, configured := c.events.ServedAs(eventUID); !configured && event.Status != cvent.EventStatusActive {
		return nil, ErrNotAvailable
	}
	// An expired code is refused only for a new request: a replay of one
	// issued before still returns it.
	if req.ExpiresOn < today(c.now(), event.Timezone) {
		return nil, ErrInvalid
	}
	currency, err := c.checkEvent(ctx, cventID, req)
	if err != nil {
		return nil, err
	}
	code, err := newCode()
	if err != nil {
		return nil, unavailable(ctx, "company code not generated", uid, err)
	}
	r, err := c.newRecord(req, uid, cventID, currency, code, fingerprint)
	if err != nil {
		return nil, unavailable(ctx, "company code not sealed", uid, err)
	}
	r.Timezone = event.Timezone
	release, err := c.claimCompany(ctx, eventUID, req.CompanyUID, uid)
	if err != nil {
		return nil, err
	}
	defer release()
	// Read again under the claim: a request with this key may have got there
	// first, and is replayed rather than refused.
	existing, _, err = c.store.get(ctx, key)
	if err != nil {
		return nil, unavailable(ctx, "company code not read", uid, err)
	}
	if existing != nil {
		release()
		return c.replay(ctx, key, existing, fingerprint, cventID)
	}
	if err := c.checkNoLiveCode(ctx, eventUID, req.CompanyUID, uid); err != nil {
		return nil, err
	}
	err = c.store.create(ctx, r)
	// Once recorded the code is seen, so the claim is done with.
	release()
	if errors.Is(err, errExists) {
		// Another request with this key got there first.
		existing, _, err = c.store.get(ctx, key)
		if err != nil || existing == nil {
			return nil, unavailable(ctx, "company code not read", uid, err)
		}
		return c.replay(ctx, key, existing, fingerprint, cventID)
	} else if err != nil {
		return nil, unavailable(ctx, "company code not recorded", uid, err)
	}

	discountID, err := c.cvent.CreateDiscount(ctx, discountOf(r, code))
	switch {
	case err == nil:
		if r, err = c.store.update(ctx, key, func(r *record) bool { r.DiscountID = discountID; return true }); err != nil {
			return nil, unavailable(ctx, "company code not recorded", uid, err)
		}
	case cvent.IsReason(err, cvent.ReasonOutcomeUnknown):
		logCvent(ctx, "company code create outcome unknown", uid, err)
	default:
		// Cvent did not process it, so the key is free again.
		logCvent(ctx, "company code not created", uid, err)
		if rerr := c.store.remove(ctx, key); rerr != nil {
			slog.ErrorContext(ctx, "company code reservation not removed", "code_uid", uid, log.ErrKey, rerr)
		}
		if cvent.IsReason(err, cvent.ReasonRejected) || cvent.IsReason(err, cvent.ReasonInvalidInput) {
			return nil, ErrInvalid
		}
		return nil, ErrUnavailable
	}
	return c.finish(ctx, key, r, nil)
}

// claimCompany holds a company's codes of an event, so two requests cannot
// each give it a live one. release may be called more than once.
func (c *Codes) claimCompany(ctx context.Context, eventUID, companyUID, uid string) (func(), error) {
	now := c.now()
	claim, err := c.store.claimCount(ctx, "company/"+eventUID+"/"+companyUID, now, now.Add(companyLease))
	if err != nil {
		return nil, unavailable(ctx, "company code not claimed", uid, err)
	}
	if claim == nil {
		return nil, ErrUnavailable
	}
	return sync.OnceFunc(func() {
		if err := claim.renew(context.WithoutCancel(ctx), c.now()); err != nil {
			slog.WarnContext(ctx, "company code claim not released", "code_uid", uid, log.ErrKey, err)
		}
	}), nil
}

// checkNoLiveCode refuses with an ExistsError while the company has a code
// for the event, other than except, that works or may yet: one active and not
// expired, one still pending, or one whose expiry is being moved.
func (c *Codes) checkNoLiveCode(ctx context.Context, eventUID, companyUID, except string) error {
	records, err := c.store.allRecords(ctx, recordPrefix+c.store.eventKey(eventUID)+".")
	if err != nil {
		return unavailable(ctx, "company codes not listed", except, err)
	}
	now := c.now()
	for _, r := range records {
		if r.CompanyUID != companyUID || r.UID == except {
			continue
		}
		day := today(now, r.Timezone)
		if r.State == statePending || (r.State == stateReady && (r.Active && r.ExpiresOn >= day || r.ExtendingTo >= day)) {
			return &ExistsError{UID: r.UID}
		}
	}
	return nil
}

// discountOf is the Cvent discount of a record, whose code is code.
func discountOf(r *record, code string) cvent.NewDiscount {
	return cvent.NewDiscount{
		EventID: r.CventEventID, Name: discountName(r.CompanyName, r.CodeHint), Code: code,
		Note: truncate("Issued in LFX to "+r.CompanyName+" ("+r.CompanyUID+")", cvent.MaxDiscountNote),
		Kind: cvent.DiscountKind(r.Method), Value: r.Value, Capacity: r.Capacity,
		EffectiveTo: r.ExpiresOn, ForAgendaItems: len(r.AdmissionItemIDs) > 0,
	}
}

// replay answers a request whose record already exists. cventID is the Cvent
// event codes are issued on for the event now.
func (c *Codes) replay(ctx context.Context, key string, r *record, fingerprint, cventID string) (*Code, error) {
	if r.Fingerprint != fingerprint {
		return nil, ErrConflict
	}
	// Finishing a pending code writes to Cvent. For an event not configured a
	// request does so only while the code's Cvent event is still the one
	// codes are issued on and Cvent reports it Active; otherwise the count
	// finishes it, and the caller keeps the key.
	if _, configured := c.events.ServedAs(r.EventUID); !configured && r.State == statePending {
		if !cvent.SameID(cventID, r.CventEventID) {
			return nil, ErrUnavailable
		}
		event, err := c.cvent.GetEvent(ctx, r.CventEventID)
		if err != nil {
			logCvent(ctx, "company code event not read", r.UID, err)
			return nil, ErrUnavailable
		}
		if event.Status != cvent.EventStatusActive {
			return nil, ErrUnavailable
		}
	}
	return c.finish(ctx, key, r, nil)
}

// finish brings a record to ready: it finds a code whose create outcome is
// unknown, by matching the code in the event's discounts, and links its
// admission items. states are the event's discounts, read when nil.
func (c *Codes) finish(ctx context.Context, key string, r *record, states []cvent.DiscountState) (*Code, error) {
	if r.State != statePending {
		return c.settled(r)
	}
	if r.DiscountID == "" {
		code, err := c.store.sealer.Open(r.Code, r.UID+"/code")
		if err != nil {
			return nil, unavailable(ctx, "company code cannot be opened", r.UID, err)
		}
		if states == nil {
			if states, err = c.cvent.ListDiscountStates(ctx, r.CventEventID); err != nil {
				logCvent(ctx, "company code not looked up", r.UID, err)
				return nil, ErrUnavailable
			}
		}
		i := slices.IndexFunc(states, func(s cvent.DiscountState) bool { return strings.EqualFold(s.Code, code) })
		if i < 0 {
			if c.now().Sub(r.SentAt) > giveUpAfter {
				slog.ErrorContext(ctx, "company code given up: not found in Cvent", "code_uid", r.UID, "event_uid", r.EventUID)
				if _, err := c.store.update(ctx, key, func(r *record) bool {
					// Another request may have found it in Cvent meanwhile.
					if r.State != statePending || r.DiscountID != "" {
						return false
					}
					r.State = stateFailed
					return true
				}); err != nil {
					slog.ErrorContext(ctx, "company code not recorded", "code_uid", r.UID, log.ErrKey, err)
				}
			}
			return nil, ErrUnavailable
		}
		id, uid := states[i].ID, r.UID
		if r, err = c.store.update(ctx, key, func(r *record) bool { r.DiscountID = id; return true }); err != nil {
			return nil, unavailable(ctx, "company code not recorded", uid, err)
		}
	}
	for _, item := range r.AdmissionItemIDs {
		if err := c.cvent.LinkDiscountItem(ctx, r.CventEventID, r.DiscountID, item); err != nil {
			logCvent(ctx, "company code admission item not linked", r.UID, err)
			if !cvent.IsReason(err, cvent.ReasonRejected) && !cvent.IsReason(err, cvent.ReasonInvalidInput) {
				return nil, ErrUnavailable
			}
			current, uerr := c.store.update(ctx, key, func(r *record) bool {
				if r.State != statePending {
					return false
				}
				r.State, r.Rejected = stateFailed, true
				return true
			})
			if uerr != nil {
				slog.ErrorContext(ctx, "company code not recorded", "code_uid", r.UID, log.ErrKey, uerr)
				return nil, ErrInvalid
			}
			// Another request may have finished it meanwhile.
			return c.settled(current)
		}
	}
	ready, err := c.store.update(ctx, key, func(current *record) bool {
		if current.State != statePending {
			return false
		}
		current.State, current.Active, current.UpdatedAt = stateReady, true, c.now().UTC()
		current.Revision++
		return true
	})
	if err != nil {
		return nil, unavailable(ctx, "company code not recorded", r.UID, err)
	}
	if ready.State == stateReady {
		slog.InfoContext(ctx, "company code ready", "code_uid", ready.UID, "event_uid", ready.EventUID)
	}
	// Another request may have given it up meanwhile.
	return c.settled(ready)
}

// settled answers for a record that is no longer pending. A failed code is
// never revealed.
func (c *Codes) settled(r *record) (*Code, error) {
	switch {
	case r.State == stateReady:
		return c.open(r)
	case r.Rejected:
		return nil, ErrInvalid
	}
	return nil, ErrUnavailable
}

// List returns the event's codes, newest first.
func (c *Codes) List(ctx context.Context, eventKey string) ([]*Code, error) {
	eventUID, cventID, err := c.recordsOf(eventKey)
	if err != nil {
		logNotFound(ctx, "event configured without a Cvent event", eventKey, "")
		return nil, err
	}
	records, err := c.store.records(ctx, recordPrefix+c.store.eventKey(eventUID)+".")
	if err != nil {
		return nil, unavailable(ctx, "company codes not listed", "", err)
	}
	out := []*Code{}
	unopened := 0
	for _, r := range records {
		if r.State != stateReady {
			continue
		}
		code, err := c.open(r)
		if err != nil {
			// open has logged it; it is left out, and the rest are listed.
			unopened++
			continue
		}
		out = append(out, code)
	}
	// An event codes are not issued for is answered only while it has some,
	// whether or not they can be opened.
	if cventID == "" && len(out) == 0 && unopened == 0 {
		logNotFound(ctx, "codes are not issued for the event and it has none", eventKey, "")
		return nil, ErrNotAvailable
	}
	slices.SortFunc(out, func(a, b *Code) int { return b.CreatedAt.Compare(a.CreatedAt) })
	return out, nil
}

// Get returns one code of one company. Another company's code is not found.
func (c *Codes) Get(ctx context.Context, eventKey, company, uid string) (*Code, error) {
	eventUID, _, err := c.recordsOf(eventKey)
	if err != nil {
		logNotFound(ctx, "event configured without a Cvent event", eventKey, "")
		return nil, err
	}
	if !cvent.IsID(uid) {
		// uid is not logged: it is whatever the caller sent.
		logNotFound(ctx, "the code uid is not an ID", eventKey, "")
		return nil, ErrNotFound
	}
	r, _, err := c.store.get(ctx, c.store.recordKey(eventUID, strings.ToLower(uid)))
	if err != nil {
		return nil, unavailable(ctx, "company code not read", uid, err)
	}
	reason := ""
	switch {
	case r == nil:
		reason = "the event has no such code"
	case r.State != stateReady:
		reason = "the code is not ready"
	case r.CompanyUID != company:
		reason = "the code is another company's"
	}
	if reason != "" {
		logNotFound(ctx, reason, eventKey, uid)
		return nil, ErrNotFound
	}
	return c.open(r)
}

// logNotFound says why a read of an event's codes answers 404.
func logNotFound(ctx context.Context, reason, eventKey, uid string) {
	slog.InfoContext(ctx, "company codes not found", "reason", reason, "event_uid", eventKey, "code_uid", uid)
}

// open returns the record with its code.
func (c *Codes) open(r *record) (*Code, error) {
	code, err := c.store.sealer.Open(r.Code, r.UID+"/code")
	if err != nil {
		slog.Error("company code cannot be opened", "code_uid", r.UID)
		return nil, ErrUnavailable
	}
	// Who issued it is extra: a value that cannot be opened is left out.
	issuedBy, _ := c.store.sealer.Open(r.IssuedBy, r.UID+"/issuer")
	issuedByName, _ := c.store.sealer.Open(r.IssuedByName, r.UID+"/issuer_name")
	return &Code{
		SharedCount: len(r.SharedTo) + r.PurgedShared, IssuedBy: issuedBy, IssuedByName: issuedByName,
		UID: r.UID, EventUID: r.EventUID, EventSlug: r.EventSlug, EventName: r.EventName,
		CompanyUID: r.CompanyUID, CompanyName: r.CompanyName, Method: r.Method, Value: r.Value,
		Currency: r.Currency, Capacity: r.Capacity, Used: r.Used, ExpiresOn: r.ExpiresOn,
		Active: r.Active && r.ExpiresOn >= today(c.now(), r.Timezone), CodeHint: r.CodeHint,
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt, Code: code,
	}, nil
}

// check refuses a request that cannot be a code, before anything is read.
func (c *Codes) check(req Request) error {
	switch req.Method {
	case MethodPercent:
		if !(req.Value > 0 && req.Value <= 100) {
			return ErrInvalid
		}
	case MethodAmount:
		cents := req.Value * 100
		if !(req.Value > 0 && req.Value <= maxAmount) || math.Abs(cents-math.Round(cents)) > 1e-6 {
			return ErrInvalid
		}
	default:
		return ErrInvalid
	}
	if _, err := time.Parse(time.DateOnly, req.ExpiresOn); err != nil {
		return ErrInvalid
	}
	if req.Capacity < 1 || req.Capacity > cvent.MaxDiscountCapacity || !companyUID.MatchString(req.CompanyUID) ||
		req.IdempotencyKey == "" || req.CreatedBy == "" || len(req.AdmissionItemIDs) > maxItems ||
		!text(req.CompanyName) || !text(req.EventName) || !text(req.EventSlug) {
		return ErrInvalid
	}
	for _, id := range req.AdmissionItemIDs {
		if !cvent.IsID(id) {
			return ErrInvalid
		}
	}
	return nil
}

// checkEvent checks the admission items against the event's, so no code is
// created that cannot be limited as asked, and reads the currency of an
// amount.
func (c *Codes) checkEvent(ctx context.Context, cventID string, req Request) (string, error) {
	if len(req.AdmissionItemIDs) > 0 {
		items, err := c.cvent.ListAdmissionItems(ctx, cventID)
		if err != nil {
			logCvent(ctx, "company code admission items not read", "", err)
			return "", ErrUnavailable
		}
		for _, id := range req.AdmissionItemIDs {
			if !slices.ContainsFunc(items, func(i cvent.AdmissionItem) bool { return cvent.SameID(i.ID, id) }) {
				return "", ErrInvalid
			}
		}
	}
	if req.Method != MethodAmount {
		return "", nil
	}
	fees, err := c.cvent.ListFeeItems(ctx, cventID)
	if err != nil {
		logCvent(ctx, "company code currency not read", "", err)
		return "", ErrUnavailable
	}
	// An amount means nothing without its currency: the event's fees must
	// name one, and only one.
	currency := ""
	for _, fee := range fees {
		switch {
		case fee.Currency == "" || fee.Currency == currency:
		case currency == "":
			currency = fee.Currency
		default:
			return "", ErrInvalid
		}
	}
	if currency == "" {
		return "", ErrInvalid
	}
	return currency, nil
}

func (c *Codes) fingerprint(req Request) (string, error) {
	b, err := json.Marshal([]any{req.CompanyUID, req.CompanyName, req.EventSlug, req.EventName,
		req.Method, req.Value, req.Capacity, req.ExpiresOn, req.AdmissionItemIDs})
	if err != nil {
		return "", err
	}
	return c.store.sealer.Hash("request", string(b)), nil
}

func (c *Codes) newRecord(req Request, uid, cventID, currency, code, fingerprint string) (*record, error) {
	sealed, err := c.store.sealer.Seal(code, uid+"/code")
	if err != nil {
		return nil, err
	}
	issuedBy, err := c.store.sealer.Seal(req.CreatedBy, uid+"/issuer")
	if err != nil {
		return nil, err
	}
	issuedByName := ""
	if req.CreatedByName != "" {
		if issuedByName, err = c.store.sealer.Seal(req.CreatedByName, uid+"/issuer_name"); err != nil {
			return nil, err
		}
	}
	now := c.now().UTC()
	return &record{
		IssuedBy: issuedBy, IssuedByName: issuedByName,
		Version: 1, UID: uid, EventUID: req.EventUID, CventEventID: cventID,
		EventSlug: req.EventSlug, EventName: req.EventName,
		CompanyUID: req.CompanyUID, CompanyName: req.CompanyName,
		Method: req.Method, Value: req.Value, Currency: currency, Capacity: req.Capacity,
		ExpiresOn: req.ExpiresOn, CodeHint: code[len(code)-hintLength:], Code: sealed, CreatedByHash: c.store.sealer.Hash("created_by", req.CreatedBy),
		AdmissionItemIDs: req.AdmissionItemIDs, State: statePending, Fingerprint: fingerprint,
		SentAt: now, CreatedAt: now, UpdatedAt: now,
	}, nil
}

func newCode() (string, error) {
	b := []byte(codePrefix)
	for range codeRandom {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(codeAlphabet))))
		if err != nil {
			return "", err
		}
		b = append(b, codeAlphabet[n.Int64()])
	}
	return string(b), nil
}

// discountName is what Cvent's reports show: the company, and the code's
// hint to tell its codes apart.
func discountName(company, hint string) string {
	return truncate("LFX "+company, cvent.MaxDiscountName-hintLength-1) + " " + hint
}

func truncate(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return strings.TrimSpace(string([]rune(s)[:limit]))
}

func text(s string) bool {
	return strings.TrimSpace(s) != "" && utf8.ValidString(s) && utf8.RuneCountInString(s) <= maxNameRunes &&
		!strings.ContainsFunc(s, unicode.IsControl)
}

// logCvent logs a failed Cvent call by its reason only. A refusal of the
// service's own access is an ERROR: only an operator can add a scope.
func logCvent(ctx context.Context, msg, uid string, err error) {
	level := slog.LevelWarn
	if cvent.IsReason(err, cvent.ReasonForbidden) || cvent.IsReason(err, cvent.ReasonUnauthorized) {
		level = slog.LevelError
	}
	slog.Log(ctx, level, msg, "code_uid", uid, "reason", cvent.ReasonOf(err))
}

func unavailable(ctx context.Context, msg, uid string, err error) error {
	slog.ErrorContext(ctx, msg, "code_uid", uid, log.ErrKey, err)
	return fmt.Errorf("%w", ErrUnavailable)
}
