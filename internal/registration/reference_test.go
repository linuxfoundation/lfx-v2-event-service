// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestReferenceIDKeepsOnlyAllowListedAttribution(t *testing.T) {
	got := ReferenceID(map[string]string{
		"utm_source": "x", "ref": "friend", "gclid": "g1", "email": "a@b.c", "foo": "bar",
	})

	assert.Equal(t, "gclid=g1|ref=friend|utm_source=x", got)
}

func TestReferenceIDStaysWithinCventLimitAndDropsUnsafeCharacters(t *testing.T) {
	got := ReferenceID(map[string]string{
		"utm_source":   strings.Repeat("a", 80),
		"utm_medium":   strings.Repeat("b", 80),
		"utm_campaign": "it's|a=b",
	})

	assert.LessOrEqual(t, len(got), 100)
	assert.Equal(t, "utm_campaign=itsab|utm_medium="+strings.Repeat("b", 60), got,
		"values are cut to 60 characters and a pair that no longer fits is left out")
}

func TestReferenceIDWithoutAttributionMarksLFX(t *testing.T) {
	assert.Equal(t, "lfx", ReferenceID(nil))
	assert.Equal(t, "lfx", ReferenceID(map[string]string{"utm_source": "'\"|"}))
}
