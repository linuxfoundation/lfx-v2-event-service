// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package webhook

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"io"
	"log/slog"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// MetricMessages counts webhook messages by outcome, message type and
// reason. Alert on any failed or rejected message: Cvent does not retry.
const MetricMessages = "cvent_webhook.messages"

// Outcomes counted by MetricMessages.
const (
	outcomeHandedOff    = "handed_off"
	outcomeIgnored      = "ignored"
	outcomeRejected     = "rejected"
	outcomeFailed       = "failed"
	outcomeUnauthorized = "unauthorized"
)

// handOffTimeout bounds queueing one message, well within the 10 seconds
// Cvent waits for the response.
const handOffTimeout = 5 * time.Second

// ErrQueueUnavailable is a message whose items could not all be queued.
var ErrQueueUnavailable = errors.New("webhook queue unavailable")

// Publisher durably stores items, returning once all are stored.
type Publisher interface {
	PublishAll(ctx context.Context, items []Item) error
}

// Receiver authenticates Cvent webhook requests and hands off their items.
type Receiver struct {
	token    [sha256.Size]byte
	queue    Publisher
	now      func() time.Time
	messages metric.Int64Counter
}

// Option configures a Receiver.
type Option func(*Receiver)

// WithMeterProvider sends the Receiver's metrics to mp.
func WithMeterProvider(mp metric.MeterProvider) Option {
	return func(r *Receiver) { r.messages = newCounter(mp) }
}

// WithClock sets the Receiver's clock.
func WithClock(now func() time.Time) Option {
	return func(r *Receiver) { r.now = now }
}

// NewReceiver returns a Receiver accepting requests that carry token, the
// webhook token configured in Cvent.
func NewReceiver(token string, queue Publisher, opts ...Option) *Receiver {
	r := &Receiver{token: sha256.Sum256([]byte(token)), queue: queue, now: time.Now, messages: newCounter(nil)}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

func newCounter(mp metric.MeterProvider) metric.Int64Counter {
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	// Instrument creation only fails on an invalid name; a failed
	// instrument is a no-op.
	c, _ := mp.Meter("github.com/linuxfoundation/lfx-v2-event-service/webhook").Int64Counter(MetricMessages,
		metric.WithDescription("Cvent webhook requests by outcome (handed_off, ignored, rejected, failed, "+
			"unauthorized), registration message type (other for the rest) and reason. Cvent does not "+
			"retry: alert on any rejected or failed message."))
	return c
}

// Authorized reports whether the Authorization header value is the webhook
// token. Digests are compared, in constant time, so neither the token nor
// its length can be learned from timing.
func (r *Receiver) Authorized(ctx context.Context, header string) bool {
	got := sha256.Sum256([]byte(header))
	if subtle.ConstantTimeCompare(got[:], r.token[:]) == 1 {
		return true
	}
	// Debug only: the route is public, so anyone could flood the logs. The
	// metric shows the rate.
	slog.DebugContext(ctx, "cvent webhook request with a missing or wrong token")
	r.count(ctx, outcomeUnauthorized, "", "")
	return false
}

// Receive parses a webhook body and queues the items of a registration
// message, returning once all are stored. It returns ErrMalformed,
// ErrTooLarge, ErrMissingIdentifier or ErrQueueUnavailable when the message
// is not handed off; each is logged as an error, for alerting, since Cvent
// does not send it again. Nothing from the body but the message type and
// ID is logged. route is what Cvent appended to the path, <EventType>/<ID>:
// when the body cannot be read, its type and ID, if valid, are logged
// instead, so the failed delivery can be found and sent again.
func (r *Receiver) Receive(ctx context.Context, route string, body io.Reader) error {
	m, err := Parse(body, r.now())
	if err != nil {
		logger := slog.With("reason", reason(err))
		msgType, msgID := routeMessage(route)
		if m != nil {
			msgType, msgID = m.Type, m.MessageID
		}
		if msgType != "" || msgID != "" {
			logger = logger.With("message_type", msgType, "message_id", msgID)
		}
		logger.ErrorContext(ctx, "cvent webhook not handed off")
		r.count(ctx, outcomeRejected, msgType, reason(err))
		return err
	}
	logger := slog.With("message_type", m.Type, "message_id", m.MessageID)
	if !m.Registration {
		logger.InfoContext(ctx, "cvent webhook ignored: not a registration message")
		r.count(ctx, outcomeIgnored, m.Type, "")
		return nil
	}
	// A handoff under way finishes even if Cvent stops waiting: the items
	// already queued would otherwise be processed without the rest.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), handOffTimeout)
	defer cancel()
	if err := r.queue.PublishAll(ctx, m.Items); err != nil {
		logger.ErrorContext(ctx, "cvent webhook not handed off", "reason", "queue_unavailable",
			"entries", len(m.Items), log.ErrKey, err)
		r.count(ctx, outcomeFailed, m.Type, "queue_unavailable")
		return errors.Join(ErrQueueUnavailable, err)
	}
	logger.InfoContext(ctx, "cvent webhook handed off", "entries", len(m.Items))
	r.count(ctx, outcomeHandedOff, m.Type, "")
	return nil
}

// routeMessage returns the message type and ID Cvent appended to the path,
// each only if valid: the path is not otherwise trusted or logged.
func routeMessage(route string) (msgType, msgID string) {
	parts := strings.Split(strings.Trim(route, "/"), "/")
	if len(parts) != 2 {
		return "", ""
	}
	if plainName(parts[0]) {
		msgType = parts[0]
	}
	if validID(parts[1]) {
		msgID = strings.ToLower(parts[1])
	}
	return msgType, msgID
}

func reason(err error) string {
	switch {
	case errors.Is(err, ErrTooLarge):
		return "too_large"
	case errors.Is(err, ErrMissingIdentifier):
		return "missing_identifier"
	default:
		return "malformed"
	}
}

func (r *Receiver) count(ctx context.Context, outcome, msgType, why string) {
	if !registrationTypes[msgType] {
		msgType = "other"
	}
	r.messages.Add(ctx, 1, metric.WithAttributes(
		attribute.String("outcome", outcome),
		attribute.String("message_type", msgType),
		attribute.String("reason", why),
	))
}
