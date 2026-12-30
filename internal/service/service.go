// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package service provides the service implementations.
package service

import (
	"context"
	"time"

	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/auth"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
)

// ReadinessCheck reports whether a dependency needed to accept requests is
// available.
type ReadinessCheck func() bool

// Authenticator validates the caller's token.
type Authenticator interface {
	ParsePrincipal(ctx context.Context, token string) (auth.Principal, error)
}

// Forms reads registration forms. It is nil while native registration is off.
type Forms interface {
	Form(ctx context.Context, eventUID string) (*registration.Form, error)
	FallbackURL(eventUID string) (string, bool)
}

// Service implements the generated service interface.
type Service struct {
	// ready reports whether the service can accept inbound requests. It is a
	// field (rather than a hardcoded return) so readiness can be exercised in
	// tests.
	ready bool
	// checks are the dependency checks that must all pass for readiness.
	checks    []ReadinessCheck
	auth      Authenticator
	forms     Forms
	registrar Registrar
	// prefiller reads the person's contact details for the form; nil sends
	// the form without them.
	prefiller Prefiller
	// prefillWait bounds how long a ready form waits for the prefill.
	prefillWait time.Duration
	// registrations reads a person's accepted Cvent registration; nil
	// answers not found.
	registrations Registrations
	// madeHere finds which of those registrations were made here, to give
	// their UID; nil gives none.
	madeHere MadeHere
	// discounts checks discount codes; nil turns them off.
	discounts DiscountChecker
	// discountChecks bounds how often one principal can try codes, which are
	// guessable.
	discountChecks *principalLimiter
	// companyCodes issues and reads company codes; nil turns them off.
	companyCodes CompanyCodes
	// codeIssues bounds how often one principal can issue a code.
	codeIssues *principalLimiter
	// shares shares company codes; nil while codes are off. people reads
	// names and verified addresses, and redemptions marks shares registered.
	shares      CompanyCodeSharing
	people      People
	redemptions Redemptions
	// codeShares bounds how often one company can share.
	codeShares *principalLimiter
	// canceller cancels registrations; nil turns cancellation off.
	canceller Canceller
	// editor edits registrations' answers; nil turns editing off.
	editor Editor
	// webhooks receives Cvent webhook messages; nil turns the webhook
	// endpoints off.
	webhooks Webhooks
	// events reads the events' registration configuration for
	// GetEventSettings; nil answers not found.
	events EventConfig
	// resolver finds the event served for a Cvent event, link code or
	// configured key; nil answers not found.
	resolver EventResolver
	// details reads events' cached details; nil gives none.
	details EventDetails
	// directory finds the account of an email, to register someone else; nil
	// turns that off.
	directory Directory
	// registrars says who may register others; nil allows no one.
	registrars Registrars
	// onBehalf bounds how often one principal can register someone else,
	// which tells them whether an email has an account.
	onBehalf *principalLimiter
	// audience says who may register for a restricted event; nil admits
	// everyone.
	audience Audience
	// publicEvents is the public content of open events; nil serves none.
	publicEvents PublicEvents
	// formReads bounds how often one principal can make the service read Cvent.
	formReads *principalLimiter
	// submissions bounds how often one principal can submit a new registration.
	submissions *principalLimiter
}

// Ensure Service satisfies the generated service interfaces.
var (
	_ svc.Service = (*Service)(nil)
	_ svc.Auther  = (*Service)(nil)
)

// NewService constructs a Service that is ready once every check passes.
// forms and registrar are nil while native registration is off.
func NewService(authn Authenticator, forms Forms, registrar Registrar, checks ...ReadinessCheck) *Service {
	return &Service{
		ready:       true,
		checks:      checks,
		auth:        authn,
		forms:       forms,
		prefillWait: defaultPrefillWait,
		registrar:   registrar,
		formReads:   newPrincipalLimiter(formReadInterval, formReadBurst),
		submissions: newPrincipalLimiter(submissionInterval, submissionBurst),
		onBehalf:    newPrincipalLimiter(submissionInterval, onBehalfBurst),

		discountChecks: newPrincipalLimiter(discountCheckInterval, discountCheckBurst),
		codeIssues:     newPrincipalLimiter(companyCodeInterval, companyCodeBurst),
		codeShares:     newPrincipalLimiter(codeShareInterval, codeShareBurst),
	}
}

// ServiceReady reports whether the service is able to accept inbound requests.
func (s *Service) ServiceReady() bool {
	if !s.ready {
		return false
	}
	for _, check := range s.checks {
		if !check() {
			return false
		}
	}
	return true
}

// Readyz implements the readiness probe.
func (s *Service) Readyz(_ context.Context) ([]byte, error) {
	if !s.ServiceReady() {
		return nil, &svc.ServiceUnavailableError{
			Code:    "503",
			Message: "The service is unavailable.",
		}
	}
	return []byte("OK\n"), nil
}

// Livez implements the liveness probe.
func (s *Service) Livez(_ context.Context) ([]byte, error) {
	// This always returns OK as long as the service is still running. As this
	// endpoint is used as a Kubernetes liveness check, the service must
	// self-detect non-recoverable errors and self-terminate.
	return []byte("OK\n"), nil
}
