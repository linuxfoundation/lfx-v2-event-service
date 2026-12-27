// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package companycodes

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSharesAreDeletedAfterRetention(t *testing.T) {
	day := func(value string) time.Time {
		at, err := time.Parse(time.DateOnly, value)
		require.NoError(t, err)
		return at
	}
	// The code expires on 2027-03-31.
	for name, tc := range map[string]struct {
		end, keptOn, goneOn string
	}{
		"90 days after the event ends":         {"2027-04-30T18:00:00Z", "2027-07-29", "2027-07-31"},
		"at code expiry, if that is later":     {"2026-11-01T18:00:00Z", "2027-03-31", "2027-04-02"},
		"long after expiry, with no end known": {"", "2028-05-01", "2028-05-10"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSharing(t, 3)
			ctx := context.Background()
			s.cvent.endDate = tc.end
			s.share(t, "s1", "a@example.com", "x@other.org")
			require.NoError(t, s.fixture.codes.Redeemed(ctx, event, s.code.Code, "a@example.com", "reg-1", false))
			store := s.fixture.codes.store
			personal := func() []string {
				var keys []string
				for _, prefix := range []string{sharePrefix, shareOpPrefix, pendingPrefix} {
					found, err := store.keys(ctx, prefix+">")
					require.NoError(t, err)
					keys = append(keys, found...)
				}
				return keys
			}

			s.now = day(tc.keptOn)
			require.NoError(t, s.fixture.codes.Count(ctx))
			assert.Len(t, personal(), 3, "the share, the request and the pending mark")

			s.now = day(tc.goneOn)
			require.NoError(t, s.fixture.codes.Count(ctx))
			assert.Empty(t, personal())
			r, _, err := store.get(ctx, store.recordKey(event, s.code.UID))
			require.NoError(t, err)
			assert.Empty(t, r.SharedTo)
			assert.Equal(t, 1, s.count(t), "how many there were is kept")
		})
	}
}
