// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// The LFX V2 Event Service.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"
	// The runtime image carries no time zone database, and event time zones
	// decide a discount code's dates and the dates an email shows.
	_ "time/tzdata"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/telemetry"
)

// Build-time variables set via ldflags in the Makefile.
var (
	version   = "dev"
	buildTime = "unknown"
	gitCommit = "unknown"
)

const gracefulShutdownSeconds = 25

func init() {
	log.InitStructureLogConfig()
}

func main() {
	os.Exit(run())
}

// run returns the process exit code so deferred cleanup, notably the
// telemetry flush, completes before main calls os.Exit.
func run() int {
	cfg, err := config.LoadConfig()
	if err != nil {
		slog.With(log.ErrKey, err).Error("invalid configuration")
		return 1
	}

	ctx := context.Background()
	otelConfig := telemetry.OTelConfigFromEnv()
	if otelConfig.ServiceVersion == "" {
		otelConfig.ServiceVersion = version
	}
	otelShutdown, err := telemetry.SetupOTelSDKWithConfig(ctx, otelConfig)
	if err != nil {
		slog.With(log.ErrKey, err).Error("error setting up OpenTelemetry SDK")
		return 1
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), gracefulShutdownSeconds*time.Second)
		defer cancel()
		if shutdownErr := otelShutdown(ctx); shutdownErr != nil {
			slog.With(log.ErrKey, shutdownErr).Error("error shutting down OpenTelemetry SDK")
		}
	}()

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	go func() {
		<-sigChan
		slog.InfoContext(ctx, "received shutdown signal, shutting down gracefully...")
		cancel()
	}()

	slog.InfoContext(ctx, "starting LFX V2 Event Service",
		"version", version,
		"buildTime", buildTime,
		"gitCommit", gitCommit,
		"bind_host", cfg.Host,
		"port", cfg.Port,
	)

	if err := StartServer(ctx, cfg); err != nil {
		slog.ErrorContext(ctx, "server exited with error", log.ErrKey, err)
		return 1
	}
	return 0
}
