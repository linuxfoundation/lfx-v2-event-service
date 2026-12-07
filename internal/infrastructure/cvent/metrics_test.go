// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package cvent

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// collect returns the int64 sums of a metric by their attribute sets.
func collect(t *testing.T, reader *sdkmetric.ManualReader, name string) map[attribute.Distinct]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	out := map[attribute.Distinct]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				out[dp.Attributes.Equivalent()] = dp.Value
			}
		}
	}
	return out
}

func set(kv ...attribute.KeyValue) attribute.Distinct {
	s := attribute.NewSet(kv...)
	return s.Equivalent()
}

func TestRequestsAreMeasuredWithoutIdentifiers(t *testing.T) {
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, n int) {
		if n == 1 {
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"message": "Too Many Requests"})
			return
		}
		event(w, nil, n)
	})
	reader := sdkmetric.NewManualReader()
	c.metrics = newMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	ctx, calls := WithOperation(context.Background(), "form_open")

	_, err := c.GetEvent(ctx, eventID)

	require.NoError(t, err)
	endpoint := attribute.String("cvent.endpoint", "/events/{id}")
	get := attribute.String("http.request.method", "GET")
	op := attribute.String("operation", "form_open")
	assert.Equal(t, map[attribute.Distinct]int64{
		set(attribute.String("cvent.endpoint", tokenEndpoint), attribute.String("http.request.method", "POST"),
			attribute.String("http.response.status_code", "200"), attribute.String("operation", "other")): 1,
		set(endpoint, get, attribute.String("http.response.status_code", "429"), op): 1,
		set(endpoint, get, attribute.String("http.response.status_code", "200"), op): 1,
	}, collect(t, reader, MetricRequests), "every request counts, 429s included, by endpoint template, never by ID")
	assert.Equal(t, map[attribute.Distinct]int64{
		set(endpoint, attribute.String("cvent.limit", limitPerSecond)): 1,
	}, collect(t, reader, MetricRateLimited))
	assert.EqualValues(t, 2, calls.Load(), "both reads; the shared token request belongs to no operation")
}

func TestDailyQuotaIsMeasuredApart(t *testing.T) {
	c, _, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"message": "Limit Exceeded"})
	})
	reader := sdkmetric.NewManualReader()
	c.metrics = newMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))

	_, err := c.CreateAttendee(context.Background(), newAttendee())

	require.Error(t, err)
	assert.Equal(t, map[attribute.Distinct]int64{
		set(attribute.String("cvent.endpoint", "/attendees"), attribute.String("cvent.limit", limitDaily)): 1,
	}, collect(t, reader, MetricRateLimited))
}

// A token fetch is shared and outlives a caller that gives up, so it is
// never counted toward an operation, which may already have recorded.
func TestTokenFetchOutlivingItsCallerIsCountedToNoOperation(t *testing.T) {
	c, fake, _ := newTestClient(t, event)
	fake.tokenDelay = 200 * time.Millisecond
	reader := sdkmetric.NewManualReader()
	c.metrics = newMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	ctx, calls := WithOperation(ctx, "form_open")

	_, err := c.GetEvent(ctx, eventID)
	require.Error(t, err, "the caller gave up while the token was pending")
	recorded := calls.Load()
	require.Eventually(t, func() bool { return len(collect(t, reader, MetricRequests)) == 1 }, time.Second, 10*time.Millisecond)

	assert.Zero(t, recorded)
	assert.Zero(t, calls.Load(), "the late token request does not change the operation's count")
	assert.Equal(t, map[attribute.Distinct]int64{
		set(attribute.String("cvent.endpoint", tokenEndpoint), attribute.String("http.request.method", "POST"),
			attribute.String("http.response.status_code", "200"), attribute.String("operation", "other")): 1,
	}, collect(t, reader, MetricRequests))
}
