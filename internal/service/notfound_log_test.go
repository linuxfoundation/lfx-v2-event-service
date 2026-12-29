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

	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
)

func TestAnEventNotResolvedSaysWhy(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	h := resolveHandler(t, failingResolver{err: registration.ErrEventNotServed})
	code, _ := resolve(t, h, url.Values{"slug": {"asked-for-slug"}}, "good")

	assert.Equal(t, http.StatusNotFound, code)
	assert.Contains(t, logs.String(), "no served event matches")
	assert.Contains(t, logs.String(), `"lookup":"slug"`)
	assert.NotContains(t, logs.String(), "asked-for-slug")
}
