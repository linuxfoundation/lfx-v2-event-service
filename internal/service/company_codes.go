// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"log/slog"
	"time"

	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/companycodes"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/auth"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// Each code is a write on Cvent's shared quota, so each issuer gets a small
// burst and a slow refill. The limit is per replica.
const (
	companyCodeBurst    = 10
	companyCodeInterval = 6 * time.Second
)

// CompanyCodes issues and reads company codes. It is nil while they are off.
type CompanyCodes interface {
	Create(ctx context.Context, req companycodes.Request) (*companycodes.Code, error)
	List(ctx context.Context, eventUID string) ([]*companycodes.Code, error)
	Get(ctx context.Context, eventUID, companyUID, uid string) (*companycodes.Code, error)
	RaiseCapacity(ctx context.Context, req companycodes.CapacityRequest) (*companycodes.Code, error)
	ExtendExpiry(ctx context.Context, req companycodes.ExpiryRequest) (*companycodes.Code, error)
}

// WithCompanyCodes turns on the company code routes (#145). Who may call each
// is decided by Heimdall.
func (s *Service) WithCompanyCodes(c CompanyCodes) *Service {
	s.companyCodes = c
	return s
}

// companyCodeCaller refuses a request with no caller, an impersonated session
// and, while company codes are off, any request.
func (s *Service) companyCodeCaller(ctx context.Context, method string) (auth.Principal, error) {
	principal, ok := auth.PrincipalFrom(ctx)
	switch {
	case !ok:
		return principal, errUnauthorized()
	case principal.Impersonated:
		return principal, errImpersonated(ctx, method)
	case s.companyCodes == nil:
		slog.InfoContext(ctx, "company codes not found", "reason", "company codes are off", "method", method)
		return principal, errNoCompanyCodes()
	}
	return principal, nil
}

// CreateCompanyCode issues a code to a company.
func (s *Service) CreateCompanyCode(ctx context.Context, p *svc.CreateCompanyCodePayload) (*svc.CompanyCode, error) {
	principal, err := s.companyCodeCaller(ctx, "create-company-code")
	if err != nil {
		return nil, err
	}
	if allowed, retryAfter := s.codeIssues.allow(principal.Principal); !allowed {
		slog.InfoContext(ctx, "company code create rate limited", "event_uid", p.EventUID)
		return nil, &svc.RateLimitedError{Code: "rate_limited", Message: "Too many requests. Try again later.",
			RetryAfter: retryAfter}
	}
	code, err := s.companyCodes.Create(ctx, companycodes.Request{
		EventUID: p.EventUID, IdempotencyKey: p.IdempotencyKey, CreatedBy: principal.Principal,
		CompanyUID: p.CompanyUID, CompanyName: p.CompanyName, EventSlug: p.EventSlug, EventName: p.EventName,
		Method: p.Method, Value: p.Value, Capacity: p.Capacity, ExpiresOn: p.ExpiresOn,
		AdmissionItemIDs: p.AdmissionItemIds, CreatedByName: s.personName(ctx, principal.Principal),
	})
	if err != nil {
		return nil, companyCodeError(ctx, err)
	}
	return staffCodeResult(code), nil
}

// ListCompanyCodes lists an event's codes.
func (s *Service) ListCompanyCodes(ctx context.Context, p *svc.ListCompanyCodesPayload) (*svc.CompanyCodeList, error) {
	if _, err := s.companyCodeCaller(ctx, "list-company-codes"); err != nil {
		return nil, err
	}
	codes, err := s.companyCodes.List(ctx, p.EventUID)
	if err != nil {
		return nil, companyCodeError(ctx, err)
	}
	list := &svc.CompanyCodeList{Codes: make([]*svc.CompanyCode, 0, len(codes))}
	for _, code := range codes {
		list.Codes = append(list.Codes, staffCodeResult(code))
	}
	return list, nil
}

// GetCompanyCode reveals one of a company's codes.
func (s *Service) GetCompanyCode(ctx context.Context, p *svc.GetCompanyCodePayload) (*svc.CompanyCode, error) {
	if _, err := s.companyCodeCaller(ctx, "get-company-code"); err != nil {
		return nil, err
	}
	code, err := s.companyCodes.Get(ctx, p.EventUID, p.CompanyUID, p.UID)
	if err != nil {
		return nil, companyCodeError(ctx, err)
	}
	return companyCodeResult(code), nil
}

// RaiseCompanyCodeCapacity adds uses to a company's code (#170).
func (s *Service) RaiseCompanyCodeCapacity(ctx context.Context, p *svc.RaiseCompanyCodeCapacityPayload) (*svc.CompanyCode, error) {
	principal, err := s.companyCodeCaller(ctx, "raise-company-code-capacity")
	if err != nil {
		return nil, err
	}
	// A write on Cvent's quota, as issuing is, so it shares the issuer's limit.
	if allowed, retryAfter := s.codeIssues.allow(principal.Principal); !allowed {
		slog.InfoContext(ctx, "company code capacity rate limited", "event_uid", p.EventUID)
		return nil, &svc.RateLimitedError{Code: "rate_limited", Message: "Too many requests. Try again later.",
			RetryAfter: retryAfter}
	}
	code, err := s.companyCodes.RaiseCapacity(ctx, companycodes.CapacityRequest{
		EventUID: p.EventUID, UID: p.UID, IdempotencyKey: p.IdempotencyKey, Principal: principal.Principal,
		Capacity: p.Capacity,
	})
	if err != nil {
		return nil, capacityError(ctx, err)
	}
	return staffCodeResult(code), nil
}

func capacityError(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, companycodes.ErrBelowInUse):
		return &svc.ConflictError{Code: "capacity_below_in_use",
			Message: "That is fewer uses than are already used or held."}
	case errors.Is(err, companycodes.ErrNotIncreased):
		return &svc.ConflictError{Code: "capacity_not_increased", Message: "The number of uses can only go up."}
	case errors.Is(err, companycodes.ErrExpired):
		return &svc.ConflictError{Code: "code_expired", Message: "This code has expired."}
	case errors.Is(err, companycodes.ErrInvalid):
		return &svc.BadRequestError{Code: "invalid_request", Message: "Check the number of uses."}
	case errors.Is(err, companycodes.ErrConflict):
		return &svc.ConflictError{Code: "idempotency_conflict", Message: "This request was already made with different details."}
	}
	return companyCodeError(ctx, err)
}

// ExtendCompanyCodeExpiry moves a company code's last day later (#173).
func (s *Service) ExtendCompanyCodeExpiry(ctx context.Context, p *svc.ExtendCompanyCodeExpiryPayload) (*svc.CompanyCode, error) {
	principal, err := s.companyCodeCaller(ctx, "extend-company-code-expiry")
	if err != nil {
		return nil, err
	}
	// A write on Cvent's quota, as issuing is, so it shares the issuer's limit.
	if allowed, retryAfter := s.codeIssues.allow(principal.Principal); !allowed {
		slog.InfoContext(ctx, "company code expiry rate limited", "event_uid", p.EventUID)
		return nil, &svc.RateLimitedError{Code: "rate_limited", Message: "Too many requests. Try again later.",
			RetryAfter: retryAfter}
	}
	code, err := s.companyCodes.ExtendExpiry(ctx, companycodes.ExpiryRequest{
		EventUID: p.EventUID, UID: p.UID, IdempotencyKey: p.IdempotencyKey, Principal: principal.Principal,
		ExpiresOn: p.ExpiresOn,
	})
	if err != nil {
		return nil, expiryError(ctx, err)
	}
	return staffCodeResult(code), nil
}

func expiryError(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, companycodes.ErrNotLater):
		return &svc.ConflictError{Code: "expiry_not_later", Message: "The expiry date can only move later."}
	case errors.Is(err, companycodes.ErrAfterEventEnd):
		return &svc.ConflictError{Code: "expiry_after_event_end", Message: "The code cannot expire after the event ends."}
	case errors.Is(err, companycodes.ErrInvalid):
		return &svc.BadRequestError{Code: "invalid_request", Message: "Check the expiry date."}
	case errors.Is(err, companycodes.ErrConflict):
		return &svc.ConflictError{Code: "idempotency_conflict", Message: "This request was already made with different details."}
	}
	return companyCodeError(ctx, err)
}

func errNoCompanyCodes() error {
	return &svc.NotFoundError{Code: "not_found", Message: "Company codes are not available for this event."}
}

func companyCodeError(ctx context.Context, err error) error {
	var exists *companycodes.ExistsError
	switch {
	case errors.As(err, &exists):
		uid := exists.UID
		return &svc.ConflictError{Code: "company_code_exists", UID: &uid,
			Message: "This company already has a code for this event."}
	case errors.Is(err, companycodes.ErrNotAvailable), errors.Is(err, companycodes.ErrNotFound):
		return errNoCompanyCodes()
	case errors.Is(err, companycodes.ErrInvalid):
		return &svc.BadRequestError{Code: "invalid_request", Message: "Check the discount, number of uses and date."}
	case errors.Is(err, companycodes.ErrConflict):
		return &svc.ConflictError{Code: "idempotency_conflict", Message: "This code was already requested with different details."}
	case errors.Is(err, companycodes.ErrUnavailable):
		return &svc.UpstreamUnavailableError{Code: "upstream_unavailable",
			Message: "The registration system could not be reached. Try again shortly."}
	}
	slog.ErrorContext(ctx, "company code request failed", log.ErrKey, err)
	return &svc.InternalServerError{Code: "internal_error", Message: "An unexpected error occurred."}
}

func companyCodeResult(c *companycodes.Code) *svc.CompanyCode {
	return &svc.CompanyCode{
		UID: c.UID, EventUID: c.EventUID, EventSlug: c.EventSlug, EventName: c.EventName,
		CompanyUID: c.CompanyUID, CompanyName: c.CompanyName, Method: c.Method, Value: c.Value,
		Currency: c.Currency, Capacity: c.Capacity, Used: c.Used, ExpiresOn: c.ExpiresOn, Active: c.Active,
		CodeHint: c.CodeHint, CreatedAt: c.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt: c.UpdatedAt.UTC().Format(time.RFC3339), Code: c.Code, SharedCount: c.SharedCount,
	}
}

// staffCodeResult adds who issued the code, which only the issuer routes say.
func staffCodeResult(c *companycodes.Code) *svc.CompanyCode {
	out := companyCodeResult(c)
	addsUses, extendsExpiry := true, true
	out.AddsUses, out.ExtendsExpiry = &addsUses, &extendsExpiry
	if c.IssuedBy != "" {
		out.IssuedBy = &svc.CompanyCodeIssuer{Username: c.IssuedBy, Name: c.IssuedByName}
	}
	return out
}
