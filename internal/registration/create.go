// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/profile"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// Writer is the part of the Cvent client that creating and reconciling a
// registration use.
type Writer interface {
	ListContactsByEmail(ctx context.Context, email string) ([]cvent.Contact, error)
	ListContactsBySourceID(ctx context.Context, sourceID string) ([]cvent.Contact, error)
	ListContactsByEmailOrSourceID(ctx context.Context, email, sourceID string) ([]cvent.Contact, error)
	CreateContact(ctx context.Context, contact cvent.NewContact) (string, error)
	UpdateContact(ctx context.Context, id string, update cvent.ContactUpdate) error
	ListAttendeesForContact(ctx context.Context, eventID, contactID string) ([]cvent.Attendee, error)
	CreateAttendee(ctx context.Context, attendee cvent.NewAttendee) (string, error)
	ReacceptAttendee(ctx context.Context, reacceptance cvent.Reacceptance) error
	GetAttendee(ctx context.Context, attendeeID string) (*cvent.Attendee, error)
	CancelAttendee(ctx context.Context, cancellation cvent.Cancellation) error
	UpdateAttendeeAnswers(ctx context.Context, update cvent.AnswerUpdate) error
	GetAttendeeAnswers(ctx context.Context, attendeeID string) (*cvent.Attendee, []cvent.Answer, error)
	GetContact(ctx context.Context, contactID string) (*cvent.Contact, error)
	ListOrdersForAttendee(ctx context.Context, eventID, attendeeID string) ([]cvent.Order, error)
	// The discount calls are used only by an attempt that carries a code.
	ListOrderItems(ctx context.Context, eventID, orderID string) ([]cvent.OrderItem, error)
	ApplyDiscount(ctx context.Context, application cvent.DiscountApplication) error
	RefundOverpayment(ctx context.Context, refund cvent.Refund) error
}

// Attempts is the attempt store that creating a registration uses.
type Attempts interface {
	Lookup(ctx context.Context, req attempts.Request) (*attempts.Attempt, error)
	Claim(ctx context.Context, req attempts.Request) (*attempts.Claim, error)
	Get(ctx context.Context, uid string) (*attempts.Attempt, error)
	IsRegistrar(a *attempts.Attempt, principal string) bool
	RecordContact(ctx context.Context, uid, leaseToken, contactID string) (*attempts.Attempt, error)
	MarkCreating(ctx context.Context, uid, leaseToken string) (*attempts.Attempt, error)
	MarkAwaiting(ctx context.Context, uid, attendeeID string) (*attempts.Attempt, error)
	MarkReaccepting(ctx context.Context, uid, leaseToken, attendeeID string) (*attempts.Attempt, error)
	Confirm(ctx context.Context, uid, confirmationNumber string) (*attempts.Attempt, error)
	MarkCancelled(ctx context.Context, uid string) (*attempts.Attempt, error)
	ClaimCancel(ctx context.Context, uid string) (*attempts.Attempt, bool, error)
	ReleaseCancel(ctx context.Context, uid string) error
	CancelPending(a *attempts.Attempt) bool
	ClaimEdit(ctx context.Context, uid string) (attempts.EditClaim, error)
	SettleEdit(ctx context.Context, uid string, claim attempts.EditClaim, safe bool) error
	MarkOutcomeUnknown(ctx context.Context, uid, code string) (*attempts.Attempt, error)
	MarkNeedsAttention(ctx context.Context, uid, code string) (*attempts.Attempt, error)
	Reject(ctx context.Context, uid, code string) (*attempts.Attempt, error)
	CheckLease(ctx context.Context, uid, leaseToken string) error
	LockContact(ctx context.Context, principal string) (*attempts.ContactLock, error)
	UnresolvedContactCreates(ctx context.Context) ([]string, error)
	ClaimReconciliation(ctx context.Context, uid string) (*attempts.Pass, bool, error)
	ClaimReconciliationNow(ctx context.Context, uid string) (*attempts.Pass, bool, error)
	ByAttendee(ctx context.Context, attendeeID string) (*attempts.Attempt, error)
	RecordExternal(ctx context.Context, e attempts.External, seen attempts.Seen) (*attempts.Attempt, bool, error)
	SeenAttendee(ctx context.Context, attendeeID string) (attempts.Seen, error)
	Unsettled(ctx context.Context) ([]string, error)
	ReconcilableAttempts(ctx context.Context) ([]string, error)
	PurgeExpired(ctx context.Context, eventEnd attempts.EventEnd, r attempts.Retention) (int, error)
}

// Safe error codes recorded on attempts. They are returned to the client.
const (
	// CodeAlreadyRegistered means a Cvent contact with the person's email
	// already has a registration for the event, made outside this attempt.
	// It is neither linked to the person nor duplicated.
	CodeAlreadyRegistered = "already_registered"
	// CodeContactAmbiguous means several Cvent contacts carry the person's
	// LFID; an operator decides which one is theirs.
	CodeContactAmbiguous = "contact_ambiguous"
	// CodeContactOutcomeUnknown means a contact create may have taken effect
	// but could not be found again. No attendee was created.
	CodeContactOutcomeUnknown = "contact_outcome_unknown"
	// CodeCventRejected means Cvent refused a write, so nothing was created.
	CodeCventRejected = "cvent_rejected"
	// CodeUpstreamUnavailable means Cvent could not be used before any
	// attendee write. Nothing was created; the person may try again.
	CodeUpstreamUnavailable = "upstream_unavailable"
	// CodeCventAccessDenied means Cvent refused the service's own
	// credentials (a 401 or 403, for the request or for its item): they lack the access
	// registration needs. Nothing was created, and submitting again cannot
	// help until an operator fixes the credentials, so the person is sent to
	// Cvent.
	CodeCventAccessDenied = "cvent_access_denied"
	// CodeCreateOutcomeUnknown means the attendee create may have taken
	// effect. It is reconciled, never sent again.
	CodeCreateOutcomeUnknown = "create_outcome_unknown"
	// CodeProfileIncomplete means a Cvent contact had to be created but the
	// person's LFX profile has no given or family name that Cvent accepts.
	// Cvent refuses to register a contact without both. Nothing was written.
	CodeProfileIncomplete = "profile_incomplete"
	// CodeContactIncomplete means the person's Cvent contact has no first or
	// last name, so Cvent would refuse to register it. Contacts are never
	// overwritten from LFX. Nothing was written.
	CodeContactIncomplete = "contact_incomplete"
	// CodeContactUnlinked means Cvent refused a new contact for the person
	// while a contact with their email exists that does not carry their LFID.
	// That contact is never reused, and Cvent accounts that hold one contact
	// per email refuse another, so the person registers on Cvent. Nothing was
	// created.
	CodeContactUnlinked = "contact_unlinked"
	// CodeReregistrationRefused means Cvent refused to register the person's
	// cancelled attendee again with the submission's values. Submitting the
	// same again would be refused again, so the person registers on Cvent.
	// Nothing was changed.
	CodeReregistrationRefused = "reregistration_refused"
)

// errNoProfiles means the Registrar has no profile reader, so it cannot name
// a new contact. Only a misconfigured Registrar gets it.
var errNoProfiles = errors.New("registrar has no profile reader")

// errProfileIncomplete means the profile lacks a name Cvent accepts.
var errProfileIncomplete = errors.New("profile has no usable given and family name")

// contactCreateMargin ends the contact create this long before the contact
// lock expires, so no other attempt can take the lock while it may still be
// processed.
const contactCreateMargin = 10 * time.Second

// cancelledStatus is the Cvent status of a cancelled attendee, which does not
// stand in the way of a new registration.
const cancelledStatus = "Cancelled"

// StateError means the attempt store could not be used. Nothing was sent to
// Cvent after the failure; the caller retries later.
type StateError struct {
	Err error
}

func (e *StateError) Error() string { return "registration state unavailable: " + e.Err.Error() }

func (e *StateError) Unwrap() error { return e.Err }

// ErrNoEmail means the token carries no email, so no Cvent contact can be
// found or created for the person.
var ErrNoEmail = errors.New("registrant has no email")

// Registrant is the person being registered: the signed-in person, from their
// token only, or someone they register (RegisteredBy).
type Registrant struct {
	// Principal is the LFID username; it is the Cvent contact's sourceId.
	Principal string
	Email     string
	// EmailVerified says the identity provider verified Email. Only then may
	// a read find the person's registration by email.
	EmailVerified bool
	// RegisteredBy is the signed-in person who registers this one, when they
	// are not the same; Principal and Email are then the attendee's, resolved
	// from the email the registrar gave.
	RegisteredBy string
	// RegisteredByEmail is RegisteredBy's address, from their token, where
	// they are told the person was registered; empty for no notice. It is
	// never sent to Cvent or logged.
	RegisteredByEmail string
}

// ErrAlreadyRegistered means the attendee holds a registration, or an attempt
// at one, under another Idempotency-Key: the registrar is told nothing more.
var ErrAlreadyRegistered = errors.New("the attendee is already registered")

// CreateRequest is one submission. Answers are personal data: they are sent
// to Cvent once and never stored or logged.
type CreateRequest struct {
	EventUID       string
	IdempotencyKey string
	Submission     Submission
	// Attribution is the raw marketing attribution; only allow-listed keys
	// reach Cvent (see ReferenceID).
	Attribution map[string]string
	// Contact is the contact details the person confirmed or edited on the
	// form. Without it a new contact is filled from their LFX profile.
	Contact *ContactDetails
	// Admit runs once a submission is known to be new, before Cvent is read.
	// An error ends the request with nothing recorded.
	// Redeemed, if set, is told of the new attempt that registers with code.
	Redeemed func(ctx context.Context, a *attempts.Attempt, code string)
	Admit    func() error
}

// Registrar creates registrations in Cvent, recording each attempt first.
type Registrar struct {
	tickets *Tickets
	cvent   Writer
	store   Attempts
	// profiles names and fills new Cvent contacts; without it no contact is
	// created.
	profiles Profiles
	// rs is the reconciliation schedule and state.
	rs reconcileState
	// attendees and syncClaims run the daily sync of registrations made in
	// Cvent; nil turns it off.
	attendees  EventAttendees
	syncClaims SyncClaims
	metrics    *metrics
	// quota is the Cvent daily-quota pause background work follows. It is
	// the registrar's own unless WithQuotaGate shares its client's.
	quota      cvent.QuotaGate
	ownedQuota bool
	// confirmDelays are the waits before each read of a new registration's
	// attendee within its request (confirmInRequest); none leaves it to
	// reconciliation.
	confirmDelays []time.Duration
	confirmBudget time.Duration
	// cancelDelays are the waits before each read of a cancelled attendee
	// within the cancellation's request (confirmCancelInRequest); none
	// leaves it to reconciliation.
	cancelDelays []time.Duration
	cancelBudget time.Duration
	// now is the clock the discount steps' windows count by.
	now func() time.Time
}

// NewRegistrar returns a Registrar.
func NewRegistrar(tickets *Tickets, writer Writer, store Attempts, opts ...Option) *Registrar {
	r := &Registrar{tickets: tickets, cvent: writer, store: store, rs: newReconcileState(), metrics: newMetrics(nil),
		quota: &cvent.LocalQuotaGate{}, ownedQuota: true,
		confirmDelays: confirmDelays, confirmBudget: confirmBudget,
		cancelDelays: cancelDelays, cancelBudget: cancelBudget, now: time.Now}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// WithQuotaGate makes background work follow the Cvent daily-quota pause its
// Cvent client shares, rather than one of its own.
func WithQuotaGate(g cvent.QuotaGate) Option {
	return func(r *Registrar) { r.quota, r.ownedQuota = g, false }
}

// Option configures a Registrar.
type Option func(*Registrar)

// Profiles reads a person's LFX profile, by username.
type Profiles interface {
	Profile(ctx context.Context, username string) (profile.Profile, error)
}

// WithProfiles fills each new Cvent contact with the person's name, company,
// job title and work address from their LFX profile.
func WithProfiles(p Profiles) Option {
	return func(r *Registrar) { r.profiles = p }
}

// CheckDiscount says what a discount code does to a ticket's price; see
// Tickets.CheckDiscount.
func (r *Registrar) CheckDiscount(ctx context.Context, eventUID, registrationTypeID, admissionItemID, code string) (*DiscountCheck, error) {
	return r.tickets.CheckDiscount(ctx, eventUID, registrationTypeID, admissionItemID, code)
}

// FallbackURL returns the event's configured Cvent registration page.
func (r *Registrar) FallbackURL(eventUID string) (string, bool) {
	return r.tickets.FallbackURL(eventUID)
}

// ErrNotOwner means the attempt belongs to someone else.
var ErrNotOwner = errors.New("registration attempt belongs to someone else")

// StatusFor returns the attempt for its attendee, or for whoever registered
// them, which registrar reports. A registrar sees the attempt they made until
// it is cancelled: from then on it is not found for them. It reads the store
// only and fails as Status does.
func (r *Registrar) StatusFor(ctx context.Context, principal, uid string) (a *attempts.Attempt, registrar bool, err error) {
	a, err = r.store.Get(ctx, uid)
	switch {
	case errors.Is(err, attempts.ErrNotFound):
		return nil, false, err
	case err != nil:
		return nil, false, &StateError{Err: err}
	case principal != "" && a.Principal == principal:
		return a, false, nil
	case !r.store.IsRegistrar(a, principal):
		return nil, false, ErrNotOwner
	case a.State == attempts.StateCancelled:
		return nil, false, attempts.ErrNotFound
	}
	return a, true, nil
}

// Status returns the person's attempt. It reads the attempt store only, so it
// works while Cvent is down and after the event is switched off. It fails with
// attempts.ErrNotFound for an unknown attempt, ErrNotOwner for someone else's
// and *StateError when the store cannot be read.
func (r *Registrar) Status(ctx context.Context, principal, uid string) (*attempts.Attempt, error) {
	a, err := r.store.Get(ctx, uid)
	if errors.Is(err, attempts.ErrNotFound) {
		return nil, err
	}
	if err != nil {
		return nil, &StateError{Err: err}
	}
	if principal == "" || a.Principal != principal {
		return nil, ErrNotOwner
	}
	return a, nil
}

// Register registers the person, or returns the attempt the idempotency key
// already recorded, or the attempt that already holds the person's
// reservation for the event.
//
// Errors before an attempt is recorded are returned as they are: config
// errors, ErrNoEmail, attempts.ErrInvalidRequest, attempts.ErrIdempotencyConflict and the
// submission errors of CheckSubmission, or a *StateError. Once an attempt is
// recorded it is returned, in whatever state it reached, and the error is nil
// unless the store failed before any attendee write.
func (r *Registrar) Register(ctx context.Context, who Registrant, req CreateRequest) (*attempts.Attempt, error) {
	if strings.TrimSpace(who.Email) == "" {
		return nil, ErrNoEmail
	}
	code, err := NormalizeCode(req.Submission.DiscountCode)
	if err != nil {
		return nil, err
	}
	if who.RegisteredBy != "" && req.Contact == nil {
		return nil, invalid("contact is required")
	}
	areq := attempts.Request{
		RegisteredBy:       who.RegisteredBy,
		RegistrarEmail:     who.RegisteredByEmail,
		DiscountCode:       code,
		Principal:          who.Principal,
		EventUID:           req.EventUID,
		IdempotencyKey:     req.IdempotencyKey,
		RegistrationTypeID: req.Submission.RegistrationTypeID,
		AdmissionItemID:    req.Submission.AdmissionItemID,
		FormRevision:       req.Submission.FormRevision,
		ReferenceID:        ReferenceID(req.Attribution),
	}
	// A replay is answered from the store alone, even when Cvent is down or
	// the form has changed since.
	prior, err := r.store.Lookup(ctx, areq)
	switch {
	case err == nil:
		return prior, nil
	case errors.Is(err, attempts.ErrNotFound):
	case errors.Is(err, attempts.ErrInvalidRequest), errors.Is(err, attempts.ErrIdempotencyConflict):
		return nil, err
	default:
		return nil, &StateError{Err: err}
	}
	// Checked only for a new submission, so a recorded attempt can still be
	// recovered after its event is switched off.
	if _, err := r.tickets.events.Native(req.EventUID); err != nil {
		return nil, err
	}
	if req.Admit != nil {
		if err := req.Admit(); err != nil {
			return nil, err
		}
	}

	ctx, done := r.metrics.measure(ctx, opSubmission)
	start := time.Now()
	a, uid, err := r.submit(ctx, who, req, areq)
	calls := done()
	// The state the submission returned is counted here; a read back that
	// settles it counts its own (verify, escalate).
	submitted := a
	if a != nil && uid != "" && inRequest(a.State) {
		// Cvent accepted the write, or did not answer: read it back now, so
		// the person is answered confirmed rather than pending.
		a = r.confirmInRequest(ctx, a)
	}
	took := time.Since(start)
	// Only the attempt this submission made, and only when it takes the code:
	// not a reservation another submission holds, nor a free ticket.
	if uid != "" && a != nil && a.Progress.Discount.Step != "" && req.Redeemed != nil {
		req.Redeemed(context.WithoutCancel(ctx), a, code)
	}
	if uid != "" {
		// One line per new submission, so Cvent usage can be read per
		// registration from the logs as well as from the metric.
		state, code := "unrecorded", ""
		if a != nil {
			r.metrics.recordAttempt(ctx, submitted)
			state, code = string(a.State), a.ErrorCode
		}
		slog.InfoContext(ctx, "registration submission finished",
			"event_uid", req.EventUID, "registration_uid", uid,
			"state", state, "error_code", code, "cvent_calls", calls,
			"duration_ms", took.Milliseconds())
	}
	return a, err
}

// submit checks a new submission, claims its attempt and runs the create.
// uid is the attempt this call claimed, empty when it claimed none; the
// attempt is nil when the store failed before recording where it got to.
func (r *Registrar) submit(ctx context.Context, who Registrant, req CreateRequest, areq attempts.Request) (a *attempts.Attempt, uid string, err error) {
	var details *ContactDetails
	if req.Contact != nil {
		checked, err := CheckContact(*req.Contact)
		if err != nil {
			return nil, "", err
		}
		details = &checked
	}
	selection, answers, err := r.tickets.CheckSubmission(ctx, req.EventUID, req.Submission)
	if err != nil {
		return nil, "", err
	}

	// The code the event spells, when it brings the price to zero here.
	areq.DiscountSend = selection.DiscountCode
	areq.DiscountPriceMinor, areq.DiscountCurrency = selection.DiscountPriceMinor, selection.DiscountCurrency
	claim, err := r.store.Claim(ctx, areq)
	var busy *attempts.BusyError
	switch {
	case errors.As(err, &busy):
		// Another attempt holds the reservation: report it, write nothing.
		// A registrar's other key is refused even for their own pending
		// attempt: the key is not recorded, so its retry could not be
		// answered the same way once that attempt settled.
		if who.RegisteredBy != "" {
			return nil, "", ErrAlreadyRegistered
		}
		return busy.Attempt, "", nil
	case errors.Is(err, attempts.ErrIdempotencyConflict):
		return nil, "", err
	case err != nil:
		return nil, "", &StateError{Err: err}
	case !claim.New:
		// The same key was claimed concurrently.
		return claim.Attempt, "", nil
	}
	c := &create{r: r, who: who, details: details, uid: claim.Attempt.UID, lease: claim.LeaseToken,
		leaseExpires: claim.Attempt.LeaseExpires, current: claim.Attempt}
	a, err = c.run(ctx, req.EventUID, selection, answers, areq.ReferenceID)
	return a, c.uid, err
}

// create is one new attempt, from its claim to its attendee write.
type create struct {
	r   *Registrar
	who Registrant
	// details are the contact details the person submitted, already checked;
	// nil fills a new contact from their profile.
	details *ContactDetails
	uid     string
	lease   string
	// leaseExpires is when the lease ends; it is not renewed.
	leaseExpires time.Time
	// current is the attempt as last recorded.
	current *attempts.Attempt
	// found is set once a contact carrying the person's LFID is found, which
	// settles any earlier contact create, even if the attempt then stops.
	found bool
	// createSent is set once this attempt sent a contact create: a contact
	// found afterwards holds what it sent, so it is not updated.
	createSent bool
	// cancelled maps a screened contact's lower-cased ID to its cancelled
	// attendee on the event, if it has one.
	cancelled map[string]string
	// profile reads the person's profile once, when the read was started
	// early (readProfileEarly).
	profile func() (profile.Profile, error)
}

func (c *create) run(ctx context.Context, eventUID string, sel *Selection, answers []cvent.Answer, referenceID string) (*attempts.Attempt, error) {
	logger := slog.With("event_uid", eventUID, "registration_uid", c.uid)

	contactID, stop, err := c.contact(ctx, sel.CventEventID)
	if stop != nil || err != nil {
		return stop, err
	}
	a, err := c.r.store.RecordContact(ctx, c.uid, c.lease, contactID)
	if err != nil {
		return c.leaseOrStateError(ctx, err)
	}
	c.current = a

	answers = c.answerFromContact(ctx, sel, answers)

	// From here the attendee may exist in Cvent, so the outcome is recorded
	// even if the caller goes away.
	cancelledID := c.cancelled[strings.ToLower(contactID)]
	if cancelledID != "" {
		a, err = c.r.store.MarkReaccepting(ctx, c.uid, c.lease, cancelledID)
	} else {
		a, err = c.r.store.MarkCreating(ctx, c.uid, c.lease)
	}
	if err != nil {
		return c.leaseOrStateError(ctx, err)
	}
	c.current = a
	wctx := context.WithoutCancel(ctx)

	if cancelledID != "" {
		return c.reaccept(ctx, wctx, logger, eventUID, sel, contactID, cancelledID, answers)
	}
	attendeeID, err := c.r.cvent.CreateAttendee(wctx, cvent.NewAttendee{
		EventID:            sel.CventEventID,
		ContactID:          contactID,
		AdmissionItemID:    sel.Ticket.AdmissionItemID,
		RegistrationTypeID: sel.Ticket.RegistrationTypeID,
		RegistrationPathID: sel.Ticket.RegistrationPathID,
		Answers:            answers,
		// The LFX confirmation email replaces Cvent's.
		SendEmail:   false,
		ReferenceID: referenceID,
	})
	switch {
	case err == nil:
		a, err = c.r.store.MarkAwaiting(wctx, c.uid, attendeeID)
	case writeNotProcessed(err):
		if AccessDenied(err) {
			logger.ErrorContext(ctx, "cvent attendee create refused: cvent refused the service's credentials",
				deniedAttrs(err)...)
		} else {
			logger.WarnContext(ctx, "cvent attendee create refused", log.ErrKey, err)
			// The form it was checked against may have changed in Cvent.
			c.r.tickets.Forget(ctx, sel.CventEventID)
		}
		a, err = c.r.store.Reject(wctx, c.uid, refusalCode(err))
	default:
		logger.ErrorContext(ctx, "cvent attendee create outcome unknown", log.ErrKey, err)
		a, err = c.r.store.MarkOutcomeUnknown(wctx, c.uid, CodeCreateOutcomeUnknown)
	}
	if err != nil {
		// The attempt stays creating_in_cvent, which keeps the reservation
		// until reconciliation establishes the outcome.
		logger.ErrorContext(ctx, "registration outcome not recorded", log.ErrKey, err)
		return c.current, nil
	}
	return a, nil
}

// reaccept registers the person's cancelled attendee again, since Cvent
// refuses a second attendee for the contact. The attempt recorded the
// attendee before the write (MarkReaccepting), so even when the outcome is
// unknown or not recorded, reconciliation reads it back; until Cvent shows it
// Accepted, which takes seconds, the attempt waits.
//
// Cvent merges answers into the attendee's, so each question of the form the
// person did not answer is sent cleared: an answer from the cancelled
// registration must not carry over. On LF's account Cvent refuses to clear
// some questions (422, Dec 15), and its API does not show which, so when it
// refuses the values the re-acceptance is sent again clearing fewer: first
// keeping the sensitive questions and the checkbox questions (opt-ins among
// them) cleared, then each kind alone, then none (see clearings). A refused
// write changed nothing, so sending again is safe.
func (c *create) reaccept(ctx, wctx context.Context, logger *slog.Logger, eventUID string, sel *Selection,
	contactID, attendeeID string, answers []cvent.Answer) (*attempts.Attempt, error) {
	// The event was checked as native before the attempt; without its
	// configuration every question counts as sensitive.
	event, _ := c.r.tickets.events.Native(eventUID)
	tries := clearings(sel.Questions, event.ReusableQuestions(), answers)
	var err error
	var sent []cvent.Answer
	for i, try := range tries {
		sent = try
		err = c.r.cvent.ReacceptAttendee(wctx, cvent.Reacceptance{
			AttendeeID:         attendeeID,
			EventID:            sel.CventEventID,
			ContactID:          contactID,
			AdmissionItemID:    sel.Ticket.AdmissionItemID,
			RegistrationTypeID: sel.Ticket.RegistrationTypeID,
			Answers:            try,
		})
		if i == len(tries)-1 || !valuesRefused(err) {
			break
		}
		logger.WarnContext(ctx, "cvent refused the re-acceptance's cleared questions; sending it again clearing fewer",
			"questions_cleared", len(try)-len(answers), "questions_to_clear", len(tries[i+1])-len(answers))
	}
	var a *attempts.Attempt
	switch {
	case err == nil:
		logger.InfoContext(ctx, "cancelled cvent attendee registered again",
			"questions_cleared", len(sent)-len(answers), "questions_not_cleared", len(tries[0])-len(sent))
		a, err = c.r.store.MarkAwaiting(wctx, c.uid, attendeeID)
	case writeNotProcessed(err):
		code := refusalCode(err)
		switch {
		case AccessDenied(err):
			logger.ErrorContext(ctx, "cvent attendee re-acceptance refused: cvent refused the service's credentials",
				deniedAttrs(err)...)
		case valuesRefused(err):
			code = CodeReregistrationRefused
			logger.WarnContext(ctx, "cvent attendee re-acceptance refused", "error_code", code, log.ErrKey, err)
		default:
			logger.WarnContext(ctx, "cvent attendee re-acceptance refused", log.ErrKey, err)
		}
		if !AccessDenied(err) {
			// The form it was checked against may have changed in Cvent.
			c.r.tickets.Forget(ctx, sel.CventEventID)
		}
		a, err = c.r.store.Reject(wctx, c.uid, code)
	default:
		logger.ErrorContext(ctx, "cvent attendee re-acceptance outcome unknown; reconciliation reads it back",
			log.ErrKey, err)
		a, err = c.r.store.MarkAwaiting(wctx, c.uid, attendeeID)
	}
	if err != nil {
		// The attempt stays creating_in_cvent with the attendee recorded:
		// reconciliation reads it back.
		logger.ErrorContext(ctx, "registration outcome not recorded", log.ErrKey, err)
		return c.current, nil
	}
	return a, nil
}

// clearings are the answer sets a re-acceptance tries, in order: the answers
// with every other question of the form cleared; then with the other
// questions the edit form hides as sensitive, and the checkbox questions,
// cleared; then those naming a sensitive topic and the checkbox questions;
// then the hidden ones alone, those naming a sensitive topic alone, and the
// checkbox questions alone; then the answers alone. A set equal to one tried
// before it is left out.
//
// A checkbox (MultiChoice) question the person left blank is cleared in every
// set it can be: an empty one is how a person says no, so a marketing opt-in
// from the cancelled registration is not kept when they did not tick it again
// (lfx-self-serve#7587). The question Cvent refused to clear on LF's account
// is a single choice ("Test").
func clearings(questions []cvent.Question, reusable []string, answers []cvent.Answer) [][]cvent.Answer {
	hidden := func(q cvent.Question) bool { return hiddenOnEdit(reusable, q) }
	either := func(a, b func(cvent.Question) bool) func(cvent.Question) bool {
		return func(q cvent.Question) bool { return a(q) || b(q) }
	}
	out := [][]cvent.Answer{withCleared(questions, answers, func(cvent.Question) bool { return true })}
	for _, clear := range []func(cvent.Question) bool{
		either(hidden, isCheckbox),
		either(looksSensitive, isCheckbox),
		hidden,
		looksSensitive,
		isCheckbox,
		func(cvent.Question) bool { return false },
	} {
		next := withCleared(questions, answers, clear)
		if !slices.ContainsFunc(out, func(tried []cvent.Answer) bool { return sameClears(tried, next) }) {
			out = append(out, next)
		}
	}
	return out
}

// isCheckbox reports whether a question is answered with checkboxes.
func isCheckbox(q cvent.Question) bool { return q.Type == "MultiChoice" }

// sameClears reports whether two answer sets clear the same questions. Both
// hold the same answers first, then the cleared questions in form order.
func sameClears(a, b []cvent.Answer) bool {
	return slices.EqualFunc(a, b, func(x, y cvent.Answer) bool { return cvent.SameID(x.QuestionID, y.QuestionID) })
}

// withCleared returns the answers, with every other question of the form
// that clear selects added with no values, which clears it.
func withCleared(questions []cvent.Question, answers []cvent.Answer, clear func(cvent.Question) bool) []cvent.Answer {
	out := slices.Clone(answers)
	for _, q := range questions {
		if clear(q) && !slices.ContainsFunc(answers, func(a cvent.Answer) bool { return cvent.SameID(a.QuestionID, q.ID) }) {
			out = append(out, cvent.Answer{QuestionID: q.ID, Values: []string{}})
		}
	}
	return out
}

// contact returns the Cvent contact to register. When the attempt ends
// before any attendee write, it returns the attempt as recorded instead.
//
// Only a contact whose sourceId is the person's LFID is used: an email match
// alone is not proof of identity, so a contact found by email alone is never
// reused, and a new one with the LFID is created instead. Each lookup lists
// the contacts with the email and those with the LFID, whatever their email,
// and checks every one for a registration on the event, which is reported,
// not linked or duplicated.
//
// The contact is created under the person's contact lock, after listing the
// contacts again, so two attempts, for this event or another, cannot both
// create one; that would make every later registration ambiguous. The lock
// records the create before it is sent and keeps that record while its
// outcome is unknown, so no other contact is created for the person until the
// contact turns up or an operator, having checked Cvent, deletes the lock.
// Lookups by these attempts and by CheckContactCreates look for it; after
// attempts.ContactAbsentLookups spaced lookups miss it, an operator is asked.
func (c *create) contact(ctx context.Context, cventEventID string) (string, *attempts.Attempt, error) {
	contacts, err := c.lookup(ctx)
	if err != nil {
		return c.stop(ctx, CodeUpstreamUnavailable, err)
	}
	if c.details != nil && c.who.RegisteredBy == "" && len(c.owned(contacts)) == 1 {
		c.readProfileEarly(ctx)
		defer c.awaitProfile()
	}
	if id, stop, done, err := c.screen(ctx, cventEventID, contacts); done {
		return id, stop, err
	}

	lock, err := c.r.store.LockContact(ctx, c.who.Principal)
	if err != nil {
		return c.stop(ctx, CodeUpstreamUnavailable, err)
	}
	defer lock.Release(context.WithoutCancel(ctx))
	contacts, err = c.lookupBeforeCreate(ctx)
	if err != nil {
		return c.stop(ctx, CodeUpstreamUnavailable, err)
	}
	if id, stop, done, err := c.screen(ctx, cventEventID, contacts); done {
		if id != "" || c.found {
			lock.Resolve()
		}
		return id, stop, err
	}
	if lock.CreateBlocked() {
		lock.RecordEmptyLookup()
		c.r.escalateContact(ctx, lock)
		return c.blocked(ctx, lock, nil)
	}
	// The attempt may have been superseded while it waited.
	if err := c.r.store.CheckLease(ctx, c.uid, c.lease); err != nil {
		a, err := c.leaseOrStateError(ctx, err)
		return "", a, err
	}
	// Read before the create is recorded, so a failure leaves nothing
	// uncertain and the person can simply submit again.
	newContact, err := c.newContact(ctx)
	if errors.Is(err, errProfileIncomplete) {
		return c.stop(ctx, CodeProfileIncomplete, nil)
	}
	if err != nil {
		return c.stop(ctx, CodeUpstreamUnavailable, err)
	}
	id, err := c.createContact(ctx, lock, newContact)
	if valuesRefused(err) && newContact.HasDetails() {
		// Cvent refused it, so nothing was created. Company, title or
		// address in a form Cvent does not accept, whether from the profile
		// or as the person submitted them, must not stop the person
		// registering: create the contact once more without them. The names
		// stay: Cvent does not register a contact without them.
		slog.WarnContext(ctx, "cvent refused the contact's details; creating it with names only",
			"registration_uid", c.uid, log.ErrKey, err)
		lock.Resolve()
		id, err = c.createContact(ctx, lock, cvent.NewContact{Email: newContact.Email, SourceID: newContact.SourceID,
			FirstName: newContact.FirstName, LastName: newContact.LastName})
	}
	var lost *lockLostError
	switch {
	case errors.As(err, &lost):
		return c.stop(ctx, CodeUpstreamUnavailable, lost.err)
	case err == nil:
		lock.Resolve()
		return id, nil, nil
	case valuesRefused(err) && len(contacts) > 0:
		// None of the contacts listed carries the LFID, or it would have been
		// used: each has the person's email alone, and is never reused. Cvent
		// accounts that hold one contact per email refuse the new one while
		// it exists. Nothing was created.
		lock.Resolve()
		return c.stop(ctx, CodeContactUnlinked, err)
	case writeNotProcessed(err):
		lock.Resolve()
		return c.stop(ctx, refusalCode(err), err)
	}
	// The contact may exist: look for it before deciding anything.
	slog.WarnContext(ctx, "cvent contact create outcome unknown", "registration_uid", c.uid, log.ErrKey, err)
	contacts, err = c.lookup(ctx)
	if err != nil {
		return c.blocked(ctx, lock, err)
	}
	if id, stop, done, err := c.screen(ctx, cventEventID, contacts); done {
		if id != "" || c.found {
			lock.Resolve()
		}
		return id, stop, err
	}
	return c.blocked(ctx, lock, nil)
}

// lockLostError means the contact lock could not record the create, which
// was therefore not sent.
type lockLostError struct{ err error }

func (e *lockLostError) Error() string { return "contact lock: " + e.err.Error() }

// createContact records the create on the lock, then sends it, ending before
// the lock expires. The lookups may have outlasted the lock: recording fails
// if another attempt took it over, and nothing is sent.
func (c *create) createContact(ctx context.Context, lock *attempts.ContactLock, contact cvent.NewContact) (string, error) {
	expires, err := lock.MarkCreating(ctx)
	if err != nil {
		return "", &lockLostError{err: err}
	}
	createCtx, cancel := context.WithDeadline(ctx, expires.Add(-contactCreateMargin))
	defer cancel()
	c.createSent = true
	return c.r.cvent.CreateContact(createCtx, contact)
}

// newContact is the contact to create for the person: email and LFID, with
// the contact details they submitted, checked by CheckContact. Without
// submitted details, their name, company, job title and work address come
// from their LFX profile when it has them. Cvent registers no contact without
// a first and last name, so a profile without a given and family name Cvent
// accepts fails with errProfileIncomplete; any other missing detail is left
// out.
func (c *create) newContact(ctx context.Context) (cvent.NewContact, error) {
	if c.details != nil {
		return c.details.contact(c.who.Email, c.who.Principal), nil
	}
	contact := cvent.NewContact{Email: c.who.Email, SourceID: c.who.Principal}
	if c.r.profiles == nil {
		// Without names the contact could never be registered, and it would
		// never be filled in later.
		return contact, errNoProfiles
	}
	p, err := c.r.profiles.Profile(ctx, c.who.Principal)
	if err != nil {
		return contact, err
	}
	// Kept for the questions answered from the contact.
	c.profile = func() (profile.Profile, error) { return p, nil }
	contact = detailsFromProfile(p).contact(c.who.Email, c.who.Principal)
	if strings.TrimSpace(contact.FirstName) == "" || strings.TrimSpace(contact.LastName) == "" {
		return contact, errProfileIncomplete
	}
	return contact, nil
}

// lookupBeforeCreate lists the contacts as lookup does, but by email and by
// LFID in two requests: it is the last look before a contact is created, so
// a contact carrying the LFID under an older email is found even if Cvent
// ignored part of lookup's combined filter, rather than given a twin, which
// would leave every later submission ambiguous.
func (c *create) lookupBeforeCreate(ctx context.Context) ([]cvent.Contact, error) {
	byEmail, err := c.r.cvent.ListContactsByEmail(ctx, c.who.Email)
	if err != nil {
		return nil, err
	}
	byLFID, err := c.r.cvent.ListContactsBySourceID(ctx, c.who.Principal)
	if err != nil {
		return nil, err
	}
	contacts := byEmail
	for _, contact := range byLFID {
		if !slices.ContainsFunc(byEmail, func(e cvent.Contact) bool { return strings.EqualFold(e.ID, contact.ID) }) {
			contacts = append(contacts, contact)
		}
	}
	return contacts, nil
}

// readProfileEarly starts reading the person's profile while screening reads
// Cvent: the person submitted details and has a contact carrying their LFID,
// so changes will compare the details with the profile. A person whose
// contact is created from their details has no profile read.
func (c *create) readProfileEarly(ctx context.Context) {
	if c.r.profiles == nil {
		return
	}
	c.profile = sync.OnceValues(func() (profile.Profile, error) { return c.r.profiles.Profile(ctx, c.who.Principal) })
	go func() { _, _ = c.profile() }()
}

// awaitProfile waits for a profile read started early, so none outlives the
// contact lookup, as when screening ends the attempt.
func (c *create) awaitProfile() {
	if c.profile != nil {
		_, _ = c.profile()
	}
}

// lookup lists, in one Cvent request, the contacts with the person's email
// and those carrying the LFID, so a contact created before the person changed
// email is found too. Those with the email come first, as screening reads
// them.
func (c *create) lookup(ctx context.Context) ([]cvent.Contact, error) {
	contacts, err := c.r.cvent.ListContactsByEmailOrSourceID(ctx, c.who.Email, c.who.Principal)
	if err != nil {
		return nil, err
	}
	byEmail := func(contact cvent.Contact) bool { return strings.EqualFold(contact.Email, c.who.Email) }
	return append(slices.DeleteFunc(slices.Clone(contacts), func(x cvent.Contact) bool { return !byEmail(x) }),
		slices.DeleteFunc(contacts, byEmail)...), nil
}

// blocked rejects the attempt while a contact create whose outcome is unknown
// blocks another. It logs the lock's key, which names no person.
func (c *create) blocked(ctx context.Context, lock *attempts.ContactLock, cause error) (string, *attempts.Attempt, error) {
	slog.ErrorContext(ctx, "contact creation blocked while a contact create outcome is unknown",
		"registration_uid", c.uid, "contact_lock", lock.Key(), log.ErrKey, cause)
	return c.stop(ctx, CodeContactOutcomeUnknown, cause)
}

// screen checks every contact for a registration on the event, then picks
// the one carrying the person's LFID. done is false when no contact carries
// it. Each listing is screened in full: a contact checked in an earlier one,
// such as before waiting for the contact lock, may have been registered since.
func (c *create) screen(ctx context.Context, cventEventID string, contacts []cvent.Contact) (string, *attempts.Attempt, bool, error) {
	checked := map[string]bool{}
	for _, contact := range contacts {
		if checked[strings.ToLower(contact.ID)] {
			continue
		}
		registered, cancelledID, err := c.registered(ctx, cventEventID, contact.ID)
		if err != nil {
			id, a, err := c.stop(ctx, CodeUpstreamUnavailable, err)
			return id, a, true, err
		}
		if registered {
			id, a, err := c.stop(ctx, CodeAlreadyRegistered, nil)
			return id, a, true, err
		}
		checked[strings.ToLower(contact.ID)] = true
		if c.cancelled == nil {
			c.cancelled = map[string]string{}
		}
		c.cancelled[strings.ToLower(contact.ID)] = cancelledID
	}
	return c.pick(ctx, contacts)
}

// pick uses the one contact carrying the person's LFID, or ends the attempt
// for an operator when several do. done is false when none does.
func (c *create) pick(ctx context.Context, contacts []cvent.Contact) (string, *attempts.Attempt, bool, error) {
	switch owned := c.owned(contacts); len(owned) {
	case 0:
		return "", nil, false, nil
	case 1:
		return c.useContact(ctx, owned[0])
	default:
		a, err := c.needsAttention(ctx, CodeContactAmbiguous)
		return "", a, true, err
	}
}

// owned returns the contacts whose sourceId is the person's LFID.
func (c *create) owned(contacts []cvent.Contact) []cvent.Contact {
	var out []cvent.Contact
	for _, contact := range contacts {
		if contact.SourceID == c.who.Principal {
			out = append(out, contact)
		}
	}
	return out
}

// registered reports whether the contact has a registration for the event
// that is not cancelled, and otherwise the ID of its cancelled attendee on the
// event, if any.
func (c *create) registered(ctx context.Context, cventEventID, contactID string) (bool, string, error) {
	attendees, err := c.r.cvent.ListAttendeesForContact(ctx, cventEventID, contactID)
	if err != nil {
		return false, "", err
	}
	cancelledID := ""
	for _, a := range attendees {
		if !strings.EqualFold(a.Status, cancelledStatus) {
			return true, "", nil
		}
		// Cvent holds at most one attendee per contact and event.
		if cvent.IsID(a.ID) {
			cancelledID = a.ID
		}
	}
	return false, cancelledID, nil
}

// stop rejects the attempt before any attendee write, which releases the
// person's reservation.
func (c *create) stop(ctx context.Context, code string, cause error) (string, *attempts.Attempt, error) {
	if code == CodeUpstreamUnavailable && AccessDenied(cause) {
		code = CodeCventAccessDenied
	}
	if code == CodeCventAccessDenied {
		// An operator must fix the credentials: no retry will succeed.
		slog.ErrorContext(ctx, "registration stopped: cvent refused the service's credentials",
			"registration_uid", c.uid, "error_code", code, log.ErrKey, cause)
	} else {
		slog.WarnContext(ctx, "registration stopped before create", "registration_uid", c.uid,
			"error_code", code, log.ErrKey, cause)
	}
	a, err := c.r.store.Reject(ctx, c.uid, code)
	if err != nil {
		// The lease expires and a later attempt closes this one.
		return "", nil, &StateError{Err: err}
	}
	return "", a, nil
}

// needsAttention keeps the reservation for an operator, before any attendee
// write.
func (c *create) needsAttention(ctx context.Context, code string) (*attempts.Attempt, error) {
	slog.ErrorContext(ctx, "registration needs attention", "registration_uid", c.uid, "error_code", code)
	a, err := c.r.store.MarkNeedsAttention(ctx, c.uid, code)
	if err != nil {
		return nil, &StateError{Err: err}
	}
	c.r.metrics.recordNeedsAttention(ctx, code)
	return a, nil
}

// leaseOrStateError handles a failed update before the attendee write. A lost
// lease means the attempt was closed or superseded, so it is reported as it
// now is; nothing is written to Cvent.
func (c *create) leaseOrStateError(ctx context.Context, err error) (*attempts.Attempt, error) {
	if !errors.Is(err, attempts.ErrLeaseLost) {
		return nil, &StateError{Err: err}
	}
	slog.WarnContext(ctx, "registration lease lost before create", "registration_uid", c.uid)
	a, getErr := c.r.store.Get(ctx, c.uid)
	if getErr != nil {
		return nil, &StateError{Err: getErr}
	}
	return a, nil
}

// writeNotProcessed reports whether a Cvent write definitely did not take
// effect. Only ReasonOutcomeUnknown, or an error that is not from the client
// at all, leaves the outcome open.
func writeNotProcessed(err error) bool {
	var e *cvent.Error
	return errors.As(err, &e) && e.Reason != cvent.ReasonOutcomeUnknown
}

// valuesRefused reports whether Cvent refused a write for the values it
// carried (400 or 422), as it does for one over a field's limit. Credential,
// rate and quota failures are not about the values, so sending fewer would
// not help.
func valuesRefused(err error) bool {
	var e *cvent.Error
	return errors.As(err, &e) && (e.Reason == cvent.ReasonItemRejected || e.Reason == cvent.ReasonRejected) &&
		(e.Status == http.StatusBadRequest || e.Status == http.StatusUnprocessableEntity)
}

// refusalCode is the safe code recorded for a write Cvent did not process.
func refusalCode(err error) string {
	if AccessDenied(err) {
		return CodeCventAccessDenied
	}
	var e *cvent.Error
	if errors.As(err, &e) {
		switch e.Reason {
		case cvent.ReasonItemRejected, cvent.ReasonRejected, cvent.ReasonNotFound, cvent.ReasonInvalidInput:
			return CodeCventRejected
		}
	}
	return CodeUpstreamUnavailable
}

// deniedAttrs are the log attributes of a Cvent failure: the error, and the
// cvent_access_denied code operators alert on when Cvent refused the
// service's own credentials.
func deniedAttrs(err error) []any {
	attrs := []any{log.ErrKey, err}
	if AccessDenied(err) {
		attrs = append(attrs, "error_code", CodeCventAccessDenied)
	}
	return attrs
}

// AccessDenied reports whether Cvent refused the service's own credentials:
// a 401 or 403 for the request, or for its item in a batch write. The daily
// quota is a 429, so it is never taken for refused credentials.
func AccessDenied(err error) bool {
	var e *cvent.Error
	if !errors.As(err, &e) {
		return false
	}
	switch e.Reason {
	case cvent.ReasonUnauthorized, cvent.ReasonForbidden:
		return true
	case cvent.ReasonItemRejected:
		return e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden
	}
	return false
}
