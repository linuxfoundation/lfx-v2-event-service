// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package registration implements native registration on Cvent events.
package registration

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/text/currency"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/constants"
)

// Reader is the part of the Cvent client that ticket checks use.
type Reader interface {
	GetEvent(ctx context.Context, eventID string) (*cvent.Event, error)
	ListRegistrationTypes(ctx context.Context, eventID string) ([]cvent.RegistrationType, error)
	ListAdmissionItems(ctx context.Context, eventID string) ([]cvent.AdmissionItem, error)
	ListFeeItems(ctx context.Context, eventID string) ([]cvent.FeeItem, error)
	ListQuestions(ctx context.Context, eventID string) ([]cvent.Question, error)
}

// Fee is a ticket's price in integer minor units of a real currency. Only
// tickets whose fee is conclusively zero are registered for natively; a paid
// ticket is shown only with a price that is certain.
type Fee struct {
	AmountMinor int64
	Currency    string
}

// Ticket is an approved ticket that current Cvent data shows is open: free,
// or paid and bought on Cvent.
type Ticket struct {
	RegistrationTypeID string
	RegistrationPathID string
	AdmissionItemID    string
	Name               string
	Fee                Fee
	// RegistrationURL is set for a paid ticket: the Cvent page where it is
	// bought. Empty for a free ticket, which is registered for natively.
	RegistrationURL string
}

// Decimal writes the fee in major units, such as "10.00 USD".
func (f Fee) Decimal() string {
	scale := isoMinorDigits[f.Currency]
	return strconv.FormatFloat(float64(f.AmountMinor)/math.Pow10(scale), 'f', scale, 64) + " " + f.Currency
}

// Native reports whether the ticket is registered for here rather than on Cvent.
func (t Ticket) Native() bool { return t.RegistrationURL == "" }

// Offer is what an event offers natively right now.
type Offer struct {
	CventEventID string
	Tickets      []Ticket
	// Questions are the questions read with the tickets, so the form is built
	// from the same read.
	Questions []cvent.Question
	// Required are the IDs of the questions the event's configuration
	// requires, all on the form.
	Required []string
	// Links are the configured question links, by question ID as Cvent
	// spells it, all on the form.
	Links map[string]string
}

// Selection is a ticket confirmed eligible from a fresh read at submission.
type Selection struct {
	CventEventID string
	Ticket       Ticket
	Questions    []cvent.Question
	Required     []string
	// DiscountCode is the code, as the event spells it, that brings the
	// ticket's price to zero; empty for a free ticket.
	DiscountCode string
	// DiscountPriceMinor and DiscountCurrency are the price the code was
	// validated against, kept to check the live order item before the code is
	// applied.
	DiscountPriceMinor int64
	DiscountCurrency   string
	// fromContact are the questions answered from the contact details.
	fromContact []contactQuestion
}

// Reason says why native registration is unavailable. Reasons are safe to log
// and return: they carry no upstream bodies or personal data.
type Reason string

// Reasons native registration can be unavailable.
const (
	// ReasonEventClosed means the Cvent event is not Active.
	ReasonEventClosed Reason = "event_closed"
	// ReasonUnsupportedQuestion means the event has a question this service
	// cannot present and answer, such as a file upload or matrix.
	ReasonUnsupportedQuestion Reason = "unsupported_question"
	// ReasonNoEligibleTicket means no approved ticket is currently eligible.
	ReasonNoEligibleTicket Reason = "no_eligible_ticket"
	// ReasonTicketClosed means the registration type is not open.
	ReasonTicketClosed Reason = "ticket_closed"
	// ReasonNotFree means an applicable current fee is not zero.
	ReasonNotFree Reason = "not_free"
	// ReasonFeeUnknown means the fee is missing or ambiguous, which is never
	// taken for zero.
	ReasonFeeUnknown Reason = "fee_unknown"
	// ReasonTicketNotFound means the approved type or admission item is not
	// on the Cvent event.
	ReasonTicketNotFound Reason = "ticket_not_found"
	// ReasonUnsupportedTicket means the type is the default type or has no
	// registration path; neither is a verified free path.
	ReasonUnsupportedTicket Reason = "unsupported_ticket"
	// ReasonDiscountsOff means discount codes are not turned on.
	ReasonDiscountsOff Reason = "discounts_off"
	// ReasonFormConfigMismatch means a configured required question is not
	// on the live Cvent form, or a template slot's question is no longer a
	// choice question. The configuration must be brought back in line.
	ReasonFormConfigMismatch Reason = "form_config_mismatch"
)

// UnavailableError means the event or ticket cannot be registered for natively
// right now. The caller offers only the configured Cvent fallback.
type UnavailableError struct {
	Reason Reason
}

func (e *UnavailableError) Error() string {
	return "native registration unavailable: " + string(e.Reason)
}

// UpstreamError means Cvent could not be read; nothing is offered on partial
// or stale data. The caller reports a retryable upstream error.
type UpstreamError struct {
	Err error
}

func (e *UpstreamError) Error() string { return "cvent unavailable: " + e.Err.Error() }

func (e *UpstreamError) Unwrap() error { return e.Err }

// ErrTicketNotOffered means the selected ticket is not an approved public
// ticket of the event, so it was never offered.
var ErrTicketNotOffered = errors.New("ticket is not offered for native registration")

// UnavailableReason returns the reason of an UnavailableError, if err is one.
func UnavailableReason(err error) (Reason, bool) {
	var e *UnavailableError
	if errors.As(err, &e) {
		return e.Reason, true
	}
	return "", false
}

// activeEventStatus is the only event status observed for an event open to
// registration. Any other value is treated as closed.
const activeEventStatus = cvent.EventStatusActive

// supportedQuestionTypes are the question types observed on the test events
// and handled by this service, with whether each needs choices. Any other
// type, including file upload and matrix, makes the native path unavailable.
var supportedQuestionTypes = map[string]bool{
	"OpenEndedTextOneLine":    false,
	"OpenEndedTextCommentBox": false,
	"SingleChoice":            true,
	"MultiChoice":             true,
}

// Tickets decides which approved tickets an event offers natively, from
// Cvent data read on every call or, with WithFormReuse, from a read of the
// form at most the reuse window old.
type Tickets struct {
	events *config.Registrations
	cvent  Reader
	// readTimeout bounds a shared form read, which no single caller owns.
	readTimeout time.Duration
	// cache keeps form reads for reuse within reuse; nil, or zero reuse,
	// reads Cvent every time.
	cache FormCache
	reuse time.Duration
	now   func() time.Time

	metrics *metrics

	// discounts reads an event's discount codes; nil is discount codes off.
	discounts DiscountReader
	codes     discountCache

	mu sync.Mutex
	// reads are the form reads in flight, by Cvent event ID.
	reads map[string]*sharedRead
}

// sharedRead is one form read joined by every concurrent open of the event.
type sharedRead struct {
	done    chan struct{}
	data    *cventData
	err     error
	waiters int
	cancel  context.CancelFunc
}

// formReadTimeout bounds a shared form read. The server's write deadline
// covers the whole request, so the read must end early enough to leave time
// for authentication and for sending the error or the form.
const formReadTimeout = constants.DefaultWriteTimeout - formResponseHeadroom

const formResponseHeadroom = 10 * time.Second

// NewTickets returns a Tickets reading the given configuration and Cvent.
func NewTickets(events *config.Registrations, reader Reader) *Tickets {
	return &Tickets{
		events:      events,
		cvent:       reader,
		readTimeout: formReadTimeout,
		now:         time.Now,
		metrics:     newMetrics(nil),
		reads:       map[string]*sharedRead{},
	}
}

// Offer returns the event's eligible tickets. It fails with a config error
// when the event is not native, an *UpstreamError when Cvent cannot be read,
// and an *UnavailableError when nothing can be offered. A recent form read
// kept for reuse is used without calling Cvent; otherwise concurrent calls
// for one event share a single Cvent read, which is kept for reuse.
func (t *Tickets) Offer(ctx context.Context, eventUID string) (*Offer, error) {
	event, err := t.events.Native(eventUID)
	if err != nil {
		return nil, err
	}
	data := t.recent(ctx, event.CventEventID)
	if data != nil {
		// A form open served from a kept read costs no Cvent request.
		t.metrics.recordCalls(ctx, opFormOpen, &atomic.Int64{})
	} else if data, err = t.readShared(ctx, event.CventEventID); err != nil {
		return nil, err
	}
	// Drift from the configuration is reported first, as at submission.
	form, err := data.configOnForm(event)
	if err != nil {
		logUnavailable(ctx, eventUID, err)
		return nil, err
	}
	if err := data.check(form.questions); err != nil {
		logUnavailable(ctx, eventUID, err)
		return nil, err
	}
	var tickets []Ticket
	native := 0
	for _, approved := range event.Tickets {
		if approved.Eligibility != config.EligibilityPublic {
			// No entitlement verifier is approved yet.
			continue
		}
		ticket, reason := data.evaluate(approved)
		switch reason {
		case "":
			native++
		case ReasonNotFree:
			// A paid ticket is bought on Cvent: shown with its price, only
			// when there is a page to send the person to.
			if url := cmp.Or(approved.RegistrationURL, event.FallbackURL); url != "" {
				ticket, reason = data.paidTicket(approved, url)
			}
		}
		if reason != "" {
			slog.InfoContext(ctx, "approved ticket not offered",
				"event_uid", eventUID,
				"registration_type_id", approved.RegistrationTypeID,
				"admission_item_id", approved.AdmissionItemID,
				"reason", reason)
			continue
		}
		tickets = append(tickets, ticket)
	}
	// The form is for registering here: an event with only paid tickets
	// sends the person to Cvent, as one with none does.
	// With discount codes on, a paid ticket is offered too: a code may bring
	// it to $0, and the form carries what a submission needs.
	if native == 0 && (!t.DiscountsOn() || len(tickets) == 0) {
		err := &UnavailableError{Reason: ReasonNoEligibleTicket}
		logUnavailable(ctx, eventUID, err)
		return nil, err
	}
	return &Offer{CventEventID: event.CventEventID, Tickets: tickets, Questions: form.questions,
		Required: form.required, Links: form.links}, nil
}

// CheckSelection revalidates the selected ticket against a Cvent read, as at
// submission: a recent one kept for reuse, or a new one, then kept. A ticket that is not an approved public ticket fails with
// ErrTicketNotOffered before Cvent is read.
func (t *Tickets) CheckSelection(ctx context.Context, eventUID, registrationTypeID, admissionItemID string) (*Selection, error) {
	return t.checkSelection(ctx, eventUID, registrationTypeID, admissionItemID, "", nil)
}

// checkSelection is CheckSelection with a hook that sees the fresh read after
// the configuration drift check and before the availability checks, so a
// submission can detect a changed form first.
func (t *Tickets) checkSelection(ctx context.Context, eventUID, registrationTypeID, admissionItemID, code string,
	beforeChecks func(d *cventData, form formConfig) error) (*Selection, error) {
	event, err := t.events.Native(eventUID)
	if err != nil {
		return nil, err
	}
	var approved *config.Ticket
	for i, ticket := range event.Tickets {
		if strings.EqualFold(ticket.RegistrationTypeID, registrationTypeID) &&
			strings.EqualFold(ticket.AdmissionItemID, admissionItemID) {
			approved = &event.Tickets[i]
			break
		}
	}
	if approved == nil || approved.Eligibility != config.EligibilityPublic {
		return nil, ErrTicketNotOffered
	}
	data := t.recent(ctx, event.CventEventID)
	if data == nil {
		readAt := t.now()
		if data, err = t.read(ctx, event.CventEventID); err != nil {
			return nil, err
		}
		t.remember(ctx, event.CventEventID, data, readAt)
	}
	// Drift from the configuration is reported before the form revision, so a
	// submission gets the fallback rather than a reload that cannot help.
	form, err := data.configOnForm(event)
	if err != nil {
		logUnavailable(ctx, eventUID, err)
		return nil, err
	}
	if beforeChecks != nil {
		if err := beforeChecks(data, form); err != nil {
			return nil, err
		}
	}
	if err := data.check(form.questions); err != nil {
		logUnavailable(ctx, eventUID, err)
		return nil, err
	}
	ticket, reason := data.evaluate(*approved)
	discountCode := ""
	var priced *DiscountCheck
	if reason == ReasonNotFree && code != "" {
		// A paid ticket is registered for here only when the person's code
		// brings it to zero. Anything else is bought on Cvent.
		ticket, priced, reason, err = t.discounted(ctx, eventUID, event, *approved, data, code)
		if err != nil {
			return nil, err
		}
		if priced != nil {
			discountCode = priced.Code
		}
	}
	if reason != "" {
		err := &UnavailableError{Reason: reason}
		logUnavailable(ctx, eventUID, err)
		return nil, err
	}
	sel := &Selection{CventEventID: event.CventEventID, Ticket: ticket, Questions: form.questions, Required: form.required, fromContact: form.fromContact,
		DiscountCode: discountCode}
	if priced != nil {
		sel.DiscountPriceMinor, sel.DiscountCurrency = priced.PriceBeforeMinor, priced.Currency
	}
	return sel, nil
}

// discounted applies a person's code to a paid ticket at submission. It
// returns the ticket, the code as the event spells it and no reason when the
// code brings the price to zero; ReasonNotFree when it applies but leaves a
// price above zero; an *InvalidRequestError naming why when it does not
// apply, which never repeats the code.
func (t *Tickets) discounted(ctx context.Context, eventUID string, event config.EventRegistration, approved config.Ticket,
	data *cventData, code string) (Ticket, *DiscountCheck, Reason, error) {
	if !t.DiscountsOn() {
		return Ticket{}, nil, ReasonNotFree, nil
	}
	check, err := t.checkCode(ctx, eventUID, event, approved, data, code)
	if err != nil {
		return Ticket{}, nil, "", err
	}
	switch {
	case !check.Valid:
		return Ticket{}, nil, "", invalid("the discount code does not apply: %s", check.Reason)
	case !check.Native:
		return Ticket{}, nil, ReasonNotFree, nil
	}
	ticket, reason := data.paidTicket(approved, "")
	if reason != "" {
		return Ticket{}, nil, reason, nil
	}
	return ticket, check, "", nil
}

// cventData is one complete read of what ticket checks need.
type cventData struct {
	event     *cvent.Event
	types     []cvent.RegistrationType
	items     []cvent.AdmissionItem
	fees      []cvent.FeeItem
	questions []cvent.Question
}

// readShared joins a read of the event already in flight, or starts one, and
// keeps the read for reuse (WithFormReuse). The data is shared between
// callers, so it must not be modified. Submission checks do not join it:
// they use a kept read, begun at most the reuse window before them, or read
// Cvent themselves.
//
// No caller owns the read: it has its own deadline, and it is cancelled as
// soon as every caller waiting for it has given up.
func (t *Tickets) readShared(ctx context.Context, cventEventID string) (*cventData, error) {
	t.mu.Lock()
	r, ok := t.reads[cventEventID]
	if ok {
		// A form open joining a read in flight costs no Cvent request.
		t.metrics.recordCalls(ctx, opFormOpen, &atomic.Int64{})
	} else {
		// The read counts its own requests, so all of them are recorded even
		// if the caller that started it gives up first.
		readCtx, calls := cvent.WithOperation(context.WithoutCancel(ctx), opFormOpen)
		readCtx, cancel := context.WithTimeout(readCtx, t.readTimeout)
		r = &sharedRead{done: make(chan struct{}), cancel: cancel}
		t.reads[cventEventID] = r
		go func() {
			readAt := t.now()
			data, err := t.read(readCtx, cventEventID)
			if err == nil {
				t.remember(readCtx, cventEventID, data, readAt)
			}
			t.metrics.recordCalls(readCtx, opFormOpen, calls)
			cancel()
			t.mu.Lock()
			t.forget(cventEventID, r)
			t.mu.Unlock()
			r.data, r.err = data, err
			close(r.done)
		}()
	}
	r.waiters++
	t.mu.Unlock()

	select {
	case <-r.done:
		return r.data, r.err
	case <-ctx.Done():
		t.mu.Lock()
		r.waiters--
		if r.waiters == 0 {
			r.cancel()
			// Later opens start a new read rather than join a cancelled one.
			t.forget(cventEventID, r)
		}
		t.mu.Unlock()
		return nil, &UpstreamError{Err: ctx.Err()}
	}
}

// forget removes r from the reads in flight, unless a newer read replaced it.
// t.mu must be held.
func (t *Tickets) forget(cventEventID string, r *sharedRead) {
	if t.reads[cventEventID] == r {
		delete(t.reads, cventEventID)
	}
}

func (t *Tickets) read(ctx context.Context, cventEventID string) (*cventData, error) {
	var d cventData
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() (err error) { d.event, err = t.cvent.GetEvent(gctx, cventEventID); return })
	g.Go(func() (err error) { d.types, err = t.cvent.ListRegistrationTypes(gctx, cventEventID); return })
	g.Go(func() (err error) { d.items, err = t.cvent.ListAdmissionItems(gctx, cventEventID); return })
	g.Go(func() (err error) { d.fees, err = t.cvent.ListFeeItems(gctx, cventEventID); return })
	g.Go(func() (err error) { d.questions, err = t.cvent.ListQuestions(gctx, cventEventID); return })
	if err := g.Wait(); err != nil {
		return nil, &UpstreamError{Err: err}
	}
	if err := d.checkRead(); err != nil {
		return nil, err
	}
	return &d, nil
}

// checkRead refuses a read that cannot be trusted: no event, or a question
// listed twice, which means the pages were inconsistent, so the list may also
// be incomplete.
func (d *cventData) checkRead() error {
	if d.event == nil {
		return &UpstreamError{Err: errors.New("cvent returned no event")}
	}
	seen := map[string]bool{}
	for _, q := range d.questions {
		id := strings.ToLower(q.ID)
		if seen[id] {
			return &UpstreamError{Err: errors.New("cvent returned a question twice")}
		}
		seen[id] = true
	}
	return nil
}

// check applies the event-wide conditions: the event is open and every
// question the form asks can be presented.
func (d *cventData) check(questions []cvent.Question) error {
	if d.event.Status != activeEventStatus {
		return &UnavailableError{Reason: ReasonEventClosed}
	}
	for _, q := range questions {
		if !questionSupported(q) {
			return &UnavailableError{Reason: ReasonUnsupportedQuestion}
		}
	}
	return nil
}

// questionSupported reports whether the form can present and answer the
// question: its type is supported, with its choices when it needs them.
func questionSupported(q cvent.Question) bool {
	needsChoices, ok := supportedQuestionTypes[q.Type]
	return ok && (!needsChoices || (!q.ChoicesNotFound && len(q.Choices) > 0))
}

// formConfig is what the event's configuration says about its form, with
// question IDs as Cvent spells them.
type formConfig struct {
	// questions are those the form asks, in Cvent's order.
	questions []cvent.Question
	required  []string
	links     map[string]string
	// fromContact are the questions answered from the contact details.
	fromContact []contactQuestion
}

// configOnForm checks the event's question configuration against the form:
// every shown, required or linked question is on it, and each template slot is
// still a choice question. It returns the questions the form asks.
func (d *cventData) configOnForm(event config.EventRegistration) (formConfig, error) {
	questions, err := d.shownOnForm(event)
	if err != nil {
		return formConfig{}, err
	}
	required, err := d.requiredOnForm(event.RequiredQuestions())
	if err != nil {
		return formConfig{}, err
	}
	var links map[string]string
	for id, link := range event.QuestionLinks() {
		i := slices.IndexFunc(d.questions, func(q cvent.Question) bool { return cvent.SameID(q.ID, id) })
		if i < 0 {
			return formConfig{}, &UnavailableError{Reason: ReasonFormConfigMismatch}
		}
		if links == nil {
			links = map[string]string{}
		}
		links[d.questions[i].ID] = link
	}
	fromContact, err := d.fromContactOnForm(event)
	if err != nil {
		return formConfig{}, err
	}
	return formConfig{questions: questions, required: required, links: links, fromContact: fromContact}, nil
}

// shownOnForm returns the event's questions the configuration shows, in
// Cvent's order, or all of them when it lists none. A listed question that
// Cvent no longer has is drift, like a required one. The read is shared, so it
// is not modified.
func (d *cventData) shownOnForm(event config.EventRegistration) ([]cvent.Question, error) {
	ids, ok := event.ShownQuestions()
	if !ok {
		return d.questions, nil
	}
	out := make([]cvent.Question, 0, len(ids))
	for _, q := range d.questions {
		if slices.ContainsFunc(ids, func(id string) bool { return cvent.SameID(q.ID, id) }) {
			out = append(out, q)
		}
	}
	// Both lists name a question once (see checkRead and validateShown).
	if len(out) != len(ids) {
		return nil, &UnavailableError{Reason: ReasonFormConfigMismatch}
	}
	return out, nil
}

// requiredOnForm checks that every required question is on the form and that
// each template slot is still a choice question. It returns the required
// questions' IDs as Cvent spells them.
func (d *cventData) requiredOnForm(required []config.RequiredQuestion) ([]string, error) {
	ids := make([]string, 0, len(required))
	for _, r := range required {
		i := slices.IndexFunc(d.questions, func(q cvent.Question) bool { return cvent.SameID(q.ID, r.ID) })
		// A slot is filled by a choice question in every template; one that
		// became free text is no longer the question the slot names.
		if i < 0 || (r.Slot != "" && !supportedQuestionTypes[d.questions[i].Type]) {
			return nil, &UnavailableError{Reason: ReasonFormConfigMismatch}
		}
		ids = append(ids, d.questions[i].ID)
	}
	return ids, nil
}

// evaluate checks one approved ticket and returns it, or why it is not offered.
func (d *cventData) evaluate(approved config.Ticket) (Ticket, Reason) {
	ticket, reason := d.match(approved)
	if reason != "" {
		return Ticket{}, reason
	}
	fee, reason := freeFee(d.fees, ticket.AdmissionItemID, ticket.RegistrationTypeID)
	if reason != "" {
		return Ticket{}, reason
	}
	ticket.Fee = fee
	return ticket, ""
}

// paidTicket returns an approved, open ticket with its price, bought on
// Cvent at url. A price that is not certain leaves the fee unknown, so the
// ticket is not shown.
func (d *cventData) paidTicket(approved config.Ticket, url string) (Ticket, Reason) {
	ticket, reason := d.match(approved)
	if reason != "" {
		return Ticket{}, reason
	}
	fee, ok := paidPrice(d.fees, ticket.AdmissionItemID, ticket.RegistrationTypeID)
	if !ok {
		return Ticket{}, ReasonFeeUnknown
	}
	ticket.Fee = fee
	ticket.RegistrationURL = url
	return ticket, ""
}

// match finds the approved ticket's registration type and admission item on
// the event, and checks the type is open and has a registration path. The
// ticket returned has no fee.
func (d *cventData) match(approved config.Ticket) (Ticket, Reason) {
	var regType *cvent.RegistrationType
	for i, rt := range d.types {
		if strings.EqualFold(rt.ID, approved.RegistrationTypeID) {
			regType = &d.types[i]
			break
		}
	}
	var item *cvent.AdmissionItem
	for i, it := range d.items {
		if strings.EqualFold(it.ID, approved.AdmissionItemID) {
			item = &d.items[i]
			break
		}
	}
	switch {
	case regType == nil || item == nil:
		return Ticket{}, ReasonTicketNotFound
	case regType.ID == cvent.DefaultRegistrationTypeID || regType.PathID == "":
		return Ticket{}, ReasonUnsupportedTicket
	case !regType.OpenForRegistration:
		return Ticket{}, ReasonTicketClosed
	}
	return Ticket{
		RegistrationTypeID: regType.ID,
		RegistrationPathID: regType.PathID,
		AdmissionItemID:    item.ID,
		Name:               regType.Name,
	}, ""
}

// feeApplies reports whether a fee is for the admission item and applies to
// the registration type. A fee that names registration types applies only to
// them; one that names none applies to every type.
func feeApplies(fee cvent.FeeItem, admissionItemID, registrationTypeID string) bool {
	if !strings.EqualFold(fee.ProductID, admissionItemID) {
		return false
	}
	return len(fee.RegistrationTypeIDs) == 0 || slices.ContainsFunc(fee.RegistrationTypeIDs,
		func(id string) bool { return cvent.SameID(id, registrationTypeID) })
}

// paidPrice returns the price shown for a paid ticket. The fees that name
// the registration type are taken over those for every type, as on LF's
// events, where a type's own fee sits beside a $0 default (a provisional
// reading of Cvent's data; Cvent's page shows the price charged). Fee items do
// not say which date tier they apply to, so the price is certain only when
// every active fee taken has the same positive amount, in whole minor units of
// one real currency; a fee whose active flag is unknown makes it uncertain.
func paidPrice(fees []cvent.FeeItem, admissionItemID, registrationTypeID string) (Fee, bool) {
	own := slices.ContainsFunc(fees, func(fee cvent.FeeItem) bool {
		return len(fee.RegistrationTypeIDs) > 0 && feeApplies(fee, admissionItemID, registrationTypeID)
	})
	var price *Fee
	for _, fee := range fees {
		if !feeApplies(fee, admissionItemID, registrationTypeID) || (own && len(fee.RegistrationTypeIDs) == 0) {
			continue
		}
		if fee.Active == nil {
			return Fee{}, false
		}
		if !*fee.Active {
			continue
		}
		minor, ok := minorUnits(fee.Amount, fee.Currency)
		if !ok || minor <= 0 {
			return Fee{}, false
		}
		f := Fee{AmountMinor: minor, Currency: fee.Currency}
		if price != nil && *price != f {
			return Fee{}, false
		}
		price = &f
	}
	if price == nil {
		return Fee{}, false
	}
	return *price, true
}

// maxMinorUnits bounds a price, far above any ticket, so the conversion is
// exact in a float64.
const maxMinorUnits = 1e12

// isoMinorDigits are the ISO 4217 minor units of the currencies a paid price
// is shown in, which clients such as Intl.NumberFormat also use. CLDR's
// digits differ from ISO's for some currencies, such as IDR and COP, so they
// are not used; a price in a currency not listed here is not shown.
var isoMinorDigits = map[string]int{
	"AUD": 2, "BRL": 2, "CAD": 2, "CHF": 2, "CNY": 2, "CZK": 2, "DKK": 2, "EUR": 2, "GBP": 2,
	"HKD": 2, "ILS": 2, "INR": 2, "JPY": 0, "KRW": 0, "MXN": 2, "NOK": 2, "NZD": 2, "PLN": 2,
	"SEK": 2, "SGD": 2, "USD": 2, "ZAR": 2,
}

// minorUnits converts an amount to whole ISO 4217 minor units of its
// currency, such as cents. An amount with a fraction of a minor unit, or in a
// currency not in isoMinorDigits, is refused.
func minorUnits(amount float64, code string) (int64, bool) {
	scale, ok := isoMinorDigits[code]
	if !ok {
		return 0, false
	}
	v := amount * math.Pow10(scale)
	r := math.Round(v)
	if math.IsNaN(v) || math.Abs(r) > maxMinorUnits || math.Abs(v-r) > 1e-6 {
		return 0, false
	}
	return int64(r), true
}

// freeFee returns the zero fee of an admission item for a registration type.
// A fee that names registration types applies only to them; one that names
// none applies to every type. Fee items do not say which date tier they apply
// to, so every active fee that applies must be exactly zero in one real
// currency. A fee whose active flag is unknown, or no active fee that applies,
// leaves the fee unknown.
func freeFee(fees []cvent.FeeItem, admissionItemID, registrationTypeID string) (Fee, Reason) {
	// A paid fee is looked for first, so the reason does not depend on the
	// order of Cvent's list: a paid ticket may be listed for Cvent.
	if slices.ContainsFunc(fees, func(fee cvent.FeeItem) bool {
		return feeApplies(fee, admissionItemID, registrationTypeID) && fee.Active != nil && *fee.Active && fee.Amount != 0
	}) {
		return Fee{}, ReasonNotFree
	}
	seenCurrency := ""
	for _, fee := range fees {
		if !feeApplies(fee, admissionItemID, registrationTypeID) {
			continue
		}
		if fee.Active == nil {
			return Fee{}, ReasonFeeUnknown
		}
		if !*fee.Active {
			continue
		}
		if !isCurrencyCode(fee.Currency) || (seenCurrency != "" && fee.Currency != seenCurrency) {
			return Fee{}, ReasonFeeUnknown
		}
		seenCurrency = fee.Currency
	}
	if seenCurrency == "" {
		return Fee{}, ReasonFeeUnknown
	}
	return Fee{AmountMinor: 0, Currency: seenCurrency}, ""
}

// currencyCodes are the ISO 4217 codes of currencies in current use. They
// exclude XXX (no currency), XTS (testing), precious metals, fund units and
// historical currencies.
var currencyCodes = func() map[string]bool {
	codes := map[string]bool{}
	for it := currency.Query(); it.Next(); {
		codes[it.Unit().String()] = true
	}
	return codes
}()

// isCurrencyCode reports whether s is the ISO 4217 code, in upper case, of a
// currency in current use.
func isCurrencyCode(s string) bool {
	return currencyCodes[s]
}

func logUnavailable(ctx context.Context, eventUID string, err error) {
	if reason, ok := UnavailableReason(err); ok {
		slog.InfoContext(ctx, "native registration unavailable", "event_uid", eventUID, "reason", reason)
	}
}
