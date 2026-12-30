// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/auth"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
)

func TestAnEventNotResolvedSaysWhy(t *testing.T) {
	logs := captureLogs(t)

	h := resolveHandler(t, failingResolver{err: registration.ErrEventNotServed})
	for lookup, value := range map[string]string{
		"slug": "asked-for-slug", "cvent_event_id": "6b0e14bf-42c2-4621-a35c-9d0b3eeb8042", "link_code": "5czt8h",
	} {
		logs.Reset()
		code, _ := resolve(t, h, url.Values{lookup: {value}}, "good")

		assert.Equal(t, http.StatusNotFound, code, lookup)
		assert.Contains(t, logs.String(), "no served event matches", lookup)
		assert.Contains(t, logs.String(), "lookup="+lookup+"\n")
		assert.NotContains(t, logs.String(), value)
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
