// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sync/errgroup"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// Reasons a registration's answers cannot be edited here (#14).
const (
	// CodeNotEditable is a registration that is not confirmed, or no longer
	// the person's in Cvent.
	CodeNotEditable = "not_editable"
	// CodeEditInCvent is a registration made in Cvent, one of an event no
	// longer configured or open here, or one Cvent refused to update: it is
	// edited in Cvent.
	CodeEditInCvent = "edit_in_cvent"
)

// EditError means the registration's answers cannot be edited here; Code
// says why.
type EditError struct {
	Code string
	// EventUID is the registration's event.
	EventUID string
}

func (e *EditError) Error() string { return "registration not editable: " + e.Code }

// ErrRegistrationUnconfirmed means Cvent could not show the registration as
// the person's: its attendee was not found, or the read lacked its event or
// contact. Nothing was sent.
var ErrRegistrationUnconfirmed = errors.New("registration not confirmed by Cvent")

// ErrEditUnconfirmed means Cvent did not show the edit within the read-back.
// It may still be applied. Sending the same edit again is safe: it sets the
// same answers.
var ErrEditUnconfirmed = errors.New("edit not confirmed by Cvent")

// EditForm is a registration's edit form: the event's current questions, and
// the current answers of the reusable ones. A sensitive question's answer is
// never read back: it is left out of Answers.
type EditForm struct {
	Attempt  *attempts.Attempt
	Revision string
	// Questions are in the order Cvent returned them.
	Questions []cvent.Question
	Required  []string
	Links     map[string]string
	// Answers are the current answers of the reusable questions. Personal
	// data: never logged or stored.
	Answers []cvent.Answer
	// Sensitive are the IDs of the questions whose answer is not shown. One
	// left unanswered in an edit keeps its answer in Cvent.
	Sensitive []string
}

// Edit is an edit of a registration's answers. A question left out keeps its
// answer; one with no values is cleared. Answer values are personal data:
// they are never logged or stored.
type Edit struct {
	FormRevision string
	Answers      []cvent.Answer
}

// editForm is what an edit is checked against: one fresh read of the
// event's questions and its configuration.
type editForm struct {
	cventEventID string
	revision     string
	questions    []cvent.Question
	required     []string
	links        map[string]string
	reusable     []string
}

// editReadBack is how long an edit is read back within the request: Cvent
// showed an update one to seven seconds after accepting it (sandbox, Dec 9).
// budget bounds the whole read-back, slow reads included, well within the
// server's write timeout.
var editReadBack = struct {
	tries  int
	every  time.Duration
	budget time.Duration
}{tries: 8, every: 1500 * time.Millisecond, budget: 20 * time.Second}

// EditForm returns the person's confirmed registration's edit form, read
// from Cvent. It fails like Edit, before anything is sent.
func (r *Registrar) EditForm(ctx context.Context, principal, uid string) (*EditForm, error) {
	ctx, done := r.metrics.measure(ctx, opEditForm)
	defer done()
	a, form, err := r.editable(ctx, principal, uid)
	if err != nil {
		return nil, err
	}
	_, current, err := r.editableAttendee(ctx, a, form)
	if err != nil {
		return nil, err
	}
	out := &EditForm{Attempt: a, Revision: form.revision, Questions: form.questions, Required: form.required,
		Links: form.links}
	for _, q := range form.questions {
		if !reusable(form.reusable, q) {
			out.Sensitive = append(out.Sensitive, q.ID)
			continue
		}
		if looksSensitive(q) {
			slog.WarnContext(ctx, "reusable question treated as sensitive: its text or code names a sensitive topic; "+
				"remove it from questions.reusable", "event_uid", a.EventUID, "question_id", q.ID)
			out.Sensitive = append(out.Sensitive, q.ID)
			continue
		}
		if i := slices.IndexFunc(current, func(x cvent.Answer) bool { return cvent.SameID(x.QuestionID, q.ID) }); i >= 0 &&
			len(current[i].Values) > 0 {
			out.Answers = append(out.Answers, cvent.Answer{QuestionID: q.ID, Values: slices.Clone(current[i].Values)})
		}
	}
	return out, nil
}

// sensitiveTopics are the topics whose answer is never read back, whatever
// the configuration lists as reusable: accessibility, health and diet, and
// diversity. Cvent gives questions no category, so a question's text and
// code are all there is; a false match only hides an answer.
// A topic of several words allows a space, or what words splits on, such
// as a hyphen, between them (\s?).
const sensitiveTopics = `accessib|disab|wheelchair|mobility|assistive|sign\s?language|deaf|blind|hearing|` +
	`impair|neuro\s?diver|allerg|diet|food|meal|vegetarian|vegan|kosher|halal|medical|medication|health|` +
	`pregnan|gender|non\s?binary|pronoun|lgbt|transgender|ethnic|race[sd]?\b|racial|racis|diversity|` +
	`under\s?represented|minorit|marginali|religio|veteran|sex|orientation|queer|faith|caste|` +
	`marital|immigra|citizen|nationalit|passport|visa`

var (
	// sensitiveText matches the topics as words of a question's text.
	sensitiveText = regexp.MustCompile(`(?i)\b(` + sensitiveTopics + `)`)
	// sensitiveCode matches the topics anywhere in a question's code, its
	// letters run together: a code has no reliable word boundaries
	// (QGender, LFPronouns, Q_DIETARY).
	sensitiveCode = regexp.MustCompile(`(?i)(` +
		strings.ReplaceAll(sensitiveTopics, `\b`, "") + `)`)
)

// reusable reports whether the event's configuration lists the question as
// reusable.
func reusable(ids []string, q cvent.Question) bool {
	return slices.ContainsFunc(ids, func(id string) bool { return cvent.SameID(id, q.ID) })
}

// hiddenOnEdit reports whether the edit form hides the question's answer as
// sensitive: it is not listed as reusable, or its text or code names a
// sensitive topic.
func hiddenOnEdit(ids []string, q cvent.Question) bool {
	return !reusable(ids, q) || looksSensitive(q)
}

// looksSensitive reports whether a question's text or code names a
// sensitive topic.
func looksSensitive(q cvent.Question) bool {
	return sensitiveText.MatchString(words(q.Text)) ||
		sensitiveCode.MatchString(strings.Join(strings.FieldsFunc(q.Code, notLetter), ""))
}

func notLetter(r rune) bool { return !unicode.IsLetter(r) }

// words splits text into words for sensitiveText at anything but a letter,
// such as an underscore or digit, since a word boundary does not fall
// between them and a letter.
func words(s string) string {
	return strings.Join(strings.FieldsFunc(s, notLetter), " ")
}

// Edit changes the answers of the person's confirmed registration made here
// (#14). The edit is checked against a fresh read of the form: its revision,
// each answer against its question, and that no required question is
// cleared. Cvent is read first, so the registration is still the person's,
// accepted, on its event. Cvent's update is sent synchronously and read back
// within the request: nothing is stored, so there is nothing to retry later.
// Cvent sends whatever email the event is set up to send for a change.
//
// The edit is claimed in the attempt's state before it is sent, so it is
// never sent with a cancellation.
//
// It returns the attempt, unchanged, once Cvent shows the edit. It fails with
// attempts.ErrNotFound, ErrNotOwner, *EditError, ErrFormChanged,
// attempts.ErrEditInProgress,
// *InvalidRequestError, ErrRegistrationUnconfirmed, ErrEditUnconfirmed, or a
// Cvent error when nothing was sent.
func (r *Registrar) Edit(ctx context.Context, principal, uid string, edit Edit) (*attempts.Attempt, error) {
	if edit.FormRevision == "" {
		return nil, invalid("form_revision is required")
	}
	if err := checkEditShape(edit.Answers); err != nil {
		return nil, err
	}
	ctx, done := r.metrics.measure(ctx, opEdit)
	defer done()
	a, form, err := r.editable(ctx, principal, uid)
	if err != nil {
		return nil, err
	}
	if form.revision != edit.FormRevision {
		return nil, ErrFormChanged
	}
	answers, err := matchEdit(form, edit.Answers)
	if err != nil {
		return nil, err
	}
	logger := slog.With("registration_uid", a.UID, "event_uid", a.EventUID)
	at, _, err := r.editableAttendee(ctx, a, form)
	if err != nil {
		return nil, err
	}
	// The claim keeps a cancellation from being sent until the edit ends: an
	// edit sends the attendee as Accepted.
	claim, err := r.store.ClaimEdit(ctx, a.UID)
	switch {
	case errors.Is(err, attempts.ErrEditInProgress):
		return nil, err
	case errors.Is(err, attempts.ErrCancelSent), errors.Is(err, attempts.ErrInvalidTransition):
		return nil, &EditError{Code: CodeNotEditable, EventUID: a.EventUID}
	case err != nil:
		return nil, &StateError{Err: err}
	}
	shown, safe, err := r.sendEdit(ctx, logger, a, form, at, answers)
	if serr := r.store.SettleEdit(context.WithoutCancel(ctx), a.UID, claim, safe); serr != nil {
		logger.WarnContext(ctx, "edit claim not settled; cancellations wait for its guard to expire", log.ErrKey, serr)
	}
	switch {
	case err != nil:
		return nil, err
	case shown:
		logger.InfoContext(ctx, "registration answers edited", "answers", len(answers))
		return a, nil
	}
	logger.WarnContext(ctx, "edit not shown by Cvent within the read-back")
	return nil, ErrEditUnconfirmed
}

// editClaimWindow bounds an edit's update and read-back: it ends 10 seconds
// before the claim expires, leaving time to settle the claim.
var editClaimWindow = attempts.EditLease - 10*time.Second

// sendEdit sends the update and reads it back, within the edit's claim. It
// reports whether Cvent shows the edit, and whether the update is safe: it
// cannot reach Cvent later. It fails with an *EditError when Cvent refused
// it, or with the error that kept it from being sent.
func (r *Registrar) sendEdit(ctx context.Context, logger *slog.Logger, a *attempts.Attempt, form *editForm,
	at *cvent.Attendee, answers []cvent.Answer) (shown, safe bool, err error) {
	// Nothing is sent or read once the claim could have expired: a
	// cancellation may follow it.
	ctx, cancel := context.WithTimeout(ctx, editClaimWindow)
	defer cancel()
	err = r.cvent.UpdateAttendeeAnswers(ctx, cvent.AnswerUpdate{
		AttendeeID: a.AttendeeID, EventID: form.cventEventID, ContactID: at.ContactID,
		AdmissionItemID: at.AdmissionItemID, RegistrationTypeID: at.RegistrationTypeID,
		Answers: answers,
	})
	var e *cvent.Error
	unknown := errors.As(err, &e) && e.Reason == cvent.ReasonOutcomeUnknown
	switch {
	case err == nil, unknown:
	case refused(err):
		logger.ErrorContext(ctx, "edit refused by Cvent; the person is sent to Cvent", deniedAttrs(err)...)
		return false, true, &EditError{Code: CodeEditInCvent, EventUID: a.EventUID}
	default:
		logger.WarnContext(ctx, "edit not sent", log.ErrKey, err)
		return false, true, err
	}
	shown = r.editShown(ctx, logger, at, answers)
	// Only an update Cvent answered, and that it shows, is finished. One
	// with no answer may still be in flight even when the answers match:
	// they may have been there already.
	return shown, shown && !unknown, nil
}

// editable checks that the registration is the person's, confirmed, made
// here, and of an event open for native registration, and reads its form.
func (r *Registrar) editable(ctx context.Context, principal, uid string) (*attempts.Attempt, *editForm, error) {
	a, err := r.Status(ctx, principal, uid)
	if err != nil {
		return nil, nil, err
	}
	switch {
	case a.Origin == attempts.OriginCvent:
		return nil, nil, &EditError{Code: CodeEditInCvent, EventUID: a.EventUID}
	case a.State != attempts.StateConfirmed || a.AttendeeID == "" || a.Progress.CancelSent():
		// A cancellation sent and not resolved is never overtaken by an edit.
		return nil, nil, &EditError{Code: CodeNotEditable, EventUID: a.EventUID}
	}
	form, err := r.tickets.editForm(ctx, a.EventUID)
	var unavailable *UnavailableError
	switch {
	case errors.As(err, &unavailable), errors.Is(err, ErrEventDisabled):
		return nil, nil, &EditError{Code: CodeEditInCvent, EventUID: a.EventUID}
	case err != nil:
		return nil, nil, err
	}
	return a, form, nil
}

// editableAttendee reads the attendee with its answers and checks it is
// still the person's accepted registration on the event. An attendee
// cancelled or moved in Cvent is recorded cancelled.
func (r *Registrar) editableAttendee(ctx context.Context, a *attempts.Attempt, form *editForm) (*cvent.Attendee, []cvent.Answer, error) {
	logger := slog.With("registration_uid", a.UID, "event_uid", a.EventUID)
	at, answers, err := r.cvent.GetAttendeeAnswers(ctx, a.AttendeeID)
	switch {
	case notFound(err):
		logger.WarnContext(ctx, "edit not sent: confirmed attendee not found in Cvent")
		return nil, nil, ErrRegistrationUnconfirmed
	case err != nil:
		return nil, nil, err
	case !cvent.SameID(at.EventID, form.cventEventID):
		logger.WarnContext(ctx, "edit not sent: Cvent did not show the attendee's event")
		return nil, nil, ErrRegistrationUnconfirmed
	}
	if gone, reason := noLongerTheirs(a, at); gone {
		if _, err := r.recordCancelled(ctx, logger, a, reason); err != nil {
			return nil, nil, err
		}
		return nil, nil, &EditError{Code: CodeNotEditable, EventUID: a.EventUID}
	}
	switch {
	case at.ContactID == "":
		logger.WarnContext(ctx, "edit not sent: Cvent did not show the attendee's contact")
		return nil, nil, ErrRegistrationUnconfirmed
	case at.RegistrationTypeID == "", at.AdmissionItemID == "":
		// Sending the ticket recorded at signup could undo a change made in
		// Cvent.
		logger.WarnContext(ctx, "edit not sent: Cvent did not show the attendee's ticket")
		return nil, nil, ErrRegistrationUnconfirmed
	case !strings.EqualFold(at.Status, acceptedStatus):
		logger.WarnContext(ctx, "edit not sent: attendee is not accepted in Cvent", "cvent_status", at.Status)
		return nil, nil, &EditError{Code: CodeEditInCvent, EventUID: a.EventUID}
	}
	return at, answers, nil
}

// editShown reads the attendee's answers back until they show the edit on
// the same attendee, still accepted on its event for its contact, for at most
// editReadBack.
func (r *Registrar) editShown(ctx context.Context, logger *slog.Logger, before *cvent.Attendee, sent []cvent.Answer) bool {
	ctx, cancel := context.WithTimeout(ctx, editReadBack.budget)
	defer cancel()
	for i := range editReadBack.tries {
		if i > 0 {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(editReadBack.every):
			}
		}
		at, current, err := r.cvent.GetAttendeeAnswers(ctx, before.ID)
		if AccessDenied(err) {
			// No later read can succeed; the edit stays unconfirmed.
			logger.ErrorContext(ctx, "edit read-back refused: cvent refused the service's credentials",
				deniedAttrs(err)...)
			return false
		}
		if err == nil && strings.EqualFold(at.Status, acceptedStatus) && cvent.SameID(at.EventID, before.EventID) &&
			cvent.SameID(at.ContactID, before.ContactID) && applied(current, sent) {
			return true
		}
	}
	return false
}

// applied reports whether current shows every sent answer: the same values,
// in any order, or none for one cleared.
func applied(current, sent []cvent.Answer) bool {
	for _, s := range sent {
		var values []string
		if i := slices.IndexFunc(current, func(c cvent.Answer) bool { return cvent.SameID(c.QuestionID, s.QuestionID) }); i >= 0 {
			values = current[i].Values
		}
		if !slices.Equal(slices.Sorted(slices.Values(values)), slices.Sorted(slices.Values(s.Values))) {
			return false
		}
	}
	return true
}

// checkEditShape checks what can be checked without Cvent. Unlike a
// submission, an answer may have no values: it clears the question.
func checkEditShape(answers []cvent.Answer) error {
	if len(answers) == 0 {
		return invalid("answers must change at least one question")
	}
	seen := map[string]bool{}
	for _, a := range answers {
		if !cvent.IsID(a.QuestionID) {
			return invalid("question_id must be a Cvent ID")
		}
		id := strings.ToLower(a.QuestionID)
		if seen[id] {
			return invalid("question %s is answered more than once", a.QuestionID)
		}
		seen[id] = true
		for _, v := range a.Values {
			if strings.TrimSpace(v) == "" || !utf8.ValidString(v) || utf8.RuneCountInString(v) > maxAnswerValueLength {
				return invalid("question %s has an empty, invalid or too long value", a.QuestionID)
			}
		}
	}
	return nil
}

// matchEdit checks each answer against its current question, and refuses to
// clear a required one.
func matchEdit(form *editForm, answers []cvent.Answer) ([]cvent.Answer, error) {
	var set, cleared []cvent.Answer
	for _, a := range answers {
		if len(a.Values) > 0 {
			set = append(set, a)
			continue
		}
		i := slices.IndexFunc(form.questions, func(q cvent.Question) bool { return cvent.SameID(q.ID, a.QuestionID) })
		if i < 0 {
			return nil, invalid("question %s is not on this event's form", a.QuestionID)
		}
		if slices.ContainsFunc(form.required, func(id string) bool { return cvent.SameID(id, a.QuestionID) }) {
			return nil, invalid("question %s is required and cannot be cleared", a.QuestionID)
		}
		cleared = append(cleared, cvent.Answer{QuestionID: form.questions[i].ID, Values: []string{}})
	}
	matched, err := matchAnswers(form.questions, set)
	if err != nil {
		return nil, err
	}
	return append(matched, cleared...), nil
}

// ErrEventDisabled means the event is no longer configured or enabled for
// native registration.
var ErrEventDisabled = errors.New("event not enabled for native registration")

// editForm reads the event and its questions, without its tickets, and
// checks them as a form open does: the event is open, every question can be
// presented and the configuration still fits the form.
func (t *Tickets) editForm(ctx context.Context, eventUID string) (*editForm, error) {
	event, err := t.events.Native(eventUID)
	if err != nil {
		return nil, ErrEventDisabled
	}
	d := &cventData{}
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() (err error) { d.event, err = t.cvent.GetEvent(gctx, event.CventEventID); return })
	g.Go(func() (err error) { d.questions, err = t.cvent.ListQuestions(gctx, event.CventEventID); return })
	if err := g.Wait(); err != nil {
		return nil, &UpstreamError{Err: err}
	}
	if err := d.checkRead(); err != nil {
		return nil, err
	}
	form, err := d.configOnForm(event)
	if err != nil {
		logUnavailable(ctx, eventUID, err)
		return nil, err
	}
	if err := d.check(form.questions); err != nil {
		logUnavailable(ctx, eventUID, err)
		return nil, err
	}
	return &editForm{
		cventEventID: event.CventEventID,
		revision:     Revision(form.questions, form.required, form.links),
		questions:    form.questions,
		required:     form.required,
		links:        form.links,
		reusable:     event.ReusableQuestions(),
	}, nil
}
