// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package container provides dependency injection for the application.
package container

import (
	"context"
	"log/slog"

	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/auth"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/nats"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/service"
)

// Container holds all application dependencies.
type Container struct {
	Config *config.Config
	Auth   *auth.JWTAuth
	NATS   *nats.Client

	Service svc.Service
}

// NewContainer creates and wires all application dependencies.
func NewContainer(ctx context.Context, cfg *config.Config) (*Container, error) {
	slog.InfoContext(ctx, "initializing dependency container",
		"registration_enabled", cfg.Registrations.Enabled(),
		"cvent", cfg.Cvent,
	)

	jwtAuth, err := auth.NewJWTAuth(cfg.JWT)
	if err != nil {
		return nil, err
	}

	natsClient, err := nats.NewClient(ctx, cfg.NATS)
	if err != nil {
		return nil, err
	}

	slog.InfoContext(ctx, "dependency container initialized")
	return &Container{
		Config:  cfg,
		Auth:    jwtAuth,
		NATS:    natsClient,
		Service: service.NewService(natsClient.Ready),
	}, nil
}

// Close releases the resources held by the container.
func (c *Container) Close() error {
	return c.NATS.Close()
}
