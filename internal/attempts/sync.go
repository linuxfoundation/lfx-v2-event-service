// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package attempts

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// syncPrefix keys when each Cvent event's registrations were last synced, as
// RFC 3339. A key names a Cvent event, never a person, and there is one per
// event, so it is not purged.
const syncPrefix = "cvent-sync."

// ClaimEventSync claims the sync of a Cvent event's registrations for this
// replica, unless one was claimed less than every ago: one replica syncs
// each event per interval. The claim is a compare-and-set, so two replicas
// claiming together cannot both win. A claim whose sync fails is not given
// back: the next one waits a full interval, as a failed pass costs Cvent
// reads too.
func (s *Store) ClaimEventSync(ctx context.Context, cventEventID string, every time.Duration) (bool, error) {
	key := syncPrefix + strings.ToLower(cventEventID)
	now := s.now().UTC()
	value := []byte(now.Format(time.RFC3339))
	entry, err := s.kv.Get(ctx, key)
	switch {
	case errors.Is(err, jetstream.ErrKeyNotFound):
		_, err = s.kv.Create(ctx, key, value)
	case err != nil:
		return false, err
	default:
		// An unreadable time parses as the zero time, so it is claimable.
		last, _ := time.Parse(time.RFC3339, string(entry.Value()))
		if now.Sub(last) < every {
			return false, nil
		}
		_, err = s.kv.Update(ctx, key, value, entry.Revision())
	}
	if conflict(err) {
		// Another replica claimed it first.
		return false, nil
	}
	return err == nil, err
}
