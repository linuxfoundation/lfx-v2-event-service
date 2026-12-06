// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package telemetry

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The service resource is merged with the SDK's default resource, so their
// semantic-convention schemas must match or startup fails.
func TestNewResourceMergesWithSDKDefault(t *testing.T) {
	res, err := newResource(OTelConfig{ServiceName: "lfx-v2-event-service", ServiceVersion: "test"})
	require.NoError(t, err)
	require.NotNil(t, res)
}
