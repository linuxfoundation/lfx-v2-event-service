// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package middleware provides HTTP middleware for the service.
package middleware

import (
	"context"
	"log/slog"
	"net/http"
	"strings"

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

// RequestIDMiddleware injects a request ID into the context and response headers.
// It keeps an incoming X-Request-ID only when it is a UUID or a hex string, as
// gateways and tracers generate them, and otherwise generates a new UUID: the
// ID is put on every log line, so a caller cannot put anything else there.
func RequestIDMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requestID := r.Header.Get(constants.RequestIDHeader)
			if !generatedID(requestID) {
				requestID = uuid.New().String()
			}

			w.Header().Set(constants.RequestIDHeader, requestID)

			ctx := context.WithValue(r.Context(), requestIDKey{}, requestID)
			ctx = log.AppendCtx(ctx, slog.String(constants.RequestIDHeader, requestID))

			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// generatedID reports whether id is a UUID or a hex string of 16 to 64
// characters: a generated ID, which cannot carry a name, an email or a token
// the caller put there.
func generatedID(id string) bool {
	if len(id) == 36 {
		_, err := uuid.Parse(id)
		return err == nil
	}
	if len(id) < 16 || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
			return false
		}
	}
	return true
}
