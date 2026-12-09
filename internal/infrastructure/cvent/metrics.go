// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package cvent

import (
	"context"
	"strconv"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Metric names. Their attributes are fixed sets: endpoint templates with IDs
// replaced, methods, status codes and reasons. No identity, email, answer or
// token ever reaches them.
const (
	MetricRequests        = "cvent.requests"
	MetricRequestDuration = "cvent.request.duration"
	MetricRateLimited     = "cvent.rate_limited"
)

// Values of the limit attribute of MetricRateLimited.
const (
	limitPerSecond = "per_second"
	limitDaily     = "daily"
)

type metrics struct {
	requests    metric.Int64Counter
	duration    metric.Float64Histogram
	rateLimited metric.Int64Counter
}

func newMetrics(mp metric.MeterProvider) *metrics {
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	m := mp.Meter("github.com/linuxfoundation/lfx-v2-event-service/cvent")
	// Instrument creation only fails on an invalid name or unit, which these
	// constants are not; a failed instrument is a no-op.
	requests, _ := m.Int64Counter(MetricRequests,
		metric.WithDescription("Cvent HTTP requests sent, including the token request, by endpoint, method and status (0 when no response arrived). Every 429 counts toward the account's usage."))
	duration, _ := m.Float64Histogram(MetricRequestDuration, metric.WithUnit("s"),
		metric.WithDescription("Cvent HTTP request latency, by endpoint and method."))
	rateLimited, _ := m.Int64Counter(MetricRateLimited,
		metric.WithDescription("Cvent 429 responses, by endpoint and limit: per_second or daily (the account's daily quota is used up)."))
	return &metrics{requests: requests, duration: duration, rateLimited: rateLimited}
}

// recordRequest records one HTTP request; status is 0 when no response
// arrived.
func (m *metrics) recordRequest(ctx context.Context, method, endpoint string, status int, elapsed time.Duration) {
	op := operationOf(ctx)
	if op != nil {
		op.calls.Add(1)
	}
	attrs := metric.WithAttributes(
		attribute.String("cvent.endpoint", endpoint),
		attribute.String("http.request.method", method),
		attribute.String("operation", op.label()),
	)
	m.requests.Add(ctx, 1, attrs, metric.WithAttributes(attribute.String("http.response.status_code", strconv.Itoa(status))))
	m.duration.Record(ctx, elapsed.Seconds(), attrs)
}

func (m *metrics) recordRateLimited(ctx context.Context, endpoint, limit string) {
	m.rateLimited.Add(ctx, 1, metric.WithAttributes(
		attribute.String("cvent.endpoint", endpoint),
		attribute.String("cvent.limit", limit),
	))
}

type operationKey struct{}

type operation struct {
	name  string
	calls atomic.Int64
}

func (o *operation) label() string {
	if o == nil {
		return "other"
	}
	return o.name
}

// OperationOf returns the operation ctx labels Cvent requests with, or
// "other".
func OperationOf(ctx context.Context) string { return operationOf(ctx).label() }

// withoutOperation returns ctx with no operation.
func withoutOperation(ctx context.Context) context.Context {
	return context.WithValue(ctx, operationKey{}, (*operation)(nil))
}

func operationOf(ctx context.Context) *operation {
	op, _ := ctx.Value(operationKey{}).(*operation)
	return op
}

// WithOperation returns a context in which every Cvent API request is
// labelled with the operation, one of a fixed set of names, and counted into
// the returned counter, so callers can measure the requests one operation
// costs. Token requests are shared between operations and may finish after
// the one that started them, so they are labelled "other" and not counted.
func WithOperation(ctx context.Context, name string) (context.Context, *atomic.Int64) {
	op := &operation{name: name}
	return context.WithValue(ctx, operationKey{}, op), &op.calls
}

// tokenEndpoint labels token requests.
const tokenEndpoint = "/oauth2/token"
