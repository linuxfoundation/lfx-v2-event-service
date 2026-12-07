// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package container provides dependency injection for the application.
package container

import (
	"context"
	"log/slog"

	"github.com/nats-io/nats.go/jetstream"

	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/auth"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/nats"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/service"
)

// Container holds all application dependencies.
type Container struct {
	Config *config.Config
	Auth   *auth.JWTAuth
	NATS   *nats.Client
	// Cvent, Tickets and Attempts are nil unless native registration is
	// enabled.
	Cvent    cvent.API
	Tickets  *registration.Tickets
	Attempts *attempts.Store
	// Registrar runs the background work: reconciliation and contact checks,
	// on its own Cvent client.
	Registrar *registration.Registrar

	Service svc.Service
}

// NewContainer creates and wires all application dependencies.
func NewContainer(ctx context.Context, cfg *config.Config) (*Container, error) {
	slog.InfoContext(ctx, "initializing dependency container",
		"registration_enabled", cfg.Registrations.Enabled(),
		"cvent", cfg.Cvent,
		"state", cfg.State,
	)

	jwtAuth, err := auth.NewJWTAuth(cfg.JWT)
	if err != nil {
		return nil, err
	}

	var cventClient, backgroundClient cvent.API
	var tickets, backgroundTickets *registration.Tickets
	if cfg.Registrations.Enabled() {
		cventClient, err = newCventClient(cfg.Cvent, cfg.Cvent.RequestsPerSecond)
		if err != nil {
			return nil, err
		}
		tickets = registration.NewTickets(cfg.Registrations, cventClient)
		// Background reads have their own, slower pace, so they cannot
		// crowd out the requests of people registering.
		backgroundClient, err = newCventClient(cfg.Cvent, cfg.Cvent.BackgroundRequestsPerSecond)
		if err != nil {
			return nil, err
		}
		backgroundTickets = registration.NewTickets(cfg.Registrations, backgroundClient)
	}

	natsClient, err := nats.NewClient(ctx, cfg.NATS)
	if err != nil {
		return nil, err
	}

	var attemptStore *attempts.Store
	if cfg.Registrations.Enabled() {
		js, err := jetstream.New(natsClient.Conn())
		if err != nil {
			_ = natsClient.Close()
			return nil, err
		}
		// The bucket is provisioned by the Helm chart; without it no attempt
		// can be recorded, so the service does not start.
		attemptStore, err = attempts.Open(ctx, js, cfg.State.Bucket, cfg.State.Key)
		if err != nil {
			_ = natsClient.Close()
			return nil, err
		}
	}

	// A nil pointer in an interface would look like a configured reader.
	var forms service.Forms
	var registrar service.Registrar
	var background *registration.Registrar
	if tickets != nil {
		forms = tickets
		registrar = registration.NewRegistrar(tickets, cventClient, attemptStore)
		background = registration.NewRegistrar(backgroundTickets, backgroundClient, attemptStore)
	}

	slog.InfoContext(ctx, "dependency container initialized")
	return &Container{
		Config:    cfg,
		Auth:      jwtAuth,
		NATS:      natsClient,
		Cvent:     cventClient,
		Tickets:   tickets,
		Attempts:  attemptStore,
		Registrar: background,
		Service:   service.NewService(jwtAuth, forms, registrar, natsClient.Ready),
	}, nil
}

// Close releases the resources held by the container.
func (c *Container) Close() error {
	return c.NATS.Close()
}

func newCventClient(c config.CventConfig, requestsPerSecond float64) (cvent.API, error) {
	return cvent.New(cvent.Config{
		BaseURL:           c.BaseURL,
		ClientID:          c.ClientID,
		ClientSecret:      c.ClientSecret,
		Timeout:           c.Timeout,
		RequestsPerSecond: requestsPerSecond,
	})
}
