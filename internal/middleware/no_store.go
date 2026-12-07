// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package middleware

import "net/http"

// NoStoreMiddleware forbids caching every response. None is meant to be
// reused: forms are read live, and registration responses are personal; a
// status can carry the check-in confirmation number and change at any time.
func NoStoreMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			next.ServeHTTP(w, r)
		})
	}
}
