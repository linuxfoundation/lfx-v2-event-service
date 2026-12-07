// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package container

import (
	"errors"
	"fmt"
	"testing"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
)

func TestStateOpenedDecidesRecoveryAndStartup(t *testing.T) {
	missing := fmt.Errorf("registration state bucket %q: %w", "b", jetstream.ErrBucketNotFound)
	passing := errors.New("nats: timeout")
	for name, tc := range map[string]struct {
		err      error
		enabled  bool
		recovery bool
		fails    bool
	}{
		"opened":                         {nil, false, true, false},
		"missing while registration off": {missing, false, false, false},
		"missing while registration on":  {missing, true, false, true},
		"passing failure while off":      {passing, false, false, true},
		"passing failure while on":       {passing, true, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			recovery, err := stateOpened(tc.err, tc.enabled)

			assert.Equal(t, tc.recovery, recovery)
			assert.Equal(t, tc.fails, err != nil, "a failure that may pass stops startup so the pod is restarted")
		})
	}
}
