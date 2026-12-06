// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package service provides the service implementations.
package service

import (
	"context"

	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
)

// ReadinessCheck reports whether a dependency needed to accept requests is
// available.
type ReadinessCheck func() bool

// Service implements the generated service interface.
type Service struct {
	// ready reports whether the service can accept inbound requests. It is a
	// field (rather than a hardcoded return) so readiness can be exercised in
	// tests.
	ready bool
	// checks are the dependency checks that must all pass for readiness.
	checks []ReadinessCheck
}

// Ensure Service satisfies the generated service interface.
var _ svc.Service = (*Service)(nil)

// NewService constructs a Service that is ready once every check passes.
func NewService(checks ...ReadinessCheck) *Service {
	return &Service{ready: true, checks: checks}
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
