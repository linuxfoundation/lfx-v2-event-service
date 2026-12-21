// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"log/slog"
	"time"

	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/auth"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
)

// Codes are guessable, so each principal gets a small burst of checks and a
// slow refill. The limit is per replica.
const (
	discountCheckBurst    = 5
	discountCheckInterval = 12 * time.Second
)

// DiscountChecker checks discount codes against tickets. It is nil while
// discount codes are off.
type DiscountChecker interface {
	CheckDiscount(ctx context.Context, eventUID, registrationTypeID, admissionItemID, code string) (*registration.DiscountCheck, error)
}

// WithDiscounts turns on POST /events/{event_uid}/registration-discount-check
// (lfx-self-serve#6555).
func (s *Service) WithDiscounts(c DiscountChecker) *Service {
	s.discounts = c
	return s
}

// CheckRegistrationDiscount says whether a code applies to a ticket and the
// price before and after it. It writes nothing, and never logs the code.
func (s *Service) CheckRegistrationDiscount(ctx context.Context, p *svc.CheckRegistrationDiscountPayload) (*svc.DiscountCheckResult, error) {
	principal, ok := auth.PrincipalFrom(ctx)
	if !ok {
		return nil, errUnauthorized()
	}
	if principal.Impersonated {
		return nil, errImpersonated(ctx, "check-registration-discount")
	}
	if s.discounts == nil || s.registrar == nil {
		return nil, errNotFound()
	}
	if allowed, retryAfter := s.discountChecks.allow(principal.Principal); !allowed {
		slog.InfoContext(ctx, "discount check rate limited", "event_uid", p.EventUID)
		return nil, &svc.RateLimitedError{
			Code:       "rate_limited",
			Message:    "Too many requests. Try again later.",
			RetryAfter: retryAfter,
		}
	}
	if !s.admitted(ctx, p.EventUID, principal.Principal) {
		return nil, refusedSubmission()
	}
	check, err := s.discounts.CheckDiscount(ctx, p.EventUID, p.RegistrationTypeID, p.AdmissionItemID, p.DiscountCode)
	if err != nil {
		return nil, s.createError(ctx, p.EventUID, err)
	}
	return discountResult(check), nil
}

func discountResult(c *registration.DiscountCheck) *svc.DiscountCheckResult {
	res := &svc.DiscountCheckResult{
		Valid:       c.Valid,
		PriceBefore: &svc.TicketFee{AmountMinor: c.PriceBeforeMinor, Currency: c.Currency},
		PriceAfter:  &svc.TicketFee{AmountMinor: c.PriceAfterMinor, Currency: c.Currency},
		Route:       "cvent",
	}
	if c.Reason != "" {
		reason := string(c.Reason)
		res.Reason = &reason
	}
	if c.Native {
		res.Route = "native"
		return res
	}
	res.FallbackURL = optional(c.FallbackURL)
	if c.Valid {
		res.FallbackCode = optional(c.Code)
	}
	return res
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
