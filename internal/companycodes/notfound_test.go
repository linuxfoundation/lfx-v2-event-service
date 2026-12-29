// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package companycodes

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// noEvents configures no event, as for one codes are no longer issued for.
type noEvents struct{ fakeEvents }

func (noEvents) ServedAs(string) (string, bool) { return "", false }

func TestAnEventWhoseCodesCannotBeOpenedIsNotNotFound(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	code := f.create(t, request("k1"))
	_, err := f.codes.store.update(ctx, f.codes.store.recordKey(event, code.UID), func(r *record) bool {
		r.Code = "not sealed"
		return true
	})
	require.NoError(t, err)
	f.codes.events = noEvents{}
	f.logs.Reset()

	codes, err := f.codes.List(ctx, event)
	require.NoError(t, err)
	assert.Empty(t, codes)
	assert.Contains(t, f.logs.String(), "company code cannot be opened")
}

func TestEachNotFoundReadSaysWhy(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	code := f.create(t, request("k1"))
	missing := "0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b"

	for _, tc := range []struct {
		reason string
		read   func() error
	}{
		{"the code uid is not an ID", func() error {
			_, err := f.codes.Get(ctx, event, company, "secret-value")
			return err
		}},
		{"the event has no such code", func() error {
			_, err := f.codes.Get(ctx, event, company, missing)
			return err
		}},
		{"the code is another company's", func() error {
			_, err := f.codes.Get(ctx, event, other, code.UID)
			return err
		}},
		{"codes are not issued for the event and it has none", func() error {
			f.codes.events = noEvents{}
			_, err := f.codes.List(ctx, "unknown-event")
			return err
		}},
	} {
		f.logs.Reset()
		require.Error(t, tc.read(), tc.reason)
		logged := f.logs.String()
		assert.Contains(t, logged, "company codes not found", tc.reason)
		assert.Contains(t, logged, tc.reason)
		assert.NotContains(t, logged, "secret-value")
		assert.NotContains(t, logged, code.Code)
	}
}
