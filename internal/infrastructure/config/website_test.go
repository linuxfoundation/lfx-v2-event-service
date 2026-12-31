// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package config

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/linuxfoundation/lfx-v2-event-service/pkg/constants"
)

func TestWebsiteEventsURL(t *testing.T) {
	for name, tc := range map[string]struct {
		value string
		set   bool
		want  string
	}{
		"unset":     {"", false, constants.DefaultWebsiteEventsURL},
		"empty":     {"", true, ""},
		"elsewhere": {" https://example.org/events ", true, "https://example.org/events"},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, websiteEventsURL(func(string) (string, bool) { return tc.value, tc.set }))
		})
	}
}
