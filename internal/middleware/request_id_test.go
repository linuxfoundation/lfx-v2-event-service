// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An incoming ID is never used: none tells a gateway's ID from a value a
// caller sent, such as a hex API token.
func TestTheRequestIDIsAlwaysGeneratedHere(t *testing.T) {
	for _, incoming := range []string{"", "jane.doe@example.com", "req-123",
		"6f1c2a1e-7d3b-4c5a-9e8f-0a1b2c3d4e5f",
		"4bf92f3577b34da6a3ce929d0e0e47364bf92f3577b34da6a3ce929d0e0e4736"} {
		var seen string
		h := RequestIDMiddleware()(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			seen, _ = RequestIDFrom(r.Context())
		}))
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		if incoming != "" {
			req.Header.Set("X-Request-ID", incoming)
		}
		rec := httptest.NewRecorder()

		h.ServeHTTP(rec, req)

		require.NoError(t, uuid.Validate(seen), "%q", incoming)
		assert.NotEqual(t, incoming, seen)
		assert.Equal(t, seen, rec.Header().Get("X-Request-ID"), "the handler sees the ID the response carries")
	}
}
