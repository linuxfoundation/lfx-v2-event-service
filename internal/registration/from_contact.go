// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/profile"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// contactQuestion is a question the contact detail named by field answers.
type contactQuestion struct {
	question cvent.Question
	field    string
}

// fromContactOnForm returns the questions the configuration answers from the
// contact, in Cvent's order. One Cvent no longer has is drift, like a required
// one.
func (d *cventData) fromContactOnForm(event config.EventRegistration) ([]contactQuestion, error) {
	configured := event.ContactQuestions()
	ids := slices.Collect(maps.Keys(configured))
	var out []contactQuestion
	for _, q := range d.questions {
		if i := slices.IndexFunc(ids, func(id string) bool { return cvent.SameID(q.ID, id) }); i >= 0 {
			out = append(out, contactQuestion{question: q, field: configured[ids[i]]})
		}
	}
	if len(out) != len(ids) {
		return nil, &UnavailableError{Reason: ReasonFormConfigMismatch}
	}
	return out, nil
}

// answerFromContact adds the answers of the questions the contact details
// answer: from the details the person submitted, or else their profile. A
// detail that is empty, or that the question cannot take, leaves its question
// unanswered rather than stopping the registration.
func (c *create) answerFromContact(ctx context.Context, sel *Selection, answers []cvent.Answer) []cvent.Answer {
	if len(sel.fromContact) == 0 {
		return answers
	}
	var details ContactDetails
	switch {
	case c.details != nil:
		details = *c.details
	case c.r.profiles != nil:
		read := c.profile
		if read == nil {
			read = func() (profile.Profile, error) { return c.r.profiles.Profile(ctx, c.who.Principal) }
		}
		p, err := read()
		if err != nil {
			slog.WarnContext(ctx, "questions not answered from the contact: the profile cannot be read",
				"registration_uid", c.uid, log.ErrKey, err)
			return answers
		}
		details = detailsFromProfile(p)
	}
	for _, f := range sel.fromContact {
		value, ok := contactValue(f, details)
		if !ok {
			slog.WarnContext(ctx, "question not answered from the contact: it cannot take the detail",
				"registration_uid", c.uid, "question_id", f.question.ID)
		}
		if value != "" {
			answers = append(answers, cvent.Answer{QuestionID: f.question.ID, Values: []string{value}})
		}
	}
	return answers
}

// contactValue is the contact's answer to the question, empty when the detail
// is. ok is false when the question is of a type the service does not answer,
// or takes a choice and none is the detail. A country is matched by its name
// or code.
func contactValue(f contactQuestion, d ContactDetails) (value string, ok bool) {
	var spellings []string
	switch f.field {
	case config.ContactCountry:
		if d.CountryCode != "" {
			spellings = append(profile.CountryNames(d.CountryCode), d.CountryCode)
		}
	case config.ContactPostalCode:
		if d.PostalCode != "" {
			spellings = []string{d.PostalCode}
		}
	}
	if len(spellings) == 0 {
		return "", true
	}
	// The form's type check covers only the questions it asks.
	if !questionSupported(f.question) {
		return "", false
	}
	if !supportedQuestionTypes[f.question.Type] {
		return spellings[0], true
	}
	for _, s := range spellings {
		for _, c := range f.question.Choices {
			if strings.EqualFold(c.Text, s) {
				return c.Text, true
			}
		}
	}
	return "", false
}
