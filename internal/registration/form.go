// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

// Form is an event's registration form, read from Cvent on every call.
type Form struct {
	CventEventID string
	// Revision identifies the questions and choices the form was built from.
	Revision string
	Tickets  []Ticket
	// Questions are in the order Cvent returned them. Applicability and
	// display order are not known.
	Questions []cvent.Question
	// Required are the IDs of the questions the event's configuration
	// requires. Cvent's API does not say which are.
	Required []string
	// Links are the configured question links, such as an event's code of
	// conduct, by question ID as Cvent spells it. Cvent's API drops links
	// from question text.
	Links map[string]string
}

// Form returns the event's form: the eligible tickets and the questions, from
// one fresh Cvent read. It fails like Offer.
func (t *Tickets) Form(ctx context.Context, eventUID string) (*Form, error) {
	offer, err := t.Offer(ctx, eventUID)
	if err != nil {
		return nil, err
	}
	return &Form{
		CventEventID: offer.CventEventID,
		Revision:     Revision(offer.Questions, offer.Required, offer.Links),
		Tickets:      offer.Tickets,
		Questions:    offer.Questions,
		Required:     offer.Required,
		Links:        offer.Links,
	}, nil
}

// FallbackURL returns the event's configured Cvent registration page, if any.
func (t *Tickets) FallbackURL(eventUID string) (string, bool) {
	return t.events.FallbackURL(eventUID)
}

// revisionVersion changes whenever the revision's input or encoding does, so
// a revision from an older release never matches a newer one by accident.
const revisionVersion = "form-revision/v3"

// Revision returns an opaque digest of the questions and choices, of which
// questions the configuration requires, and of the configured question links. It depends only on their content, not
// on the order Cvent returned them in, so every replica computes the same
// revision from the same data. It holds no answers or identity, and it cannot
// see Cvent settings the API does not return.
func Revision(questions []cvent.Question, required []string, links map[string]string) string {
	type choice struct {
		ID   string `json:"id"`
		Text string `json:"text"`
	}
	type question struct {
		ID              string   `json:"id"`
		Code            string   `json:"code"`
		Tag             string   `json:"tag"`
		Text            string   `json:"text"`
		Type            string   `json:"type"`
		ChoicesNotFound bool     `json:"choices_not_found"`
		Choices         []choice `json:"choices"`
	}
	canonical := make([]question, 0, len(questions))
	for _, q := range questions {
		choices := make([]choice, 0, len(q.Choices))
		for _, c := range q.Choices {
			choices = append(choices, choice{ID: strings.ToLower(c.ID), Text: c.Text})
		}
		slices.SortFunc(choices, func(a, b choice) int {
			if n := strings.Compare(a.ID, b.ID); n != 0 {
				return n
			}
			return strings.Compare(a.Text, b.Text)
		})
		canonical = append(canonical, question{
			ID:              strings.ToLower(q.ID),
			Code:            q.Code,
			Tag:             q.Tag,
			Text:            q.Text,
			Type:            q.Type,
			ChoicesNotFound: q.ChoicesNotFound,
			Choices:         choices,
		})
	}
	// Question IDs are unique within a read (see read), so ordering by ID is
	// total.
	slices.SortFunc(canonical, func(a, b question) int { return strings.Compare(a.ID, b.ID) })
	requiredIDs := make([]string, 0, len(required))
	for _, id := range required {
		requiredIDs = append(requiredIDs, strings.ToLower(id))
	}
	slices.Sort(requiredIDs)
	type link struct {
		ID  string `json:"id"`
		URL string `json:"url"`
	}
	linkList := make([]link, 0, len(links))
	for id, url := range links {
		linkList = append(linkList, link{ID: strings.ToLower(id), URL: url})
	}
	slices.SortFunc(linkList, func(a, b link) int { return strings.Compare(a.ID, b.ID) })
	data, err := json.Marshal(struct {
		Version   string     `json:"version"`
		Questions []question `json:"questions"`
		Required  []string   `json:"required"`
		Links     []link     `json:"links"`
	}{revisionVersion, canonical, requiredIDs, linkList})
	if err != nil {
		// Marshalling strings, bools and slices of them cannot fail.
		panic(err)
	}
	sum := sha256.Sum256(data)
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// Submission is a registration as submitted, before it is checked. Answer
// values are personal data: they are never logged or stored.
type Submission struct {
	RegistrationTypeID string
	AdmissionItemID    string
	FormRevision       string
	Answers            []cvent.Answer
	// DiscountCode is a person-entered discount code, empty for none. Only a
	// code that brings a paid ticket to zero is registered for here.
	DiscountCode string
}

// maxAnswerValueLength bounds one answer value, in characters. Cvent's own
// limit has not been verified; this only rejects abusive payloads.
const maxAnswerValueLength = 2000

// ErrFormChanged means the questions or choices changed since the form was
// read. The client reloads the form; nothing was written to Cvent.
var ErrFormChanged = errors.New("registration form changed")

// InvalidRequestError means the submission is malformed or does not match the
// current form. Its message names at most a question ID, never a value.
type InvalidRequestError struct {
	Message string
}

func (e *InvalidRequestError) Error() string { return "invalid registration request: " + e.Message }

func invalid(format string, args ...any) error {
	return &InvalidRequestError{Message: fmt.Sprintf(format, args...)}
}

// CheckSubmission checks a submission against a Cvent read before any
// attendee write: the ticket is still approved, open and free, the form has
// not changed, and every answer fits a current question. The read is the
// event's latest, from any replica, when it began less than the reuse window
// ago (WithFormReuse), usually the read the form was opened from; otherwise
// a new one. It returns the
// selection and the answers to send to Cvent.
//
// A question the event's configuration requires must be answered. Cvent's
// API does not say which questions are required, so no other is.
func (t *Tickets) CheckSubmission(ctx context.Context, eventUID string, sub Submission) (*Selection, []cvent.Answer, error) {
	if sub.FormRevision == "" {
		return nil, nil, invalid("form_revision is required")
	}
	if err := checkAnswerShape(sub.Answers); err != nil {
		return nil, nil, err
	}
	// The revision is compared after the configuration drift check, which
	// offers the fallback, and before the availability checks, so a question
	// that changed to an unsupported type reports a changed form.
	code, err := NormalizeCode(sub.DiscountCode)
	if err != nil {
		return nil, nil, err
	}
	selection, err := t.checkSelection(ctx, eventUID, sub.RegistrationTypeID, sub.AdmissionItemID, code,
		func(d *cventData, form formConfig) error {
			if Revision(form.questions, form.required, form.links) != sub.FormRevision {
				return ErrFormChanged
			}
			return nil
		})
	if err != nil {
		return nil, nil, err
	}
	answers, err := matchAnswers(selection.Questions, sub.Answers)
	if err != nil {
		return nil, nil, err
	}
	for _, id := range selection.Required {
		if !slices.ContainsFunc(answers, func(a cvent.Answer) bool { return cvent.SameID(a.QuestionID, id) }) {
			return nil, nil, invalid("question %s is required", id)
		}
	}
	return selection, answers, nil
}

// checkAnswerShape checks what can be checked without Cvent.
func checkAnswerShape(answers []cvent.Answer) error {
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
		if len(a.Values) == 0 {
			return invalid("question %s has no values", a.QuestionID)
		}
		for _, v := range a.Values {
			if strings.TrimSpace(v) == "" || !utf8.ValidString(v) || utf8.RuneCountInString(v) > maxAnswerValueLength {
				return invalid("question %s has an empty, invalid or too long value", a.QuestionID)
			}
		}
	}
	return nil
}

// matchAnswers checks each answer against the current question it answers
// and returns the answers keyed by Cvent's question IDs. Choice answers are
// the choice text, which is what Cvent accepts.
func matchAnswers(questions []cvent.Question, answers []cvent.Answer) ([]cvent.Answer, error) {
	out := make([]cvent.Answer, 0, len(answers))
	for _, a := range answers {
		i := slices.IndexFunc(questions, func(q cvent.Question) bool { return cvent.SameID(q.ID, a.QuestionID) })
		if i < 0 {
			return nil, invalid("question %s is not on this event's form", a.QuestionID)
		}
		q := questions[i]
		needsChoices, ok := supportedQuestionTypes[q.Type]
		if !ok {
			return nil, invalid("question %s has an unsupported type", a.QuestionID)
		}
		switch {
		case !needsChoices || q.Type == "SingleChoice":
			if len(a.Values) != 1 {
				return nil, invalid("question %s takes exactly one value", a.QuestionID)
			}
		case q.Type == "MultiChoice":
			if len(slices.Compact(slices.Sorted(slices.Values(a.Values)))) != len(a.Values) {
				return nil, invalid("question %s has repeated values", a.QuestionID)
			}
		}
		if needsChoices {
			for _, v := range a.Values {
				if !slices.ContainsFunc(q.Choices, func(c cvent.Choice) bool { return c.Text == v }) {
					return nil, invalid("question %s has a value that is not one of its choices", a.QuestionID)
				}
			}
		}
		out = append(out, cvent.Answer{QuestionID: q.ID, Values: slices.Clone(a.Values)})
	}
	return out, nil
}
