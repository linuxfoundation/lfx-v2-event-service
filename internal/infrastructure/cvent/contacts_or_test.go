// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package cvent

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestContactsAreListedByEmailOrSourceIDInOneRequest(t *testing.T) {
	c, fake, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{
			map[string]any{"id": contactID, "email": "Jane@Example.org", "sourceId": "someone"},
			map[string]any{"id": "by-lfid", "email": "old@example.org", "sourceId": "jdoe"},
			map[string]any{"id": "by-email-only", "email": "jane@example.org"},
			map[string]any{"id": "neither", "email": "other@example.org", "sourceId": "JDoe"},
			map[string]any{"id": "deleted", "email": "jane@example.org", "sourceId": "jdoe", "deleted": true},
		}})
	})

	contacts, err := c.ListContactsByEmailOrSourceID(context.Background(), "jane@example.org", "jdoe")

	require.NoError(t, err)
	assert.Equal(t, "GET /ea/contacts?filter=email%20eq%20%27jane%40example.org%27%20or%20sourceId%20eq%20%27jdoe%27",
		fake.calls[0])
	assert.Equal(t, 1, fake.callCount(), "one request for both")
	var ids []string
	for _, contact := range contacts {
		ids = append(ids, contact.ID)
	}
	assert.Equal(t, []string{contactID, "by-lfid", "by-email-only"}, ids,
		"the email in any case, or the exact LFID; another's contact and a deleted one are dropped")
}

func TestAContactMatchingNeitherThatCouldBeAMatchFailsTheLookup(t *testing.T) {
	for name, contact := range map[string]map[string]any{
		"no email":    {"id": "x", "sourceId": "other"},
		"no sourceId": {"id": "x", "email": "other@example.org"},
		"neither":     {"id": "x"},
	} {
		t.Run(name, func(t *testing.T) {
			c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
				writeJSON(w, http.StatusOK, map[string]any{"data": []any{contact}})
			})

			_, err := c.ListContactsByEmailOrSourceID(context.Background(), "jane@example.org", "jdoe")

			assert.Equal(t, ReasonBadResponse, reason(t, err), "a missing field could be how it matched")
		})
	}
}

func TestContactsByEmailOrSourceIDNeedBoth(t *testing.T) {
	c, fake, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{}})
	})

	for _, in := range [][2]string{{"", "jdoe"}, {"jane@example.org", ""}, {"jane@example.org\n", "jdoe"},
		{"jane@example.org", "jd\x00oe"}} {
		_, err := c.ListContactsByEmailOrSourceID(context.Background(), in[0], in[1])
		assert.Equal(t, ReasonInvalidInput, reason(t, err), "%q", in)
	}
	assert.Zero(t, fake.callCount())
}
