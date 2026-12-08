// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package telemetry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// The service resource is merged with the SDK's default resource, so their
// semantic-convention schemas must match or startup fails.
func TestNewResourceMergesWithSDKDefault(t *testing.T) {
	res, err := newResource(OTelConfig{ServiceName: "lfx-v2-event-service", ServiceVersion: "test"})
	require.NoError(t, err)
	require.NotNil(t, res)
}

func TestServerSpansDoNotKeepTheClientAddress(t *testing.T) {
	exported := tracetest.NewInMemoryExporter()
	tp := exportingTracerProvider(exported, nil, 1)
	h := otelhttp.NewHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), "api",
		otelhttp.WithTracerProvider(tp))
	req := httptest.NewRequest(http.MethodGet, "/events/e1/registration", nil)
	req.RemoteAddr = "198.51.100.7:51234"
	req.Header.Set("X-Forwarded-For", "203.0.113.9")

	h.ServeHTTP(httptest.NewRecorder(), req)
	require.NoError(t, tp.ForceFlush(context.Background()))

	require.Len(t, exported.GetSpans(), 1)
	var keys []string
	for _, kv := range exported.GetSpans()[0].Attributes {
		keys = append(keys, string(kv.Key))
		assert.NotContains(t, kv.Value.String(), "203.0.113.9", "%s", kv.Key)
		assert.NotContains(t, kv.Value.String(), "198.51.100.7", "%s", kv.Key)
	}
	assert.Contains(t, keys, "client.address", "the instrumentation records it, blanked")
}
