// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/auth"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
)

func TestAnEventNotResolvedSaysWhy(t *testing.T) {
	logs := captureLogs(t)

	cases := []struct {
		name     string
		resolver EventResolver
		reason   string
		level    string
	}{
		{"no match", failingResolver{err: registration.ErrEventNotServed}, "no served event matches", "DEBUG"},
		{"in Cvent only", failingResolver{err: &registration.InCventError{CventEventID: "6b0e14bf-42c2-4621-a35c-9d0b3eeb8042"}},
			"the event is in Cvent but not served here", "DEBUG"},
		{"ambiguous", failingResolver{err: registration.ErrEventAmbiguous}, "several events have the key", "INFO"},
		{"no resolver", nil, "events are not resolved here", "INFO"},
		{"cvent read failed", failingResolver{err: &registration.UpstreamError{Err: context.DeadlineExceeded}},
			"event not resolved: cvent read failed", "WARN"},
	}
	for _, c := range cases {
		h := resolveHandler(t, c.resolver)
		for lookup, value := range map[string]string{
			"slug": "asked-for-slug", "cvent_event_id": "6b0e14bf-42c2-4621-a35c-9d0b3eeb8042", "link_code": "5czt8h",
		} {
			logs.Reset()
			resolve(t, h, url.Values{lookup: {value}}, "good")

			assert.Contains(t, logs.String(), "level="+c.level+" ", c.name)
			assert.Contains(t, logs.String(), c.reason, c.name)
			if c.level != "WARN" {
				assert.Contains(t, logs.String(), "lookup="+lookup+"\n", c.name)
			}
			assert.NotContains(t, logs.String(), value, c.name)
		}
	}
}

func TestCompanyCodesOffSaysWhy(t *testing.T) {
	logs := captureLogs(t)

	ctx := auth.WithPrincipal(context.Background(), auth.Principal{Principal: "issuer"})
	_, err := NewService(fakeAuth{}, nil, nil).companyCodeCaller(ctx, "list-company-codes")

	assert.Error(t, err)
	assert.Contains(t, logs.String(), "company codes are off")
	assert.NotContains(t, logs.String(), "issuer")
}
