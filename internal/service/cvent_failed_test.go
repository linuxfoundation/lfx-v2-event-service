// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
)

// TestRefusedCredentialsAreLoggedForAnOperator covers every endpoint that
// answers a failed Cvent call: a refusal of the service's own credentials is
// an ERROR, any other failure a WARN, and the response is the same.
func TestRefusedCredentialsAreLoggedForAnOperator(t *testing.T) {
	endpoints := map[string]func(t *testing.T, cause error) int{
		"form": func(t *testing.T, cause error) int {
			rec, _ := get(t, handler(&fakeForms{err: &registration.UpstreamError{Err: cause}}), "good")
			return rec.Code
		},
		"create": func(t *testing.T, cause error) int {
			rec, _ := post(t, createHandler(&fakeRegistrar{err: &registration.UpstreamError{Err: cause}}), "good", "key-1", createBody)
			return rec.Code
		},
		"registration read": func(t *testing.T, cause error) int {
			rec, _ := getRegistration(t, readHandler(&fakeRegistrations{err: &registration.UpstreamError{Err: cause}}), "good")
			return rec.Code
		},
		"resolve": func(t *testing.T, cause error) int {
			code, _ := resolve(t, resolveHandler(t, realResolver(t, &linkCodes{err: cause})), url.Values{"link_code": {"5czt8h"}}, "good")
			return code
		},
		"edit": func(t *testing.T, cause error) int {
			e := &fakeEditor{}
			e.err = cause
			rec, _ := putEdit(t, editHandler(e, true), "good", editBody)
			return rec.Code
		},
		"cancel": func(t *testing.T, cause error) int {
			c := &fakeCanceller{}
			c.err = cause
			rec, _ := deleteRegistration(t, cancelHandler(c, true), "good", statusUID)
			return rec.Code
		},
	}
	causes := map[string]struct {
		err   error
		level string
	}{
		"credentials refused": {&cvent.Error{Reason: cvent.ReasonForbidden, Status: 403}, "level=ERROR"},
		"item refused":        {&cvent.Error{Reason: cvent.ReasonItemRejected, Status: 401}, "level=ERROR"},
		"cvent down":          {&cvent.Error{Reason: cvent.ReasonServerError, Status: 502}, "level=WARN"},
	}
	for endpoint, call := range endpoints {
		for name, tc := range causes {
			t.Run(endpoint+"/"+name, func(t *testing.T) {
				var logs bytes.Buffer
				previous := slog.Default()
				slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
				t.Cleanup(func() { slog.SetDefault(previous) })

				assert.Equal(t, http.StatusServiceUnavailable, call(t, tc.err))
				assert.Contains(t, logs.String(), tc.level+" msg=")
				if tc.level == "level=ERROR" {
					assert.Contains(t, logs.String(), "error_code="+registration.CodeCventAccessDenied)
				} else {
					assert.NotContains(t, logs.String(), "level=ERROR")
				}
			})
		}
	}
}
