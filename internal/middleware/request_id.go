// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package middleware provides HTTP middleware for the service.
package middleware

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/google/uuid"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/constants"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// requestIDKey keys the request ID in a context; an unexported type cannot
// collide with another package's key.
type requestIDKey struct{}

// RequestIDFrom returns the request ID RequestIDMiddleware put in ctx.
func RequestIDFrom(ctx context.Context) (string, bool) {
	id, ok := ctx.Value(requestIDKey{}).(string)
	return id, ok
}

// RequestIDMiddleware puts a request ID, generated here, in the context and
// the response headers. An incoming X-Request-ID is never used: the ID is put
// on every log line, and nothing tells an ID a gateway generated from a value
// a caller sent, such as a token. Traces join upstream ones through the trace
// context instead.
func RequestIDMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requestID := uuid.New().String()

			w.Header().Set(constants.RequestIDHeader, requestID)

			ctx := context.WithValue(r.Context(), requestIDKey{}, requestID)
			ctx = log.AppendCtx(ctx, slog.String(constants.RequestIDHeader, requestID))

			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}
