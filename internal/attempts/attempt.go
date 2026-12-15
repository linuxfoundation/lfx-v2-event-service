// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package attempts keeps the durable, answer-free state of registration
// attempts in NATS KV: idempotency, the per-person/event reservation and the
// progress of each attempt. Question answers and raw request or Cvent bodies
// are never stored.
package attempts

import (
	"errors"
	"regexp"
	"time"
)

// State is where an attempt is in the registration flow.
type State string

// Attempt states. The usual path is started -> creating_in_cvent ->
// awaiting_confirmation -> confirmed.
const (
	// StateStarted means the attempt holds the reservation and no attendee
	// write has begun. It holds it only while its lease lasts.
	StateStarted State = "started"
	// StateCreatingInCvent is recorded before the attendee POST is sent.
	// From here on Cvent may hold an attendee, so the reservation is kept
	// whatever happens to the lease.
	StateCreatingInCvent State = "creating_in_cvent"
	// StateAwaitingConfirmation means Cvent returned an attendee ID that has
	// not yet been read back as accepted with nothing owed.
	StateAwaitingConfirmation State = "awaiting_confirmation"
	// StateConfirmed means the registration was verified in Cvent.
	StateConfirmed State = "confirmed"
	// StateRejected means no attendee was created; the person may try again.
	StateRejected State = "rejected"
	// StateOutcomeUnknown means Cvent may have created the attendee. It is
	// reconciled, never retried blindly.
	StateOutcomeUnknown State = "outcome_unknown"
	// StateFailedNeedsAttention means automated recovery could not establish
	// a safe result; an operator decides.
	StateFailedNeedsAttention State = "failed_needs_attention"
	// StateCancelled means the Cvent cancellation was confirmed.
	StateCancelled State = "cancelled"
)

// holdsReservation reports whether an attempt in this state blocks another
// attempt for the same person and event. Only rejected and cancelled attempts
// release it; an expired started attempt is released by superseding it.
func (s State) holdsReservation() bool {
	return s != StateRejected && s != StateCancelled
}

// ErrorAbandonedBeforeCreate is the error code of a started attempt whose
// lease expired before any attendee write began, closed when a new attempt
// superseded it.
const ErrorAbandonedBeforeCreate = "abandoned_before_create"

// transitions lists the states each state may move to.
var transitions = map[State][]State{
	StateStarted:              {StateCreatingInCvent, StateRejected, StateFailedNeedsAttention},
	StateCreatingInCvent:      {StateAwaitingConfirmation, StateRejected, StateOutcomeUnknown, StateFailedNeedsAttention},
	StateAwaitingConfirmation: {StateConfirmed, StateOutcomeUnknown, StateFailedNeedsAttention},
	StateOutcomeUnknown:       {StateAwaitingConfirmation, StateConfirmed, StateRejected, StateFailedNeedsAttention},
	StateFailedNeedsAttention: {StateAwaitingConfirmation, StateConfirmed, StateRejected, StateCancelled},
	StateConfirmed:            {StateCancelled},
}

// Attempt is one registration attempt, as stored, with identity decrypted.
type Attempt struct {
	UID                string
	EventUID           string
	Principal          string
	State              State
	ErrorCode          string
	RegistrationTypeID string
	AdmissionItemID    string
	// Origin is OriginCvent for a registration made in Cvent and linked to
	// the person (#13); empty for one made through this service.
	Origin     string
	ContactID  string
	AttendeeID string
	// ReferenceID is the attribution sent with the attendee create.
	ReferenceID string
	// ConfirmationNumber is set once confirmed. Protect it like identity.
	ConfirmationNumber string
	CreatedAt          time.Time
	UpdatedAt          time.Time
	// LeaseExpires is when a started attempt stops holding the reservation.
	LeaseExpires time.Time
	// ReacceptAttendeeID is set when the attempt registers the person's
	// cancelled Cvent attendee again rather than creating one.
	ReacceptAttendeeID string
	Progress           Progress
}

// Progress is the answer-free recovery and publication progress.
type Progress struct {
	// ReconcileCount counts the reconciliation passes in the current state.
	ReconcileCount int `json:"reconcile_count,omitempty"`
	// Misses counts the passes in the current state that read Cvent and could
	// not settle the attempt. Passes that could not read it do not count.
	Misses int `json:"misses,omitempty"`
	// PassToken and PassExpires are the lease of the reconciliation pass in
	// flight, kept across the state changes it makes.
	PassToken        string    `json:"pass_token,omitempty"`
	PassExpires      time.Time `json:"pass_expires,omitzero"`
	LastReconciledAt time.Time `json:"last_reconciled_at,omitzero"`
	// PublishedState is the last state published to the index and FGA.
	PublishedState State `json:"published_state,omitempty"`
	// PublishSent records that a publication was claimed and may have
	// reached the index or FGA, even when none was recorded as done: a
	// request can land after its reply was lost, or land in part. It is never
	// cleared, so what was sent is later corrected or deleted.
	PublishSent bool `json:"publish_sent,omitempty"`
	// PublishToken and PublishExpires are the claim of the publication in
	// flight (ClaimPublication).
	PublishToken   string    `json:"publish_token,omitempty"`
	PublishExpires time.Time `json:"publish_expires,omitzero"`
	// CancelSentAt is when the registrant's cancellation was last sent to
	// Cvent, until reconciliation reads it back (#14).
	CancelSentAt time.Time `json:"cancel_sent_at,omitzero"`
	// EditToken and EditExpires are the claim of the answer edit in flight
	// (ClaimEdit). While it is live, no cancellation is claimed.
	EditToken   string    `json:"edit_token,omitempty"`
	EditExpires time.Time `json:"edit_expires,omitzero"`
	// EditUnresolvedUntil refuses cancellations while an edit's update may
	// still reach Cvent: set when the edit is claimed, before it is sent,
	// and lifted only once it is known to be safe (SettleEdit).
	EditUnresolvedUntil time.Time `json:"edit_unresolved_until,omitzero"`
	// EmailDueSince is when a registration made here was confirmed while
	// emails were on, owing its registrant the LFX confirmation email (#17);
	// zero when none is owed, as for one made in Cvent.
	EmailDueSince time.Time `json:"email_due_since,omitzero"`
	// EmailToken and EmailExpires are the claim of the email send in flight
	// (ClaimEmail). Once a claim is released, EmailExpires is when the next
	// may be taken.
	EmailToken   string    `json:"email_token,omitempty"`
	EmailExpires time.Time `json:"email_expires,omitzero"`
	// EmailTries counts the claims taken to send the email.
	EmailTries int `json:"email_tries,omitempty"`
	// EmailUnsure records that the email may have been sent: a send was
	// claimed and its outcome is not known.
	EmailUnsure bool `json:"email_unsure,omitempty"`
	// EmailResult is how the email ended: EmailSent, or why none will be.
	EmailResult string `json:"email_result,omitempty"`
}

// editing reports whether an answer edit holds the attempt at now.
func (p Progress) editing(now time.Time) bool {
	return p.EditToken != "" && now.Before(p.EditExpires)
}

// CancelPending reports whether a cancellation sent to Cvent is still read
// back every CancelRecheck at now, and not sent again.
func (p Progress) CancelPending(now time.Time) bool {
	return p.CancelSent() && now.Before(p.CancelSentAt.Add(CancelReadBack))
}

// CancelSent reports whether a cancellation was sent to Cvent and has not
// been withdrawn. On a confirmed attempt it is unresolved: Cvent does not
// show it yet, and reconciliation keeps reading it back daily.
func (p Progress) CancelSent() bool {
	return !p.CancelSentAt.IsZero()
}

// Request is the non-sensitive part of a submission: who, for which event,
// with which idempotency key and ticket. It never holds answers.
type Request struct {
	Principal          string
	EventUID           string
	IdempotencyKey     string
	RegistrationTypeID string
	AdmissionItemID    string
	FormRevision       string
	// ReferenceID is the compact marketing attribution sent to Cvent.
	ReferenceID string
}

// Claim is the result of claiming the reservation.
type Claim struct {
	Attempt *Attempt
	// New is false when the same idempotency key was already used: Attempt is
	// that earlier attempt, and nothing may be sent to Cvent again.
	New bool
	// LeaseToken lets the claimant mark the attempt creating_in_cvent while
	// its lease lasts. It is empty for a replay.
	LeaseToken string
}

// Errors returned by the store.
var (
	// ErrNotFound means no attempt matches.
	ErrNotFound = errors.New("registration attempt not found")
	// ErrIdempotencyConflict means the idempotency key was used with
	// different ticket, revision or reference. Answers are not compared.
	ErrIdempotencyConflict = errors.New("idempotency key reused with a different request")
	// ErrLeaseLost means a started attempt's lease expired or was taken over:
	// the caller must not write to Cvent.
	ErrLeaseLost = errors.New("registration attempt lease lost")
	// ErrInvalidTransition means the attempt cannot move to the requested
	// state from its current one.
	ErrInvalidTransition = errors.New("invalid registration attempt transition")
	// ErrContention means concurrent updates kept conflicting; retry later.
	ErrContention = errors.New("registration attempt state is contended")
	// ErrEditInProgress means an answer edit holds the attempt: neither a
	// cancellation nor another edit is claimed until it ends.
	ErrEditInProgress = errors.New("registration answer edit in progress")
	// ErrCancelSent means a cancellation was sent and is not resolved, so
	// no edit is claimed.
	ErrCancelSent = errors.New("registration cancellation sent")
	// ErrPassLost means a reconciliation pass's lease expired or was taken
	// over: what it read may be stale, so it must not record anything.
	ErrPassLost = errors.New("reconciliation pass lease lost")
	// ErrPassInFlight means another reconciliation pass holds the attempt.
	ErrPassInFlight = errors.New("reconciliation pass in flight")
	// ErrInvalidRequest means the request misses a field or is malformed.
	ErrInvalidRequest = errors.New("invalid registration attempt request")
)

// BusyError means another attempt holds the person's reservation for the
// event: it is in progress, uncertain, needs attention or is confirmed. No
// new attempt may write to Cvent; the caller reports this one instead.
type BusyError struct {
	Attempt *Attempt
}

func (e *BusyError) Error() string {
	return "registration attempt in progress or completed: " + string(e.Attempt.State)
}

// safeCode is the shape of error codes: short tokens, never message text or
// upstream bodies.
var safeCode = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)
