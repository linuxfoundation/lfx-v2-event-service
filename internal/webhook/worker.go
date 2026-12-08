// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// MetricProcessed counts queued items as the worker finishes with them, by
// outcome and message type: the handler's outcome, or retried, failed (given
// up after the last delivery) or unreadable.
const MetricProcessed = "cvent_webhook.processed"

const meterName = "github.com/linuxfoundation/lfx-v2-event-service/webhook"

// Worker outcomes, beside the handler's.
const (
	outcomeRetried    = "retried"
	outcomeUnreadable = "unreadable"
)

const (
	// ConsumerName is the durable consumer every replica shares, so each
	// item goes to one of them.
	ConsumerName = "event-service-cvent-webhook"
	// handleTimeout bounds the work of one item, well within ackWait.
	handleTimeout = 2 * time.Minute
	// ackWait is how long an item stays with a replica that stopped before
	// finishing it, before it is delivered again.
	ackWait = 5 * time.Minute
	// maxAckPending bounds the items delivered and not yet finished, which
	// include every item waiting for its retry delay: during a Cvent quota
	// pause that can be most of a day's work, which must not hold up the
	// rest. Each replica still works one item at a time.
	maxAckPending = 100_000
	// restartDelay follows a failure to bind the consumer or to consume.
	restartDelay = 30 * time.Second
)

// retryDelays space the deliveries of an item whose work keeps failing; the
// item is given up after the last. Together they span more than a day, so
// the work outlasts a Cvent daily quota pause.
var retryDelays = []time.Duration{
	30 * time.Second, time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute,
	time.Hour, 2 * time.Hour, 4 * time.Hour, 6 * time.Hour, 8 * time.Hour, 8 * time.Hour,
}

// Handler does the work of one queued item and returns its outcome, a fixed
// token counted by MetricProcessed. An error means the work should be retried.
type Handler interface {
	HandleWebhook(ctx context.Context, item Item) (string, error)
}

// Worker hands each queued item to a Handler, retrying failed work and
// removing an item once its work is done or given up.
type Worker struct {
	stream    jetstream.Stream
	handler   Handler
	delays    []time.Duration
	processed metric.Int64Counter
}

// WorkerOption configures a Worker.
type WorkerOption func(*Worker)

// WithWorkerMeterProvider sends the worker's metrics to mp instead of the
// global provider.
func WithWorkerMeterProvider(mp metric.MeterProvider) WorkerOption {
	return func(w *Worker) { w.processed = processedCounter(mp) }
}

// WithRetryDelays replaces retryDelays: an item is delivered at most
// len(delays)+1 times.
func WithRetryDelays(delays ...time.Duration) WorkerOption {
	return func(w *Worker) { w.delays = delays }
}

func processedCounter(mp metric.MeterProvider) metric.Int64Counter {
	// Creation only fails on an invalid name, which this constant is not.
	c, _ := mp.Meter(meterName).Int64Counter(MetricProcessed,
		metric.WithDescription("Queued Cvent webhook entries finished, by outcome and message type. Alert on failed or unreadable."))
	return c
}

// NewWorker returns a worker on the queue's stream.
func NewWorker(q *Queue, h Handler, opts ...WorkerOption) *Worker {
	w := &Worker{stream: q.stream, handler: h, delays: retryDelays, processed: processedCounter(otel.GetMeterProvider())}
	for _, opt := range opts {
		opt(w)
	}
	return w
}

// Run works through the queue until ctx ends. Every replica may run it.
func (w *Worker) Run(ctx context.Context) {
	for {
		err := w.consume(ctx)
		if ctx.Err() != nil {
			return
		}
		slog.ErrorContext(ctx, "cvent webhook worker stopped; restarting", log.ErrKey, err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(restartDelay):
		}
	}
}

// consume binds the consumer and handles items until ctx ends or consuming
// fails.
func (w *Worker) consume(ctx context.Context) error {
	cons, err := w.stream.CreateOrUpdateConsumer(ctx, jetstream.ConsumerConfig{
		Durable:       ConsumerName,
		FilterSubject: SubjectPrefix + ".>",
		AckPolicy:     jetstream.AckExplicitPolicy,
		AckWait:       ackWait,
		// Unlimited: handle gives an item up after its last retry. A limit
		// here would strand, unprocessed and unreported in the stream, an
		// item whose last delivery ended without reaching handle's decision,
		// as when its replica stopped.
		MaxDeliver:    -1,
		MaxAckPending: maxAckPending,
	})
	if err != nil {
		return err
	}
	failed := make(chan error, 1)
	// One item at a time: an item fetched ahead would wait while ackWait
	// runs.
	cc, err := cons.Consume(func(msg jetstream.Msg) { w.handle(ctx, msg) },
		jetstream.PullMaxMessages(1),
		jetstream.ConsumeErrHandler(func(_ jetstream.ConsumeContext, err error) {
			if errors.Is(err, jetstream.ErrConsumerDeleted) || errors.Is(err, jetstream.ErrConsumerNotFound) {
				select {
				case failed <- err:
				default:
				}
			}
		}))
	if err != nil {
		return err
	}
	defer func() {
		cc.Stop()
		<-cc.Closed()
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-failed:
		return err
	}
}

// handle does the work of one item, then acknowledges it, schedules its
// next delivery or gives it up.
func (w *Worker) handle(ctx context.Context, msg jetstream.Msg) {
	var item Item
	if err := json.Unmarshal(msg.Data(), &item); err != nil || !registrationTypes[item.Type] || !validID(item.AttendeeID) {
		// Nothing a retry could change. Only the subject is logged: the
		// stream holds only what the receiver wrote.
		slog.ErrorContext(ctx, "cvent webhook work unreadable; dropped", "subject", msg.Subject())
		w.count(ctx, outcomeUnreadable, "")
		w.term(ctx, msg)
		return
	}
	// The message ID and position find the delivery in Cvent's webhook
	// reports. The attendee ID is not logged: logs outlive an erasure.
	logger := slog.With("message_type", item.Type, "message_id", item.MessageID, "index", item.Index,
		"event_id", item.EventID)
	hctx, cancel := context.WithTimeout(ctx, handleTimeout)
	outcome, err := w.handler.HandleWebhook(hctx, item)
	cancel()
	if err == nil {
		if err := msg.Ack(); err != nil {
			// Delivered again after ackWait; the work is repeatable.
			logger.WarnContext(ctx, "cvent webhook work done but not acknowledged", log.ErrKey, err)
		}
		logger.InfoContext(ctx, "cvent webhook work done", "outcome", outcome)
		w.count(ctx, outcome, item.Type)
		return
	}
	if ctx.Err() != nil {
		// Stopping: the item is delivered again, to this or another replica.
		_ = msg.Nak()
		return
	}
	// Without its metadata, an item is retried at the longest delay.
	delivered := uint64(len(w.delays))
	if md, mdErr := msg.Metadata(); mdErr == nil {
		delivered = md.NumDelivered
	}
	if delivered > uint64(len(w.delays)) {
		logger.ErrorContext(ctx, "cvent webhook work needs attention; given up", "deliveries", delivered,
			log.ErrKey, err)
		w.count(ctx, outcomeFailed, item.Type)
		w.term(ctx, msg)
		return
	}
	delay := w.delays[max(delivered, 1)-1]
	logger.WarnContext(ctx, "cvent webhook work failed; retrying", "deliveries", delivered, "retry_in", delay,
		log.ErrKey, err)
	w.count(ctx, outcomeRetried, item.Type)
	_ = msg.NakWithDelay(delay)
}

// term removes the item for good. If that fails it is delivered again, and
// given up again.
func (w *Worker) term(ctx context.Context, msg jetstream.Msg) {
	if err := msg.Term(); err != nil {
		slog.WarnContext(ctx, "cvent webhook work not removed", log.ErrKey, err)
	}
}

func (w *Worker) count(ctx context.Context, outcome, messageType string) {
	w.processed.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome),
		attribute.String("message_type", messageType)))
}
