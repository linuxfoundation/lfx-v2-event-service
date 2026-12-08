// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package container

import (
	"errors"
	"fmt"
	"testing"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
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

func TestRegistrationsAreReadOnlyWithCventAndRealAuthentication(t *testing.T) {
	cvent := config.CventConfig{BaseURL: "https://api-platform.cvent.com/ea", ClientID: "id", ClientSecret: "secret"}
	for name, tc := range map[string]struct {
		cfg  config.Config
		want bool
	}{
		"cvent configured, registration off": {config.Config{Cvent: cvent}, true},
		"no cvent":                           {config.Config{}, false},
		"partial cvent":                      {config.Config{Cvent: config.CventConfig{BaseURL: cvent.BaseURL}}, false},
		"mock authentication": {config.Config{Cvent: cvent,
			JWT: config.JWTConfig{MockLocalPrincipal: "jdoe"}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, registrationReads(&tc.cfg))
		})
	}
}
