// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"io"

	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/webhook"
)

// Webhooks authenticates and receives Cvent webhook messages.
type Webhooks interface {
	Authorized(ctx context.Context, header string) bool
	Receive(ctx context.Context, route string, body io.Reader) error
}

// WithWebhooks enables the Cvent webhook endpoints; without it they answer
// not found.
func (s *Service) WithWebhooks(w Webhooks) *Service {
	s.webhooks = w
	return s
}

// ValidateCventWebhook answers Cvent's check of the webhook endpoint.
func (s *Service) ValidateCventWebhook(ctx context.Context, p *svc.ValidateCventWebhookPayload) error {
	return s.authorizeWebhook(ctx, p.Token)
}

// ReceiveCventWebhook hands off a Cvent webhook message posted to the
// configured URL, answering only once its items are durably queued.
func (s *Service) ReceiveCventWebhook(ctx context.Context, p *svc.ReceiveCventWebhookPayload, body io.ReadCloser) error {
	return s.receiveCventWebhook(ctx, p.Token, "", body)
}

// ReceiveCventWebhookRouted hands off a Cvent webhook message posted with
// its type and ID appended to the configured URL.
func (s *Service) ReceiveCventWebhookRouted(ctx context.Context, p *svc.ReceiveCventWebhookRoutedPayload, body io.ReadCloser) error {
	route := ""
	if p.Route != nil {
		route = *p.Route
	}
	return s.receiveCventWebhook(ctx, p.Token, route, body)
}

func (s *Service) receiveCventWebhook(ctx context.Context, token *string, route string, body io.Reader) error {
	if err := s.authorizeWebhook(ctx, token); err != nil {
		return err
	}
	err := s.webhooks.Receive(ctx, route, body)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, webhook.ErrTooLarge):
		return &svc.PayloadTooLargeError{Code: "payload_too_large", Message: "The request body is too large."}
	case errors.Is(err, webhook.ErrMissingIdentifier):
		return &svc.UnprocessableError{Code: "missing_identifier",
			Message: "A registration message has no valid attendee or event ID."}
	case errors.Is(err, webhook.ErrMalformed):
		return &svc.BadRequestError{Code: "invalid_request", Message: "The body is not a Cvent webhook message."}
	default:
		return &svc.UpstreamUnavailableError{Code: "upstream_unavailable",
			Message: "The message could not be queued."}
	}
}

func (s *Service) authorizeWebhook(ctx context.Context, token *string) error {
	if s.webhooks == nil {
		return &svc.NotFoundError{Code: "not_found", Message: "Webhooks are not enabled."}
	}
	header := ""
	if token != nil {
		header = *token
	}
	if !s.webhooks.Authorized(ctx, header) {
		return &svc.UnauthorizedError{Code: "unauthorized", Message: "Authentication is required."}
	}
	return nil
}
