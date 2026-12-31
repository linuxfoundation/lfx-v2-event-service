// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package main wires up the HTTP server.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"syscall"
	"time"

	svcsvr "github.com/linuxfoundation/lfx-v2-event-service/gen/http/lfx_v2_event_service/server"
	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/container"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/middleware"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/constants"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"goa.design/clue/debug"
	goahttp "goa.design/goa/v3/http"
)

// StartServer initializes and starts the HTTP server.
func StartServer(ctx context.Context, cfg *config.Config) error {
	cont, err := container.NewContainer(ctx, cfg)
	if err != nil {
		return err
	}
	stopBackground := startBackground(ctx, cont)
	defer stopBackground()

	endpoints := svc.NewEndpoints(cont.Service)
	if cfg.Debug {
		endpoints.Use(debug.LogPayloads(debug.WithFormat(redactedPayload)))
	}

	return handleHTTPServer(ctx, cfg, endpoints, cont, stopBackground)
}

// startBackground runs reconciliation, contact checks, the Cvent webhook work,
// index publishing, company code counts and publishing, confirmation emails and the event map's and event list's reads until the returned stop is called. Stop cancels them
// and waits, bounded by the shutdown timeout, so no pass outlives the
// dependencies it uses; it may be called more than once.
func startBackground(ctx context.Context, cont *container.Container) func() {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	if cont.Registrar != nil {
		wg.Add(2)
		go func() { defer wg.Done(); cont.Registrar.RunContactChecks(ctx, registration.ContactCheckInterval) }()
		go func() { defer wg.Done(); cont.Registrar.RunReconciliation(ctx) }()
	}
	if cont.WebhookWorker != nil {
		wg.Add(1)
		go func() { defer wg.Done(); cont.WebhookWorker.Run(ctx) }()
	}
	if cont.IndexPublisher != nil {
		wg.Add(1)
		go func() { defer wg.Done(); cont.IndexPublisher.Run(ctx) }()
	}
	if cont.CompanyCodes != nil {
		wg.Add(1)
		go func() { defer wg.Done(); cont.CompanyCodes.Run(ctx) }()
	}
	if cont.CodePublisher != nil {
		wg.Add(1)
		go func() { defer wg.Done(); cont.CodePublisher.Run(ctx) }()
	}
	if cont.EmailSender != nil {
		wg.Add(1)
		go func() { defer wg.Done(); cont.EmailSender.Run(ctx) }()
	}
	if cont.Resolver != nil {
		wg.Add(1)
		go func() { defer wg.Done(); cont.Resolver.RunDetails(ctx) }()
		wg.Add(1)
		go func() { defer wg.Done(); cont.Resolver.RunPublic(ctx) }()
		wg.Add(1)
		go func() { defer wg.Done(); cont.Resolver.RunPages(ctx) }()
		wg.Add(1)
		go func() { defer wg.Done(); cont.Resolver.RunWebsite(ctx) }()
	}
	if cont.Resolver != nil && cont.ReadEventList {
		wg.Add(1)
		go func() { defer wg.Done(); cont.Resolver.RunEventList(ctx) }()
	}
	if cont.EventMap != nil {
		wg.Add(1)
		go func() { defer wg.Done(); cont.EventMap.Run(ctx) }()
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			done := make(chan struct{})
			go func() { wg.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(constants.DefaultShutdownTimeout):
				slog.WarnContext(ctx, "background work did not stop in time")
			}
		})
	}
}

func handleHTTPServer(ctx context.Context, cfg *config.Config, endpoints *svc.Endpoints, cont *container.Container,
	stopBackground func()) error {
	srv := &http.Server{
		Addr:              cfg.ServerAddress(),
		Handler:           newHandler(cfg, endpoints),
		ReadHeaderTimeout: constants.DefaultReadHeaderTimeout,
		WriteTimeout:      constants.DefaultWriteTimeout,
		IdleTimeout:       constants.DefaultIdleTimeout,
	}

	return runServerWithContext(ctx, srv, cont, stopBackground)
}

// newHandler builds the service's HTTP handler stack: the Goa routes with
// their encoders and error formatting, then the body limit, no-store, request
// ID and OpenTelemetry middleware.
func newHandler(cfg *config.Config, endpoints *svc.Endpoints) http.Handler {
	mux := goahttp.NewMuxer()
	if cfg.Debug {
		debug.MountPprofHandlers(debug.Adapt(mux))
		debug.MountDebugLogEnabler(debug.Adapt(mux))
	}

	eh := errorHandler()
	server := svcsvr.New(
		endpoints,
		mux,
		goahttp.RequestDecoder,
		service.ResponseEncoder,
		eh,
		service.ErrorFormatter,
	)
	server.ResolveEvent = service.StrictResolveQuery(server.ResolveEvent)
	server.GetPublicEvent = service.PublicCache(server.GetPublicEvent)
	svcsvr.Mount(mux, server)

	var handler http.Handler = mux
	handler = middleware.BodyLimitMiddleware(middleware.MaxRequestBodyBytes)(handler)
	handler = middleware.NoStoreMiddleware()(handler)
	handler = middleware.RequestIDMiddleware()(handler)
	if cfg.Debug {
		handler = debug.HTTP()(handler)
	}
	// A fixed server name: otherwise the caller's Host header becomes
	// server.address in spans and metric attributes.
	return otelhttp.NewHandler(handler, "lfx-v2-event-service",
		otelhttp.WithServerName(net.JoinHostPort("lfx-v2-event-service", cfg.Port)))
}

// errorHandler logs a response that could not be encoded or written. Only
// the kind of failure is logged, never the error's text: a write error names
// the client's address and port.
func errorHandler() func(context.Context, http.ResponseWriter, error) {
	return func(ctx context.Context, _ http.ResponseWriter, err error) {
		kind := responseFailure(err)
		if kind == failureClientGone || kind == failureCanceled {
			slog.WarnContext(ctx, "HTTP response not delivered", "failure", kind)
			return
		}
		slog.ErrorContext(ctx, "HTTP response could not be encoded", "failure", kind, "error_type", fmt.Sprintf("%T", err))
	}
}

// Kinds of response failure, as logged.
const (
	failureClientGone = "client_disconnected"
	failureCanceled   = "canceled"
	failureEncoding   = "encoding_failed"
)

// responseFailure classifies why a response failed, without its text.
func responseFailure(err error) string {
	var opErr *net.OpError
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return failureCanceled
	case errors.As(err, &opErr), errors.Is(err, syscall.EPIPE), errors.Is(err, syscall.ECONNRESET),
		errors.Is(err, http.ErrHandlerTimeout), errors.Is(err, io.ErrShortWrite):
		return failureClientGone
	}
	return failureEncoding
}

func runServerWithContext(ctx context.Context, srv *http.Server, cont *container.Container, stopBackground func()) error {
	serverErr := make(chan error, 1)

	go func() {
		slog.InfoContext(ctx, "LFX V2 Event Service listening", "addr", srv.Addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			serverErr <- err
		}
	}()

	var runErr error
	select {
	case err := <-serverErr:
		stopBackground()
		return err
	case <-ctx.Done():
		slog.InfoContext(ctx, "shutdown initiated")
	case <-cont.NATS.Lost():
		// Exit so Kubernetes restarts the pod: the connection cannot recover,
		// and liveness does not depend on NATS.
		runErr = errors.New("NATS connection closed permanently")
		slog.ErrorContext(ctx, "shutting down", log.ErrKey, runErr)
	}

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), constants.DefaultShutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			slog.ErrorContext(ctx, "HTTP server shutdown error", log.ErrKey, err)
		}
	}()

	go func() {
		defer wg.Done()
		// Background work uses NATS: stop it before closing the connection.
		stopBackground()
		if err := cont.Close(); err != nil {
			slog.ErrorContext(ctx, "container close error", log.ErrKey, err)
		}
	}()

	wg.Wait()
	return runErr
}
