// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"goa.design/goa/v3/security"

	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/auth"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// JWTAuth authenticates the caller and puts their identity in the context.
// The cause of a failure is logged by the authenticator, never returned.
func (s *Service) JWTAuth(ctx context.Context, token string, _ *security.JWTScheme) (context.Context, error) {
	principal, err := s.auth.ParsePrincipal(ctx, token)
	if err != nil {
		return ctx, errUnauthorized()
	}
	return auth.WithPrincipal(ctx, principal), nil
}

// GetRegistrationForm reads the event's form live from Cvent. Any signed-in
// user may read it: only public tickets are offered, and no authorization
// relation for forms has been agreed. Reads are rate limited per principal.
func (s *Service) GetRegistrationForm(ctx context.Context, p *svc.GetRegistrationFormPayload) (*svc.RegistrationForm, error) {
	principal, ok := auth.PrincipalFrom(ctx)
	if !ok {
		return nil, errUnauthorized()
	}
	if s.forms == nil {
		return nil, errNotFound()
	}
	if allowed, retryAfter := s.formReads.allow(principal.Principal); !allowed {
		slog.InfoContext(ctx, "registration form read rate limited", "event_uid", p.EventUID)
		return nil, &svc.RateLimitedError{
			Code:       "rate_limited",
			Message:    "Too many requests. Try again later.",
			RetryAfter: retryAfter,
		}
	}
	if !s.admitted(ctx, p.EventUID, principal.Principal) {
		return nil, refusedForm()
	}
	// The profile is read alongside the form, and is optional: once the
	// form is ready it gets at most prefillWait more, so a slow auth service
	// never holds a ready form.
	prefillCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	contact := make(chan *svc.ContactDetails, 1)
	go func() { contact <- s.prefill(prefillCtx, principal.Principal) }()
	form, err := s.forms.Form(ctx, p.EventUID)
	if err != nil {
		return nil, s.formError(ctx, p.EventUID, err)
	}
	res := formResult(p.EventUID, form)
	timer := time.NewTimer(s.prefillWait)
	defer timer.Stop()
	select {
	case res.Contact = <-contact:
	case <-timer.C:
		slog.WarnContext(ctx, "registration form sent without contact details: profile read too slow")
	}
	return res, nil
}

// defaultPrefillWait is how long a ready form waits for the profile.
const defaultPrefillWait = time.Second

// Prefiller reads a person's contact details for the form to prefill.
type Prefiller interface {
	Prefill(ctx context.Context, principal string) (*registration.ContactDetails, error)
}

// WithPrefill makes the form carry the signed-in person's contact details.
func (s *Service) WithPrefill(p Prefiller) *Service {
	s.prefiller = p
	return s
}

// prefill returns the person's contact details for the form, or nil. A
// profile that cannot be read leaves the form without them rather than
// failing it: the person can still type their details.
func (s *Service) prefill(ctx context.Context, principal string) *svc.ContactDetails {
	if s.prefiller == nil {
		return nil
	}
	d, err := s.prefiller.Prefill(ctx, principal)
	if err != nil {
		slog.WarnContext(ctx, "registration form sent without contact details: profile unreadable", log.ErrKey, err)
		return nil
	}
	if *d == (registration.ContactDetails{}) {
		return nil
	}
	return &svc.ContactDetails{
		FirstName: optional(d.FirstName), LastName: optional(d.LastName), Company: optional(d.Company),
		JobTitle: optional(d.JobTitle), Address1: optional(d.Address1), Address2: optional(d.Address2),
		City: optional(d.City), RegionCode: optional(d.RegionCode), PostalCode: optional(d.PostalCode),
		CountryCode: optional(d.CountryCode),
	}
}

// contactDetails is the submitted contact, or nil when none was sent.
func contactDetails(c *svc.ContactDetails) *registration.ContactDetails {
	if c == nil {
		return nil
	}
	v := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}
	return &registration.ContactDetails{
		FirstName: v(c.FirstName), LastName: v(c.LastName), Company: v(c.Company), JobTitle: v(c.JobTitle),
		Address1: v(c.Address1), Address2: v(c.Address2), City: v(c.City), RegionCode: v(c.RegionCode),
		PostalCode: v(c.PostalCode), CountryCode: v(c.CountryCode),
	}
}

func (s *Service) formError(ctx context.Context, eventUID string, err error) error {
	var upstream *registration.UpstreamError
	switch {
	case errors.Is(err, config.ErrRegistrationDisabled),
		errors.Is(err, config.ErrEventNotConfigured),
		errors.Is(err, config.ErrEventNotEnabled):
		return errNotFound()
	case errors.As(err, &upstream):
		cventFailed(ctx, "registration form unavailable: cvent read failed", err, "event_uid", eventUID)
		return &svc.UpstreamUnavailableError{
			Code:    "upstream_unavailable",
			Message: "Registration data is temporarily unavailable. Try again.",
		}
	}
	if reason, ok := registration.UnavailableReason(err); ok {
		e := &svc.RegistrationUnavailableError{
			Code:    "registration_unavailable",
			Message: "Native registration is not available for this event.",
			Reason:  string(reason),
		}
		if url, ok := s.forms.FallbackURL(eventUID); ok {
			e.FallbackURL = &url
		}
		return e
	}
	slog.ErrorContext(ctx, "registration form failed", "event_uid", eventUID, log.ErrKey, err)
	return &svc.InternalServerError{Code: "internal_error", Message: "An unexpected error occurred."}
}

func formResult(eventUID string, form *registration.Form) *svc.RegistrationForm {
	res := &svc.RegistrationForm{
		EventUID:     eventUID,
		FormRevision: form.Revision,
		Tickets:      make([]*svc.FormTicket, 0, len(form.Tickets)),
		Questions:    make([]*svc.FormQuestion, 0, len(form.Questions)),
	}
	for _, t := range form.Tickets {
		ticket := &svc.FormTicket{
			RegistrationTypeID: t.RegistrationTypeID,
			AdmissionItemID:    t.AdmissionItemID,
			Name:               t.Name,
			Fee:                &svc.TicketFee{AmountMinor: t.Fee.AmountMinor, Currency: t.Fee.Currency},
			Registration:       "native",
		}
		if !t.Native() {
			ticket.Registration = "cvent"
			ticket.RegistrationURL = &t.RegistrationURL
		}
		res.Tickets = append(res.Tickets, ticket)
	}
	for _, q := range form.Questions {
		question := &svc.FormQuestion{
			ID:       q.ID,
			Text:     q.Text,
			Type:     q.Type,
			Code:     optional(q.Code),
			Tag:      optional(q.Tag),
			Choices:  make([]*svc.FormChoice, 0, len(q.Choices)),
			Required: slices.ContainsFunc(form.Required, func(id string) bool { return cvent.SameID(id, q.ID) }),
			Link:     optional(form.Links[q.ID]),
		}
		for _, c := range q.Choices {
			question.Choices = append(question.Choices, &svc.FormChoice{ID: optional(c.ID), Text: c.Text})
		}
		res.Questions = append(res.Questions, question)
	}
	return res
}

// optional returns nil for a value Cvent did not supply, so it is omitted
// rather than sent empty.
func optional(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

// errImpersonated refuses a session in which someone acts as the principal.
// Registering and reading a registration show or create a confirmation
// number, which admits its owner at check-in, so only the owner may do them.
func errImpersonated(ctx context.Context, method string) error {
	slog.WarnContext(ctx, "refused an impersonated session", "method", method)
	return &svc.ForbiddenError{Code: "impersonation_not_allowed",
		Message: "This is not available while acting as another user."}
}

func errUnauthorized() error {
	return &svc.UnauthorizedError{Code: "unauthorized", Message: "Authentication is required."}
}

func errNotFound() error {
	return &svc.NotFoundError{Code: "not_found", Message: "The event does not offer native registration."}
}
