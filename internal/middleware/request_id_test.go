// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/stretchr/testify/assert"
)

func TestRequestIDIsKeptOrGenerated(t *testing.T) {
	for name, incoming := range map[string]string{
		"uuid kept": "6f1c2a1e-7d3b-4c5a-9e8f-0a1b2c3d4e5f", "hex kept": "4bf92f3577b34da6a3ce929d0e0e4736", "generated": "",
	} {
		t.Run(name, func(t *testing.T) {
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

			assert.NotEmpty(t, seen)
			assert.Equal(t, seen, rec.Header().Get("X-Request-ID"), "the handler sees the ID the response carries")
			if incoming != "" {
				assert.Equal(t, incoming, seen)
			}
		})
	}
}

func TestARequestIDThatCouldCarryPersonalDataIsReplaced(t *testing.T) {
	for _, incoming := range []string{"jane.doe@example.com", "Jane Doe", "req-123", "abc", "Bearer eyJhbGciOi",
		"4bf92f3577b34da6a3ce929d0e0e47364bf92f3577b34da6a3ce929d0e0e47364", "6f1c2a1e-7d3b-4c5a-9e8f-0a1b2c3d4e5z"} {
		var seen string
		h := RequestIDMiddleware()(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			seen, _ = RequestIDFrom(r.Context())
		}))
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-Request-ID", incoming)

		h.ServeHTTP(httptest.NewRecorder(), req)

		_, err := uuid.Parse(seen)
		assert.NoError(t, err, "%q is replaced by a generated ID", incoming)
		assert.NotEqual(t, incoming, seen)
	}
}
