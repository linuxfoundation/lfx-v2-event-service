// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"log/slog"

	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/auth"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// Editor edits a person's registration answers. It is nil while editing is
// off.
type Editor interface {
	EditForm(ctx context.Context, principal, uid string) (*registration.EditForm, error)
	Edit(ctx context.Context, principal, uid string, edit registration.Edit) (*attempts.Attempt, error)
	FallbackURL(eventUID string) (string, bool)
}

// WithEditing turns on GET /registrations/{registration_uid}/form and PUT
// /registrations/{registration_uid} (#14).
func (s *Service) WithEditing(e Editor) *Service {
	s.editor = e
	return s
}

// GetRegistrationEditForm returns the signed-in user's confirmed
// registration's edit form. Reads share the form-read rate limit.
func (s *Service) GetRegistrationEditForm(ctx context.Context, p *svc.GetRegistrationEditFormPayload) (*svc.RegistrationEditForm, error) {
	principal, err := s.editCaller(ctx, "get-registration-edit-form", s.formReads)
	if err != nil {
		return nil, err
	}
	form, err := s.editor.EditForm(ctx, principal, p.RegistrationUID)
	if err != nil {
		return nil, s.editError(ctx, p.RegistrationUID, err)
	}
	res := &svc.RegistrationEditForm{
		RegistrationUID: form.Attempt.UID,
		EventUID:        form.Attempt.EventUID,
		FormRevision:    form.Revision,
		Questions:       formResult(form.Attempt.EventUID, &registration.Form{Questions: form.Questions, Required: form.Required, Links: form.Links}).Questions,
		Answers:         make([]*svc.RegistrationAnswer, 0, len(form.Answers)),
		HiddenAnswers:   form.Sensitive,
	}
	for _, a := range form.Answers {
		res.Answers = append(res.Answers, &svc.RegistrationAnswer{QuestionID: a.QuestionID, Values: a.Values})
	}
	return res, nil
}

// EditRegistration changes the signed-in user's confirmed registration's
// answers. It answers 200 once Cvent shows them. Edits share the
// submission rate limit.
func (s *Service) EditRegistration(ctx context.Context, p *svc.EditRegistrationPayload) (*svc.RegistrationStatus, error) {
	principal, err := s.editCaller(ctx, "edit-registration", s.submissions)
	if err != nil {
		return nil, err
	}
	answers := make([]cvent.Answer, 0, len(p.Answers))
	for _, a := range p.Answers {
		if a == nil {
			return nil, &svc.BadRequestError{Code: "invalid_request", Message: "An answer is empty."}
		}
		answers = append(answers, cvent.Answer{QuestionID: a.QuestionID, Values: a.Values})
	}
	a, err := s.editor.Edit(ctx, principal, p.RegistrationUID,
		registration.Edit{FormRevision: p.FormRevision, Answers: answers})
	if err != nil {
		return nil, s.editError(ctx, p.RegistrationUID, err)
	}
	return &svc.RegistrationStatus{
		RegistrationUID: a.UID,
		EventUID:        a.EventUID,
		Status:          string(a.State),
		NextAction:      actionNone,
	}, nil
}

// editCaller returns the signed-in, not impersonated caller of an edit
// method, within its rate limit.
func (s *Service) editCaller(ctx context.Context, method string, limit *principalLimiter) (string, error) {
	principal, ok := auth.PrincipalFrom(ctx)
	if !ok {
		return "", errUnauthorized()
	}
	if principal.Impersonated {
		return "", errImpersonated(ctx, method)
	}
	if s.editor == nil {
		return "", errRegistrationNotFound()
	}
	if allowed, retryAfter := limit.allow(principal.Principal); !allowed {
		return "", &svc.RateLimitedError{Code: "rate_limited", Message: "Too many requests. Try again later.",
			RetryAfter: retryAfter}
	}
	return principal.Principal, nil
}

func (s *Service) editError(ctx context.Context, uid string, err error) error {
	var (
		refused *registration.EditError
		invalid *registration.InvalidRequestError
		state   *registration.StateError
	)
	switch {
	case errors.Is(err, attempts.ErrNotFound):
		return errRegistrationNotFound()
	case errors.Is(err, registration.ErrNotOwner):
		slog.WarnContext(ctx, "registration edit refused: not the owner", "registration_uid", uid)
		return &svc.ForbiddenError{Code: "forbidden", Message: "This registration is not yours."}
	case errors.As(err, &refused):
		return s.errNotEditable(refused)
	case errors.As(err, &invalid):
		return &svc.BadRequestError{Code: "invalid_request", Message: invalid.Message}
	case errors.Is(err, registration.ErrFormChanged):
		return &svc.ConflictError{Code: "form_changed",
			Message: "The registration form changed. Reload it and try again."}
	case errors.Is(err, attempts.ErrEditInProgress):
		return errEditInProgress()
	case errors.Is(err, registration.ErrRegistrationUnconfirmed):
		return &svc.UpstreamUnavailableError{Code: "registration_unconfirmed",
			Message: "Cvent could not confirm the registration. Try again later."}
	case errors.Is(err, registration.ErrEditUnconfirmed):
		return &svc.UpstreamUnavailableError{Code: "edit_unconfirmed",
			Message: "The change could not be confirmed yet. Reload the form, or send the same change again."}
	case errors.As(err, &state):
		slog.ErrorContext(ctx, "registration edit failed: state store failed", "registration_uid", uid, log.ErrKey, err)
		return errUpstreamUnavailable()
	default:
		// Cvent could not be read or written.
		slog.WarnContext(ctx, "registration edit failed", "registration_uid", uid, log.ErrKey, err)
		return errUpstreamUnavailable()
	}
}

// errEditInProgress answers a cancellation or edit while an edit of the
// registration's answers is in flight or may still reach Cvent.
func errEditInProgress() error {
	return &svc.ConflictError{Code: "edit_in_progress",
		Message: "A change to this registration is in progress. Try again in a few minutes."}
}

func (s *Service) errNotEditable(refused *registration.EditError) error {
	if refused.Code != registration.CodeEditInCvent {
		return &svc.ConflictError{Code: "not_editable", Message: "Only a confirmed registration can be changed."}
	}
	e := &svc.ConflictError{Code: "edit_in_cvent", Message: "This registration is changed through Cvent."}
	if url, ok := s.editor.FallbackURL(refused.EventUID); ok {
		e.FallbackURL = &url
	}
	return e
}
