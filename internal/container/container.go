// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package container provides dependency injection for the application.
package container

import (
	"context"
	"errors"
	"log/slog"

	"github.com/nats-io/nats.go/jetstream"

	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/auth"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/nats"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/profile"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/service"
)

// Container holds all application dependencies.
type Container struct {
	Config *config.Config
	Auth   *auth.JWTAuth
	NATS   *nats.Client
	// Cvent and Tickets are nil unless native registration is enabled.
	// Attempts is also set while it is off but Cvent and the state are
	// configured, for reconciliation.
	Cvent    cvent.API
	Tickets  *registration.Tickets
	Attempts *attempts.Store
	// Registrar runs the background work: reconciliation and contact checks,
	// on its own Cvent client. It is set while native registration is on, and
	// while it is off but Cvent and the state are configured.
	Registrar *registration.Registrar

	Service svc.Service

	// quotaGate follows the shared Cvent quota pause until Close.
	quotaGate *attempts.QuotaGate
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

	enabled := cfg.Registrations.Enabled()
	// Attempts already recorded are reconciled while native registration is
	// switched off, as long as Cvent and the state are configured.
	recovery := enabled || cfg.RecoveryConfigured()

	natsClient, err := nats.NewClient(ctx, cfg.NATS)
	if err != nil {
		return nil, err
	}

	var attemptStore *attempts.Store
	if recovery {
		attemptStore, err = openAttempts(ctx, natsClient, cfg.State)
		if recovery, err = stateOpened(err, enabled); err != nil {
			_ = natsClient.Close()
			return nil, err
		}
		if !recovery {
			slog.InfoContext(ctx, "no registration state bucket; nothing to reconcile")
		}
	}

	// Every client of every replica stops calling Cvent once its daily
	// quota is exhausted: the pause is shared through the state bucket.
	var gate cvent.QuotaGate = &cvent.LocalQuotaGate{}
	var sharedGate *attempts.QuotaGate
	if attemptStore != nil {
		if sharedGate, err = attemptStore.QuotaGate(ctx); err != nil {
			_ = natsClient.Close()
			return nil, err
		}
		gate = sharedGate
	}
	fail := func(err error) (*Container, error) {
		if sharedGate != nil {
			sharedGate.Stop()
		}
		_ = natsClient.Close()
		return nil, err
	}

	var cventClient, backgroundClient cvent.API
	var tickets, backgroundTickets *registration.Tickets
	if enabled {
		cventClient, err = newCventClient(cfg.Cvent, cfg.Cvent.RequestsPerSecond, gate)
		if err != nil {
			return fail(err)
		}
		tickets = registration.NewTickets(cfg.Registrations, cventClient)
	}
	if recovery {
		// Background reads have their own, slower pace, so they cannot
		// crowd out the requests of people registering.
		backgroundClient, err = newCventClient(cfg.Cvent, cfg.Cvent.BackgroundRequestsPerSecond, gate)
		if err != nil {
			return fail(err)
		}
		backgroundTickets = registration.NewTickets(cfg.Registrations, backgroundClient)
	}

	// A nil pointer in an interface would look like a configured reader.
	var forms service.Forms
	var registrar service.Registrar
	var background *registration.Registrar
	if enabled {
		forms = tickets
		registrar = registration.NewRegistrar(tickets, cventClient, attemptStore,
			registration.WithProfiles(profile.NewReader(natsClient.Conn())))
	}
	if recovery {
		background = registration.NewRegistrar(backgroundTickets, backgroundClient, attemptStore,
			registration.WithQuotaGate(gate))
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
		quotaGate: sharedGate,
	}, nil
}

// Close releases the resources held by the container.
func (c *Container) Close() error {
	if c.quotaGate != nil {
		c.quotaGate.Stop()
	}
	return c.NATS.Close()
}

func newCventClient(c config.CventConfig, requestsPerSecond float64, gate cvent.QuotaGate) (cvent.API, error) {
	return cvent.New(cvent.Config{
		BaseURL:           c.BaseURL,
		ClientID:          c.ClientID,
		ClientSecret:      c.ClientSecret,
		Timeout:           c.Timeout,
		RequestsPerSecond: requestsPerSecond,
		QuotaGate:         gate,
	})
}

// stateOpened decides what a failure to open the state bucket means: whether
// reconciliation can run, or an error that stops startup. A bucket that does
// not exist while registration is off means it was never on, so nothing was
// recorded. The Helm chart provisions the bucket while registration is on and
// keeps it after, so any other failure may be passing: the service does not
// start and is restarted, rather than running without recording or
// reconciling attempts.
func stateOpened(err error, enabled bool) (bool, error) {
	switch {
	case err == nil:
		return true, nil
	case !enabled && errors.Is(err, jetstream.ErrBucketNotFound):
		return false, nil
	}
	return false, err
}

func openAttempts(ctx context.Context, natsClient *nats.Client, state config.StateConfig) (*attempts.Store, error) {
	js, err := jetstream.New(natsClient.Conn())
	if err != nil {
		return nil, err
	}
	return attempts.Open(ctx, js, state.Bucket, state.Key)
}
