// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package middleware

import "net/http"

// MaxRequestBodyBytes bounds a request body. Real registration forms are far
// smaller; the schema's own limits are checked only after decoding.
const MaxRequestBodyBytes = 1 << 20

// BodyLimitMiddleware stops reading a request body after limit bytes, before
// it is decoded, so an oversized body cannot exhaust memory. Decoding then
// fails as a malformed request.
func BodyLimitMiddleware(limit int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Body != nil {
				r.Body = http.MaxBytesReader(w, r.Body, limit)
			}
			next.ServeHTTP(w, r)
		})
	}
}
