// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

const (
	// ReconcileInterval is how often attempts whose Cvent outcome is still
	// being established are looked at. Each follows its own backoff
	// (attempts.ClaimReconciliation), so most looks do nothing.
	ReconcileInterval = 15 * time.Second
	// ReconcileScanInterval is how often every recorded attempt is scanned:
	// confirmed ones are compared with Cvent while their event is configured,
	// and unsettled ones whose mark was lost are found.
	ReconcileScanInterval = 24 * time.Hour
	// ReconcileEscalateAfter is how many passes in one state may read Cvent
	// and fail to settle an attempt before an operator is asked. With the
	// backoff that is about two hours. Passes that cannot read Cvent or the
	// store count towards the backoff only, never towards escalation.
	ReconcileEscalateAfter = 8

	// reconcileScanRetry follows a scan that could not read every record.
	reconcileScanRetry = 5 * time.Minute
	// purgeInterval spaces the retention purges, which follow a scan, so the
	// quicker retries of a failed scan do not repeat them.
	purgeInterval = 24 * time.Hour
	// reconcileStartDelay bounds the random wait before the first scan.
	reconcileStartDelay = 5 * time.Minute
	// reconcilePassTimeout bounds one pass over an attempt.
	reconcilePassTimeout = time.Minute
	// reconcileMaxFailures failed passes in a row end a run; the next one
	// retries.
	reconcileMaxFailures = 3
	// confirmedCheckAfterEnd is how long after its event ends a confirmed
	// registration is still compared with Cvent.
	confirmedCheckAfterEnd = 7 * 24 * time.Hour

	acceptedStatus = "Accepted"
)

// Safe error codes of attempts reconciliation could not settle. Each ends in
// failed_needs_attention; the reservation is kept for an operator.
const (
	// CodeAttendeeAmbiguous means several live attendees exist for the
	// person's contact on the event after an uncertain create.
	CodeAttendeeAmbiguous = "attendee_ambiguous"
	// CodeAttendeeNotFound means the attendee Cvent returned could not be
	// read back.
	CodeAttendeeNotFound = "attendee_not_found"
	// CodeAttendeeMismatch means the attendee read back belongs to another
	// event or contact.
	CodeAttendeeMismatch = "attendee_mismatch"
	// CodeAttendeeUnverified means the attendee read back does not say which
	// event and contact it belongs to.
	CodeAttendeeUnverified = "attendee_unverified"
	// CodeAttendeeUnmatched means the only live attendee found after an
	// uncertain create does not carry the reference the create sent, so it
	// may not be this attempt's.
	CodeAttendeeUnmatched = "attendee_unmatched"
	// CodeReferenceUnknown means an attendee was found after an uncertain
	// create recorded before the create's reference was kept, so it cannot
	// be matched to the attempt.
	CodeReferenceUnknown = "reference_unknown"
	// CodeAttendeeCancelled means the attendee was cancelled in Cvent before
	// it was confirmed.
	CodeAttendeeCancelled = "attendee_cancelled"
	// CodeAttendeeNotAccepted means the attendee never reached Accepted.
	CodeAttendeeNotAccepted = "attendee_not_accepted"
	// CodeBalanceUnknown means no order showed what the attendee owes. A
	// missing balance is not a zero balance.
	CodeBalanceUnknown = "balance_unknown"
	// CodeBalanceNotZero means an order shows an amount ordered, paid or due:
	// the registration was meant to be free.
	CodeBalanceNotZero = "balance_not_zero"
	// CodeConfirmationMissing means Cvent never gave the attendee a
	// confirmation number.
	CodeConfirmationMissing = "confirmation_missing"
	// CodeEventNotConfigured means the attempt's event is no longer
	// configured, so its Cvent event is unknown.
	CodeEventNotConfigured = "event_not_configured"
)

// reconcileState is the schedule of the reconciliation loops and what they
// learned about Cvent. Its intervals are fields so tests can shorten them.
type reconcileState struct {
	interval     time.Duration
	scanInterval time.Duration
	// scanRetry follows a scan that could not read every record.
	scanRetry time.Duration
	// startDelay bounds the random wait before the first scan, so replicas
	// started together do not all scan at once.
	startDelay time.Duration
	mu         sync.Mutex
	// ended caches whether events have ended, for the daily comparison.
	ended map[string]eventEnd
	// retention is how long reservation records are kept; they are purged
	// after a scan, at most every purgeInterval.
	retention     attempts.Retention
	purgeInterval time.Duration
	lastPurge     time.Time
}

type eventEnd struct {
	ended   bool
	checked time.Time
}

func newReconcileState() reconcileState {
	return reconcileState{
		interval: ReconcileInterval, scanInterval: ReconcileScanInterval,
		scanRetry: reconcileScanRetry, startDelay: reconcileStartDelay,
		ended: map[string]eventEnd{}, retention: attempts.DefaultRetention, purgeInterval: purgeInterval,
	}
}

// RunReconciliation reconciles attempts until ctx ends: those whose outcome
// is being established every ReconcileInterval, and every attempt shortly
// after start and every ReconcileScanInterval. The scan runs apart, so a long
// one does not hold up new attempts; it returns once both loops have stopped.
// Every replica may run it: each pass over an attempt is claimed by one
// replica.
func (r *Registrar) RunReconciliation(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		wait := time.Duration(0)
		if r.rs.startDelay > 0 {
			wait = rand.N(r.rs.startDelay)
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			wait = r.rs.scanInterval
			if err := r.ReconcileAll(ctx); err != nil {
				r.logReconcileError(ctx, err)
				wait = r.rs.scanRetry
			}
			r.purgeIfDue(ctx)
			// Each event is claimed by one replica a day, so a scan retried
			// sooner syncs nothing again.
			if err := r.SyncCventRegistrations(ctx); err != nil && ctx.Err() == nil {
				slog.ErrorContext(ctx, "cvent registration sync incomplete", log.ErrKey, err)
			}
		}
	}()
	defer wg.Wait()
	unsettled := time.NewTicker(r.rs.interval)
	defer unsettled.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-unsettled.C:
			r.logReconcileError(ctx, r.ReconcileUnsettled(ctx))
		}
	}
}

// PurgeExpired removes the reservation records past retention (#27): 90
// days after their event ends, 30 days after the last change of a record no
// attempt of which holds the reservation, and 400 days after the last change
// of one whose event end cannot be told. A reserved record of an event still
// Active in Cvent is kept while the event stays Active. Event ends are read
// from Cvent once per event per run; nothing runs while Cvent's daily quota
// is paused.
func (r *Registrar) PurgeExpired(ctx context.Context) (int, error) {
	if r.paused() {
		return 0, nil
	}
	return r.store.PurgeExpired(ctx, r.readEventEnd, r.rs.retention)
}

// readEventEnd reads what is known of an LFX event's end from Cvent. An event
// still Active in Cvent is open: it still takes registrations, whatever its
// end date, so its reserved records are kept while it stays Active. The end
// is unknown for an event no longer configured, no longer in Cvent, or whose
// end Cvent does not give as a time.
func (r *Registrar) readEventEnd(ctx context.Context, eventUID string) (time.Time, attempts.EventPhase, error) {
	eventID, ok := r.tickets.events.CventEventID(eventUID)
	if !ok {
		return time.Time{}, attempts.EventUnknown, nil
	}
	event, err := r.tickets.cvent.GetEvent(ctx, eventID)
	var e *cvent.Error
	if errors.As(err, &e) && e.Reason == cvent.ReasonNotFound {
		return time.Time{}, attempts.EventUnknown, nil
	}
	if err != nil {
		r.quotaExhausted(ctx, err)
		return time.Time{}, attempts.EventUnknown, err
	}
	if event.Status == activeEventStatus {
		if end, err := time.Parse(time.RFC3339, event.EndDate); err == nil &&
			time.Since(end) > r.rs.retention.AfterEventEnd {
			// Its reservations are kept until Cvent closes it.
			slog.WarnContext(ctx, "event still Active in Cvent long after its end; its registrations are kept",
				"event_uid", eventUID, "end_date", event.EndDate)
		}
		return time.Time{}, attempts.EventOpen, nil
	}
	end, err := time.Parse(time.RFC3339, event.EndDate)
	if err != nil {
		return time.Time{}, attempts.EventUnknown, nil
	}
	return end, attempts.EventClosed, nil
}

// purgeIfDue purges the records past retention if purgeInterval has passed
// since the last purge. It is called only from the scan loop.
func (r *Registrar) purgeIfDue(ctx context.Context) {
	if r.paused() || time.Since(r.rs.lastPurge) < r.rs.purgeInterval {
		return
	}
	r.rs.lastPurge = time.Now()
	r.logPurge(ctx)
}

func (r *Registrar) logPurge(ctx context.Context) {
	purged, err := r.PurgeExpired(ctx)
	if purged > 0 {
		slog.InfoContext(ctx, "registration records past retention purged", "count", purged)
	}
	if err != nil && ctx.Err() == nil {
		slog.ErrorContext(ctx, "registration retention purge incomplete", log.ErrKey, err)
	}
}

func (r *Registrar) logReconcileError(ctx context.Context, err error) {
	if err != nil && ctx.Err() == nil {
		slog.ErrorContext(ctx, "reconciliation failed", log.ErrKey, err)
	}
}

// ReconcileUnsettled runs a due pass over each attempt whose Cvent outcome is
// still being established.
func (r *Registrar) ReconcileUnsettled(ctx context.Context) error {
	return r.reconcileEach(ctx, r.store.Unsettled)
}

// ReconcileAll runs a due pass over every attempt reconciliation looks at:
// unsettled, confirmed and handed to an operator. Records that cannot be read
// are skipped and reported in the error.
func (r *Registrar) ReconcileAll(ctx context.Context) error {
	return r.reconcileEach(ctx, r.store.ReconcilableAttempts)
}

// reconcileEach passes over the listed attempts. It stops while Cvent's daily
// quota is exhausted and after reconcileMaxFailures failed passes in a row,
// which the next run retries, so an outage costs few calls. Attempts with no
// pass due neither end nor reset a run of failures.
func (r *Registrar) reconcileEach(ctx context.Context, list func(context.Context) ([]string, error)) error {
	if r.paused() {
		return nil
	}
	uids, listErr := list(ctx)
	if listErr != nil && len(uids) == 0 {
		return listErr
	}
	failures := 0
	for _, uid := range uids {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if r.paused() {
			return listErr
		}
		ran, err := r.reconcile(ctx, uid)
		switch {
		case err == nil && ran:
			failures = 0
		case err == nil:
		case r.quotaExhausted(ctx, err):
			return listErr
		default:
			if failures++; failures >= reconcileMaxFailures {
				return errors.Join(listErr,
					fmt.Errorf("reconciliation stopped after %d failed passes in a row: %w", failures, err))
			}
		}
	}
	return listErr
}

// paused reports whether background Cvent reads wait for the daily quota to
// reset. Reconciliation and contact checks follow the quota gate, which the
// Cvent clients share, so lifting it resumes them too.
func (r *Registrar) paused() bool {
	return time.Now().Before(r.quota.PausedUntil())
}

// quotaExhausted reports whether err says Cvent's daily quota is exhausted.
// A gate shared with the Cvent client is the client's to pause: pausing it
// here could recreate a pause an operator just lifted. Only the registrar's
// own gate is paused here.
func (r *Registrar) quotaExhausted(ctx context.Context, err error) bool {
	var e *cvent.Error
	if !errors.As(err, &e) || e.Reason != cvent.ReasonQuotaExhausted {
		return false
	}
	if r.ownedQuota {
		r.quota.Pause(ctx, cvent.QuotaResetAfter(time.Now()))
	}
	return true
}

// reconcile runs one pass over the attempt, if one is due. It never writes
// to Cvent: it reads the attendee the attempt created, or looks for it, and
// records what it finds within the pass's lease. ran is false when no pass
// was due; err is why a pass could not complete.
func (r *Registrar) reconcile(ctx context.Context, uid string) (ran bool, err error) {
	ctx, done := r.metrics.measure(ctx, opReconcilePass)
	defer func() {
		// Most looks find the attempt backing off and make no pass.
		if ran {
			done()
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, reconcilePassTimeout)
	defer cancel()
	p, ok, err := r.store.ClaimReconciliation(ctx, uid)
	if err != nil {
		slog.WarnContext(ctx, "reconciliation claim failed", "registration_uid", uid, log.ErrKey, err)
		return true, err
	}
	if !ok {
		return false, nil
	}
	_, err = r.runPass(ctx, p, false)
	return true, err
}

// runPass runs a claimed pass and ends it, and reports whether it read
// Cvent. A pass Cvent prompted (now) adds a look to the schedule: one that
// cannot settle the attempt is not counted as a miss, so it never hastens
// escalation.
func (r *Registrar) runPass(ctx context.Context, p *attempts.Pass, now bool) (looked bool, err error) {
	defer endPass(ctx, p)
	a, uid := p.Attempt, p.Attempt.UID
	logger := slog.With("registration_uid", uid, "event_uid", a.EventUID)
	eventID, configured := r.tickets.events.CventEventID(a.EventUID)
	if !configured && !unsettled(a.State) {
		// Confirmed and escalated attempts are looked at only while their
		// event is configured; removing a past event's configuration ends that.
		return false, nil
	}
	code := CodeEventNotConfigured
	if configured {
		looked = true
		a, code, err = r.pass(ctx, logger, eventID, p)
	}
	if err != nil {
		logger.WarnContext(ctx, "reconciliation pass incomplete", "state", a.State, log.ErrKey, err)
		return looked, err
	}
	if code == "" || !unsettled(a.State) {
		return looked, nil
	}
	if now {
		logger.InfoContext(ctx, "registration not settled yet", "state", a.State, "reason", code)
		return looked, nil
	}
	if a, err = p.RecordMiss(ctx); err != nil {
		logger.WarnContext(ctx, "reconciliation miss not recorded", log.ErrKey, err)
		return looked, err
	}
	if a.Progress.Misses < ReconcileEscalateAfter {
		logger.InfoContext(ctx, "registration not settled yet", "state", a.State, "reason", code,
			"misses", a.Progress.Misses)
		return looked, nil
	}
	if _, _, err := r.escalate(ctx, logger, p, code); err != nil {
		logger.WarnContext(ctx, "registration escalation not recorded", "reason", code, log.ErrKey, err)
		return looked, err
	}
	return looked, nil
}

// passEndTimeout bounds releasing a pass's claim, which outlives the pass's
// own context so a cancelled pass still releases it. A claim not released
// in time expires after attempts.PassLease, so a slow state store never
// holds a caller, such as a registration's request, for long.
var passEndTimeout = 2 * time.Second

func endPass(ctx context.Context, p *attempts.Pass) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), passEndTimeout)
	defer cancel()
	p.End(ctx)
}

func unsettled(s attempts.State) bool {
	switch s {
	case attempts.StateCreatingInCvent, attempts.StateAwaitingConfirmation, attempts.StateOutcomeUnknown:
		return true
	}
	return false
}

// recheckable are the codes of escalated attempts that Cvent may still
// settle: they are looked at daily and confirmed if it does.
var recheckable = map[string]bool{
	CodeCreateOutcomeUnknown: true, CodeAttendeeNotFound: true, CodeAttendeeUnverified: true,
	CodeAttendeeNotAccepted: true, CodeBalanceUnknown: true, CodeConfirmationMissing: true,
	CodeEventNotConfigured: true, CodeDiscountPending: true,
}

// pass establishes what it can about the attempt. code is why it is not
// settled yet; err means Cvent or the store could not be used.
func (r *Registrar) pass(ctx context.Context, logger *slog.Logger, eventID string, p *attempts.Pass) (*attempts.Attempt, string, error) {
	a := p.Attempt
	if a.ReacceptAttendeeID != "" && a.AttendeeID == "" &&
		(a.State == attempts.StateCreatingInCvent || a.State == attempts.StateOutcomeUnknown) {
		// The re-acceptance's outcome was not recorded. Its attendee is known:
		// read it back rather than look for a new one.
		if _, err := p.MarkAwaiting(ctx, a.ReacceptAttendeeID); err != nil {
			return a, "", err
		}
		logger.WarnContext(ctx, "attendee re-acceptance interrupted; reading it back")
		return r.verify(ctx, logger, eventID, p)
	}
	switch a.State {
	case attempts.StateCreatingInCvent:
		// The writer stopped before recording the create's outcome.
		_, err := p.MarkOutcomeUnknown(ctx, CodeCreateOutcomeUnknown)
		if err != nil {
			return a, "", err
		}
		logger.WarnContext(ctx, "attendee create interrupted; outcome unknown")
		return r.findAttendee(ctx, logger, eventID, p)
	case attempts.StateOutcomeUnknown:
		return r.findAttendee(ctx, logger, eventID, p)
	case attempts.StateAwaitingConfirmation:
		return r.verify(ctx, logger, eventID, p)
	case attempts.StateConfirmed:
		return a, "", r.compare(ctx, logger, eventID, p)
	case attempts.StateFailedNeedsAttention:
		if !recheckable[a.ErrorCode] {
			return a, "", nil
		}
		if a.AttendeeID == "" {
			return r.findAttendee(ctx, logger, eventID, p)
		}
		return r.verify(ctx, logger, eventID, p)
	}
	return a, "", nil
}

// findAttendee looks for the attendee an uncertain create may have made, on
// the person's contact. Before the create no live attendee existed for any of
// the person's contacts, so a single one found now, carrying the reference the
// create sent, is this attempt's. It is never created again.
func (r *Registrar) findAttendee(ctx context.Context, logger *slog.Logger, eventID string, p *attempts.Pass) (*attempts.Attempt, string, error) {
	a := p.Attempt
	if a.ContactID == "" {
		return a, CodeCreateOutcomeUnknown, nil
	}
	attendees, err := r.cvent.ListAttendeesForContact(ctx, eventID, a.ContactID)
	if badResponse(err) {
		return a, CodeCreateOutcomeUnknown, nil
	}
	if err != nil {
		return a, "", err
	}
	var live []cvent.Attendee
	for _, at := range attendees {
		if !strings.EqualFold(at.Status, cancelledStatus) {
			live = append(live, at)
		}
	}
	switch {
	case len(live) == 0:
		return a, CodeCreateOutcomeUnknown, nil
	case len(live) > 1:
		return r.escalate(ctx, logger, p, CodeAttendeeAmbiguous)
	case a.ReferenceID == "":
		// Recorded before the reference was kept: the attendee cannot be
		// proven to be this create's.
		return r.escalate(ctx, logger, p, CodeReferenceUnknown)
	case live[0].ReferenceID != a.ReferenceID:
		// Not this create's attendee: it may have been made in Cvent
		// directly or by another integration.
		return r.escalate(ctx, logger, p, CodeAttendeeUnmatched)
	default:
		_, err := p.MarkAwaiting(ctx, live[0].ID)
		if err != nil {
			return a, "", err
		}
		logger.InfoContext(ctx, "attendee of an uncertain create found")
		return r.verify(ctx, logger, eventID, p)
	}
}

// reaccepting reports whether the attempt, not yet confirmed, registers its
// attendee again: one cancelled before the attempt, not by it.
func reaccepting(a *attempts.Attempt) bool {
	return a.State != attempts.StateConfirmed && cvent.SameID(a.ReacceptAttendeeID, a.AttendeeID)
}

// verify confirms the attempt once Cvent shows its attendee Accepted, with a
// confirmation number and orders that charge nothing.
func (r *Registrar) verify(ctx context.Context, logger *slog.Logger, eventID string, p *attempts.Pass) (*attempts.Attempt, string, error) {
	a := p.Attempt
	at, err := r.readAttendee(ctx, eventID, a)
	if badResponse(err) {
		return a, CodeAttendeeUnverified, nil
	}
	if err != nil {
		return a, "", err
	}
	switch {
	case at == nil:
		// Cvent can answer 404 for a while after the create.
		return a, CodeAttendeeNotFound, nil
	case at.EventID == "" || (a.ContactID != "" && at.ContactID == ""):
		return a, CodeAttendeeUnverified, nil
	case !cvent.SameID(at.EventID, eventID) || (a.ContactID != "" && !cvent.SameID(at.ContactID, a.ContactID)):
		return r.escalate(ctx, logger, p, CodeAttendeeMismatch)
	case strings.EqualFold(at.Status, cancelledStatus):
		if reaccepting(a) {
			// Cvent shows a re-accepted attendee Accepted only seconds
			// later, and an uncertain write may not have been applied: wait,
			// and escalate as not accepted, which is rechecked daily.
			return a, CodeAttendeeNotAccepted, nil
		}
		return r.escalate(ctx, logger, p, CodeAttendeeCancelled)
	}
	// Charges are checked before the status, so one is escalated at once
	// whatever the attendee's status.
	orders, err := r.cvent.ListOrdersForAttendee(ctx, eventID, at.ID)
	if badResponse(err) {
		// Orders without readable amounts show no balance, not a zero one.
		return a, CodeBalanceUnknown, nil
	}
	if err != nil {
		return a, "", err
	}
	if a.Progress.Discount.Step != "" {
		// A discounted registration is charged in full first: take its
		// discount to the end before judging the balance.
		outcome, code, err := r.discountPass(ctx, logger, eventID, p, at, orders)
		switch {
		case err != nil:
			return p.Attempt, "", err
		case outcome == discountStop:
			return p.Attempt, "", nil
		case outcome == discountWait:
			return p.Attempt, code, nil
		}
		a = p.Attempt
	}
	open := 0
	for _, o := range orders {
		if o.Cancelled {
			continue
		}
		open++
		if o.AmountDue != 0 || o.AmountOrdered != 0 || o.AmountPaid != 0 {
			logger.ErrorContext(ctx, "native registration charged in Cvent; switch native registration off "+
				"for the event and follow the operations procedure")
			return r.escalate(ctx, logger, p, CodeBalanceNotZero)
		}
	}
	switch {
	case !strings.EqualFold(at.Status, acceptedStatus):
		return a, CodeAttendeeNotAccepted, nil
	case open == 0:
		return a, CodeBalanceUnknown, nil
	}
	if at.ConfirmationNumber == "" {
		return a, CodeConfirmationMissing, nil
	}
	next, err := p.Confirm(ctx, at.ConfirmationNumber)
	if err != nil {
		return a, "", err
	}
	// How long after the submission it was confirmed, and whether within
	// its request or by a webhook (prompted), or by the schedule.
	logger.InfoContext(ctx, "registration confirmed", "prompted", p.Prompted(),
		"since_submission_ms", time.Since(next.CreatedAt).Milliseconds())
	r.metrics.recordAttempt(ctx, next)
	return next, "", nil
}

// badResponse reports whether Cvent answered with data that cannot be read.
// That is not an outage: a pass that gets it counts as a miss, so the attempt
// escalates rather than waiting forever.
func badResponse(err error) bool {
	var e *cvent.Error
	return errors.As(err, &e) && e.Reason == cvent.ReasonBadResponse
}

// readAttendee reads the attempt's attendee, falling back to the attendees
// of its contact on the event when Cvent does not find it by ID. It returns
// nil when neither finds it.
func (r *Registrar) readAttendee(ctx context.Context, eventID string, a *attempts.Attempt) (*cvent.Attendee, error) {
	at, err := r.cvent.GetAttendee(ctx, a.AttendeeID)
	if err == nil {
		return at, nil
	}
	var e *cvent.Error
	if !errors.As(err, &e) || e.Reason != cvent.ReasonNotFound {
		return nil, err
	}
	if a.ContactID == "" {
		return nil, nil
	}
	attendees, err := r.cvent.ListAttendeesForContact(ctx, eventID, a.ContactID)
	if err != nil {
		return nil, err
	}
	for i := range attendees {
		if cvent.SameID(attendees[i].ID, a.AttendeeID) {
			return &attendees[i], nil
		}
	}
	return nil, nil
}

// compare records a cancellation made in Cvent of a confirmed registration,
// until a week after its event ends.
func (r *Registrar) compare(ctx context.Context, logger *slog.Logger, eventID string, p *attempts.Pass) error {
	a := p.Attempt
	// The daily check of a past event stops; a prompted pass (a webhook, or a
	// read back within a request) still runs, so a link that is no longer the
	// person's is still released, and a cancellation sent is still read back.
	// Neither reads the event's end, which would not change what they do.
	if !p.Prompted() && !p.ReadsBackCancel() {
		ended, err := r.eventEnded(ctx, eventID)
		if err != nil {
			return err
		}
		if ended {
			return nil
		}
	}
	at, err := r.cvent.GetAttendee(ctx, a.AttendeeID)
	var e *cvent.Error
	if errors.As(err, &e) && e.Reason == cvent.ReasonNotFound {
		logger.WarnContext(ctx, "confirmed attendee not found in Cvent")
		return nil
	}
	if err != nil {
		return err
	}
	gone, reason := noLongerTheirs(a, at)
	switch {
	case gone:
		// Cancelled, or substituted: the registration is now another
		// contact's.
	case a.Origin == attempts.OriginCvent:
		if reason, err = r.unlinked(ctx, a, at); err != nil || reason == "" {
			return err
		}
		// It was never the person's: nothing of it is kept for them.
		if err := p.Unlink(ctx); err != nil {
			return err
		}
		logger.InfoContext(ctx, reason)
		return nil
	default:
		return nil
	}
	if _, err := p.MarkCancelled(ctx); err != nil {
		return err
	}
	logger.InfoContext(ctx, reason)
	return nil
}

// unlinked returns why a registration made in Cvent is no longer the
// person's, or "": its contact no longer carries their LFID, as when a
// wrong sourceId is corrected (#13). It costs one read.
func (r *Registrar) unlinked(ctx context.Context, a *attempts.Attempt, at *cvent.Attendee) (string, error) {
	contactID := at.ContactID
	if contactID == "" {
		contactID = a.ContactID
	}
	contact, err := r.cvent.GetContact(ctx, contactID)
	if notFound(err) {
		return "registration made in Cvent unlinked: its contact is gone", nil
	}
	if err != nil {
		return "", err
	}
	if contact.SourceID != a.Principal {
		return "registration made in Cvent unlinked: its contact no longer carries the person's LFID", nil
	}
	return "", nil
}

// eventEnded reports whether the event ended more than
// confirmedCheckAfterEnd ago, reading it from Cvent at most hourly. An end
// that cannot be parsed is taken as not ended.
func (r *Registrar) eventEnded(ctx context.Context, eventID string) (bool, error) {
	r.rs.mu.Lock()
	cached, ok := r.rs.ended[eventID]
	r.rs.mu.Unlock()
	if ok && time.Since(cached.checked) < time.Hour {
		return cached.ended, nil
	}
	event, err := r.tickets.cvent.GetEvent(ctx, eventID)
	if err != nil {
		return false, err
	}
	end, err := time.Parse(time.RFC3339, event.EndDate)
	ended := err == nil && time.Since(end) > confirmedCheckAfterEnd
	r.rs.mu.Lock()
	r.rs.ended[eventID] = eventEnd{ended: ended, checked: time.Now()}
	r.rs.mu.Unlock()
	return ended, nil
}

// escalate hands the attempt to an operator. The reservation is kept, and
// nothing is written to Cvent. An attempt already escalated for the same
// reason is left as it is.
func (r *Registrar) escalate(ctx context.Context, logger *slog.Logger, p *attempts.Pass, code string) (*attempts.Attempt, string, error) {
	a := p.Attempt
	if a.State == attempts.StateFailedNeedsAttention && a.ErrorCode == code {
		return a, "", nil
	}
	next, err := p.MarkNeedsAttention(ctx, code)
	if err != nil {
		return a, "", err
	}
	logger.ErrorContext(ctx, "registration needs attention", "error_code", code)
	r.metrics.recordNeedsAttention(ctx, code)
	r.metrics.recordAttempt(ctx, next)
	return next, "", nil
}
