// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/companycodes"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/profile"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// Each share request sends up to twenty emails, so each company gets a small
// burst and a slow refill. The limit is per replica.
const (
	codeShareBurst    = 5
	codeShareInterval = 30 * time.Second
	// redeemTimeout bounds marking a share registered, which never fails the
	// registration.
	redeemTimeout = 5 * time.Second
)

// CompanyCodeSharing shares company codes and reads who has them.
type CompanyCodeSharing interface {
	Share(ctx context.Context, req companycodes.ShareRequest) (*companycodes.ShareResult, error)
	History(ctx context.Context, eventUID, companyUID, uid string) ([]*companycodes.Share, error)
	SharedWith(ctx context.Context, emails []string) ([]*companycodes.SharedCode, error)
	ShareEvent(ctx context.Context, req companycodes.EventShareRequest) (*companycodes.ShareResult, error)
	EventHistory(ctx context.Context, eventUID, companyUID string) ([]*companycodes.Share, error)
	CompanyEventShares(ctx context.Context, companyUID string) ([]companycodes.EventShareCount, error)
}

// People reads names and verified addresses from the auth service.
type People interface {
	Profile(ctx context.Context, username string) (profile.Profile, error)
	VerifiedEmails(ctx context.Context, username string) ([]string, error)
}

// Redemptions marks the share a registration redeemed.
type Redemptions interface {
	Redeemed(ctx context.Context, eventUID, code, email, registrationUID string, confirmed bool) error
}

// WithCompanyCodeSharing turns on sharing company codes (#168).
func (s *Service) WithCompanyCodeSharing(shares CompanyCodeSharing, people People) *Service {
	s.shares, s.people = shares, people
	return s
}

// WithRedemptions marks shares registered as registrations are made here.
func (s *Service) WithRedemptions(r Redemptions) *Service {
	s.redemptions = r
	return s
}

// personName is the person's name from their profile, or "" when it cannot be
// read: a name never holds up a request.
func (s *Service) personName(ctx context.Context, username string) string {
	if s.people == nil {
		return ""
	}
	p, err := s.people.Profile(ctx, username)
	if err != nil {
		slog.WarnContext(ctx, "name not read", log.ErrKey, err)
		return ""
	}
	return strings.TrimSpace(strings.TrimSpace(p.GivenName) + " " + strings.TrimSpace(p.FamilyName))
}

// redeemed records a registration made with a code. It is best effort.
func (s *Service) redeemed(ctx context.Context, a *attempts.Attempt, code, email string) {
	if s.redemptions == nil || code == "" || a.State == attempts.StateRejected || a.State == attempts.StateCancelled {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), redeemTimeout)
	defer cancel()
	if err := s.redemptions.Redeemed(ctx, a.EventUID, strings.TrimSpace(code), email, a.UID,
		a.State == attempts.StateConfirmed); err != nil {
		slog.WarnContext(ctx, "company code share not marked registered", "registration_uid", a.UID, log.ErrKey, err)
	}
}

// ShareCompanyCode emails a company's code to people on its domains.
func (s *Service) ShareCompanyCode(ctx context.Context, p *svc.ShareCompanyCodePayload) (*svc.CompanyCodeShareResult, error) {
	principal, err := s.companyCodeCaller(ctx, "share-company-code")
	if err != nil {
		return nil, err
	}
	if s.shares == nil {
		return nil, errNoCompanyCodes()
	}
	if allowed, retryAfter := s.codeShares.allow(p.CompanyUID); !allowed {
		slog.InfoContext(ctx, "company code share rate limited", "event_uid", p.EventUID)
		return nil, &svc.RateLimitedError{Code: "rate_limited", Message: "Too many requests. Try again later.",
			RetryAfter: retryAfter}
	}
	result, err := s.shares.Share(ctx, companycodes.ShareRequest{
		EventUID: p.EventUID, CompanyUID: p.CompanyUID, UID: p.UID, IdempotencyKey: p.IdempotencyKey,
		Principal: principal.Principal, SenderName: s.personName(ctx, principal.Principal),
		Emails: p.Emails, Message: deref(p.Message),
	})
	if err != nil {
		return nil, shareError(ctx, err)
	}
	return shareResult(result), nil
}

func shareResult(result *companycodes.ShareResult) *svc.CompanyCodeShareResult {
	out := &svc.CompanyCodeShareResult{Sent: result.Sent, Refused: make([]*svc.CompanyCodeRefusal, 0, len(result.Refused))}
	for _, r := range result.Refused {
		out.Refused = append(out.Refused, &svc.CompanyCodeRefusal{Email: r.Email, Reason: r.Reason})
	}
	return out
}

// ShareEvent emails an event's registration link to people on a company's
// domains (#170). It shares the company's limit with code shares.
func (s *Service) ShareEvent(ctx context.Context, p *svc.ShareEventPayload) (*svc.CompanyCodeShareResult, error) {
	principal, err := s.companyCodeCaller(ctx, "share-event")
	if err != nil {
		return nil, err
	}
	if s.shares == nil {
		return nil, errNoCompanyCodes()
	}
	if allowed, retryAfter := s.codeShares.allow(p.CompanyUID); !allowed {
		slog.InfoContext(ctx, "event share rate limited", "event_uid", p.EventUID)
		return nil, &svc.RateLimitedError{Code: "rate_limited", Message: "Too many requests. Try again later.",
			RetryAfter: retryAfter}
	}
	result, err := s.shares.ShareEvent(ctx, companycodes.EventShareRequest{
		EventUID: p.EventUID, CompanyUID: p.CompanyUID, EventSlug: deref(p.EventSlug),
		IdempotencyKey: p.IdempotencyKey, Principal: principal.Principal,
		SenderName: s.personName(ctx, principal.Principal), Emails: p.Emails, Message: deref(p.Message),
	})
	if err != nil {
		return nil, shareError(ctx, err)
	}
	return shareResult(result), nil
}

// ListEventShares lists who a company shared an event with.
func (s *Service) ListEventShares(ctx context.Context, p *svc.ListEventSharesPayload) (*svc.CompanyCodeShareList, error) {
	if _, err := s.companyCodeCaller(ctx, "list-event-shares"); err != nil {
		return nil, err
	}
	if s.shares == nil {
		return nil, errNoCompanyCodes()
	}
	shares, err := s.shares.EventHistory(ctx, p.EventUID, p.CompanyUID)
	if err != nil {
		return nil, shareError(ctx, err)
	}
	return shareList(shares), nil
}

// ListCompanyEventShares counts who a company shared each event with.
func (s *Service) ListCompanyEventShares(ctx context.Context, p *svc.ListCompanyEventSharesPayload) (*svc.CompanyEventShareSummary, error) {
	if _, err := s.companyCodeCaller(ctx, "list-company-event-shares"); err != nil {
		return nil, err
	}
	if s.shares == nil {
		return nil, errNoCompanyCodes()
	}
	counts, err := s.shares.CompanyEventShares(ctx, p.CompanyUID)
	if err != nil {
		return nil, shareError(ctx, err)
	}
	out := &svc.CompanyEventShareSummary{Events: make([]*svc.CompanyEventShareCount, 0, len(counts))}
	for _, c := range counts {
		out.Events = append(out.Events, &svc.CompanyEventShareCount{EventUID: c.EventUID, SharedCount: c.SharedCount})
	}
	return out, nil
}

// ListCompanyCodeShares lists who a company's code was shared with.
func (s *Service) ListCompanyCodeShares(ctx context.Context, p *svc.ListCompanyCodeSharesPayload) (*svc.CompanyCodeShareList, error) {
	return s.shareHistory(ctx, "list-company-code-shares", p.EventUID, p.CompanyUID, p.UID)
}

// ListEventCompanyCodeShares is the same history for staff, who name no
// company.
func (s *Service) ListEventCompanyCodeShares(ctx context.Context, p *svc.ListEventCompanyCodeSharesPayload) (*svc.CompanyCodeShareList, error) {
	return s.shareHistory(ctx, "list-event-company-code-shares", p.EventUID, "", p.UID)
}

func (s *Service) shareHistory(ctx context.Context, method, eventUID, companyUID, uid string) (*svc.CompanyCodeShareList, error) {
	if _, err := s.companyCodeCaller(ctx, method); err != nil {
		return nil, err
	}
	if s.shares == nil {
		return nil, errNoCompanyCodes()
	}
	shares, err := s.shares.History(ctx, eventUID, companyUID, uid)
	if err != nil {
		return nil, shareError(ctx, err)
	}
	return shareList(shares), nil
}

func shareList(shares []*companycodes.Share) *svc.CompanyCodeShareList {
	out := &svc.CompanyCodeShareList{Shares: make([]*svc.CompanyCodeShare, 0, len(shares))}
	for _, share := range shares {
		status := "sent"
		if share.Registered {
			status = "registered"
		}
		out.Shares = append(out.Shares, &svc.CompanyCodeShare{Email: share.Email, SentByName: share.SentByName,
			SentAt: share.SentAt.UTC().Format(time.RFC3339), Status: status})
	}
	return out
}

// ListMyCompanyCodes lists the codes shared with the caller's verified
// addresses: the token's, and the verified ones linked to their account.
func (s *Service) ListMyCompanyCodes(ctx context.Context, _ *svc.ListMyCompanyCodesPayload) (*svc.MyCompanyCodeList, error) {
	principal, err := s.companyCodeCaller(ctx, "list-my-company-codes")
	if err != nil {
		return nil, err
	}
	if s.shares == nil || s.people == nil {
		return nil, errNoCompanyCodes()
	}
	emails, err := s.people.VerifiedEmails(ctx, principal.Principal)
	if err != nil {
		slog.WarnContext(ctx, "verified emails not read", log.ErrKey, err)
		return nil, shareError(ctx, companycodes.ErrUnavailable)
	}
	if principal.EmailVerified && principal.Email != "" && !slices.Contains(emails, principal.Email) {
		emails = append(emails, principal.Email)
	}
	codes, err := s.shares.SharedWith(ctx, emails)
	if err != nil {
		return nil, shareError(ctx, err)
	}
	out := &svc.MyCompanyCodeList{Codes: make([]*svc.MyCompanyCode, 0, len(codes))}
	for _, c := range codes {
		out.Codes = append(out.Codes, &svc.MyCompanyCode{
			EventUID: c.EventUID, EventName: c.EventName, Start: c.Start, End: c.End,
			Discount:  &svc.CompanyCodeDiscount{Method: c.Method, Value: c.Value, Currency: c.Currency},
			ExpiresAt: c.ExpiresOn, CompanyName: c.CompanyName, RegisterURL: c.RegisterURL,
		})
	}
	return out, nil
}

func shareError(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, companycodes.ErrNotShareable):
		return &svc.ConflictError{Code: "code_not_shareable", Message: "This code is no longer active."}
	case errors.Is(err, companycodes.ErrConflict):
		return &svc.ConflictError{Code: "idempotency_conflict", Message: "This request was already made with different details."}
	case errors.Is(err, companycodes.ErrInvalid):
		return &svc.BadRequestError{Code: "invalid_request", Message: "Check the email addresses and message."}
	}
	return companyCodeError(ctx, err)
}
