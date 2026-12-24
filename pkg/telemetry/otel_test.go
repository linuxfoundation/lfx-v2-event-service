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
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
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

// A caller can put anything in a query string, such as an email, on any route,
// and the instrumentation records it.
func TestServerSpansDoNotKeepTheQuery(t *testing.T) {
	exported := tracetest.NewInMemoryExporter()
	tp := exportingTracerProvider(exported, nil, 1)
	h := otelhttp.NewHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), "api",
		otelhttp.WithTracerProvider(tp))
	req := httptest.NewRequest(http.MethodGet, "/registrations/r1/status?email=jane%40example.com", nil)

	h.ServeHTTP(httptest.NewRecorder(), req)
	require.NoError(t, tp.ForceFlush(context.Background()))

	require.Len(t, exported.GetSpans(), 1)
	var keys []string
	for _, kv := range exported.GetSpans()[0].Attributes {
		keys = append(keys, string(kv.Key))
		assert.NotContains(t, kv.Value.String(), "jane", "%s", kv.Key)
	}
	assert.Contains(t, keys, "url.query", "the instrumentation records it, blanked")
}

func TestPathTemplateKeepsOnlyRouteWordsAndIDs(t *testing.T) {
	for path, want := range map[string]string{
		"/events/6f1c2a1e-7d3b-4c5a-9e8f-0a1b2c3d4e5f/registration-form":       "/events/{id}/registration-form",
		"/events/7cad5a8d-19d0-41a4-81a6-043453daf9ee/registrations/on-behalf": "/events/{id}/registrations/on-behalf",
		"/registrations/jane@example.com/status":                               "/registrations/{redacted}/status",
		"/webhooks/cvent/Invitee.Accepted/abc":                                 "/webhooks/cvent/{redacted}/{redacted}",
		"/livez":                                                               "/livez",
		"/jdoe":                                                                "/{redacted}",
	} {
		assert.Equal(t, want, PathTemplate(path), path)
	}
}

func TestACallersTraceStateIsDropped(t *testing.T) {
	carrier := propagation.MapCarrier{
		"traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		"tracestate":  "lfx=jane",
		"baggage":     "k=v",
	}

	ctx := NewPropagator("tracecontext,baggage").Extract(context.Background(), carrier)

	sc := trace.SpanContextFromContext(ctx)
	assert.Equal(t, "4bf92f3577b34da6a3ce929d0e0e4736", sc.TraceID().String(), "the trace is still joined")
	assert.Zero(t, sc.TraceState().Len())
	assert.Equal(t, "v", baggage.FromContext(ctx).Member("k").Value(), "other propagators still extract")
}
