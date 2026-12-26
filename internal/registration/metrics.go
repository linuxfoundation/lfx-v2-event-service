// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"sync/atomic"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

// Metric names. Their attributes are fixed sets of operations, states and
// safe error codes; no identity, event, email or answer reaches them.
const (
	MetricCventCalls     = "registration.cvent_calls"
	MetricAttempts       = "registration.attempts"
	MetricNeedsAttention = "registration.needs_attention"
)

// Operations measured by MetricCventCalls.
const (
	opFormOpen      = "form_open"
	opSubmission    = "submission"
	opReconcilePass = "reconcile_pass"
	opWebhookPass   = "webhook_pass"
	// opConfirm is a read of a new registration's attendee within its
	// request (confirmInRequest).
	opConfirm = "confirm"
	// opCancelConfirm is a read of a cancelled attendee within the
	// cancellation's request (confirmCancelInRequest).
	opCancelConfirm = "cancel_confirm"
	opWebhookLink   = "webhook_link"
	opCventSync     = "cvent_sync"
	opContactCheck  = "contact_check"
	opCancel        = "cancel"
	opEditForm      = "edit_form"
	opEdit          = "edit"
)

type metrics struct {
	calls          metric.Int64Histogram
	attempts       metric.Int64Counter
	needsAttention metric.Int64Counter
}

func newMetrics(mp metric.MeterProvider) *metrics {
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	m := mp.Meter("github.com/linuxfoundation/lfx-v2-event-service/registration")
	// Instrument creation only fails on an invalid name or unit, which these
	// constants are not; a failed instrument is a no-op.
	calls, _ := m.Int64Histogram(MetricCventCalls,
		metric.WithDescription("Cvent API requests one operation made, token requests excluded: a form open (0 when it joined a read in flight), a new submission, a registration read, a reconciliation pass, a pass a Cvent webhook prompted, a contact check, the listing of an event's attendees by the daily sync or, for resolving, the read of an event's link code or of the account's event list, and the background read of an event's details."),
		metric.WithExplicitBucketBoundaries(0, 1, 2, 3, 5, 8, 13, 21, 34))
	attemptsCounter, _ := m.Int64Counter(MetricAttempts,
		metric.WithDescription("Registration attempts reaching a state, by state and safe error code: new submissions as they return, and reconciliation as it confirms or escalates."))
	needsAttention, _ := m.Int64Counter(MetricNeedsAttention,
		metric.WithDescription("Registrations and contact creates an operator must look at, by safe error code. Alert on any increase."))
	return &metrics{calls: calls, attempts: attemptsCounter, needsAttention: needsAttention}
}

// measure returns a context counting the Cvent requests of one operation and
// a function recording them, once, which also returns the count recorded.
func (m *metrics) measure(ctx context.Context, operation string) (context.Context, func() int64) {
	ctx, n := cvent.WithOperation(ctx, operation)
	return ctx, func() int64 { return m.recordCalls(ctx, operation, n) }
}

func (m *metrics) recordCalls(ctx context.Context, operation string, n *atomic.Int64) int64 {
	calls := n.Load()
	m.calls.Record(ctx, calls, metric.WithAttributes(attribute.String("operation", operation)))
	return calls
}

func (m *metrics) recordAttempt(ctx context.Context, a *attempts.Attempt) {
	if a == nil {
		return
	}
	m.attempts.Add(ctx, 1, metric.WithAttributes(
		attribute.String("state", string(a.State)),
		attribute.String("error_code", a.ErrorCode),
	))
}

func (m *metrics) recordNeedsAttention(ctx context.Context, code string) {
	m.needsAttention.Add(ctx, 1, metric.WithAttributes(attribute.String("error_code", code)))
}

// WithMeterProvider sends the Registrar's metrics to mp instead of the
// global provider.
func WithMeterProvider(mp metric.MeterProvider) Option {
	return func(r *Registrar) { r.metrics = newMetrics(mp) }
}
