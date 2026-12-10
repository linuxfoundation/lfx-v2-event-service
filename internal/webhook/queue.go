// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// SubjectPrefix is the subject of queued items, followed by the message
// type. The Helm chart's stream takes SubjectPrefix + ".>".
const SubjectPrefix = "lfx.event-service.cvent-webhook"

// Queue durably stores handed-off items in a JetStream stream.
type Queue struct {
	js     jetstream.JetStream
	stream jetstream.Stream
}

// QueueOption configures a Queue.
type QueueOption func(*queueOptions)

type queueOptions struct {
	ackTimeout time.Duration
	maxPending int
}

// WithMaxPending sets how many publishes may await acknowledgement at once,
// across concurrent deliveries; beyond it, a publish waits for a slot.
func WithMaxPending(n int) QueueOption {
	return func(o *queueOptions) { o.maxPending = n }
}

// WithAckTimeout sets how long a publish waits for JetStream's
// acknowledgement before it fails. It defaults to the handoff budget.
func WithAckTimeout(d time.Duration) QueueOption {
	return func(o *queueOptions) { o.ackTimeout = d }
}

// OpenQueue binds to the stream, provisioned by the Helm chart, and checks
// that it takes the queue's subjects and keeps every item. The queue has its
// own JetStream client, whose asynchronous publishes time out: one whose
// acknowledgement never comes is then released, rather than held until the
// client's limit on pending publishes blocks every later delivery.
func OpenQueue(ctx context.Context, nc *nats.Conn, stream string, opts ...QueueOption) (*Queue, error) {
	o := queueOptions{ackTimeout: handOffTimeout, maxPending: defaultMaxPending}
	for _, opt := range opts {
		opt(&o)
	}
	js, err := jetstream.New(nc, jetstream.WithPublishAsyncTimeout(o.ackTimeout),
		jetstream.WithPublishAsyncMaxPending(o.maxPending))
	if err != nil {
		return nil, err
	}
	s, err := js.Stream(ctx, stream)
	if err != nil {
		return nil, fmt.Errorf("open webhook stream %s: %w", stream, err)
	}
	cfg := s.CachedInfo().Config
	subject := SubjectPrefix + ".>"
	if !slices.Contains(cfg.Subjects, subject) {
		return nil, fmt.Errorf("webhook stream %s does not take %s", stream, subject)
	}
	// Cvent is told a delivery is stored once the stream acknowledges it, so
	// the stream must keep every item until it is processed: a work queue,
	// on file, that refuses new items when full and never expires them.
	switch {
	case cfg.Retention != jetstream.WorkQueuePolicy:
		return nil, fmt.Errorf("webhook stream %s must be a work queue", stream)
	case cfg.Storage != jetstream.FileStorage:
		return nil, fmt.Errorf("webhook stream %s must use file storage", stream)
	case cfg.Discard != jetstream.DiscardNew:
		return nil, fmt.Errorf("webhook stream %s must discard new messages when full", stream)
	case cfg.MaxAge != 0:
		// The NATS controller (NACK) gives a stream without maxAge a 1-year
		// one: the chart sets "0s".
		return nil, fmt.Errorf("webhook stream %s must not expire messages: its max age is %s", stream, cfg.MaxAge)
	case cfg.MaxMsgsPerSubject > 0 && !cfg.DiscardNewPerSubject:
		// A per-subject limit replaces older items of the same type,
		// whatever Discard says, unless it too discards new ones.
		return nil, fmt.Errorf("webhook stream %s must discard new messages at its per-subject limit", stream)
	}
	return &Queue{js: js, stream: s}, nil
}

const (
	// publishWindow bounds one delivery's publishes awaiting JetStream's
	// acknowledgement, well below defaultMaxPending.
	publishWindow = 256
	// defaultMaxPending bounds the publishes awaiting acknowledgement
	// across concurrent deliveries.
	defaultMaxPending = 4000
)

// PublishAll stores items and returns once JetStream has acknowledged every
// one, or the first failure. Items are published asynchronously, a window at
// a time, so a message with many entries fits Cvent's time limit. An item
// with a dedup ID published again within the stream's duplicate window is
// stored once, so publishing items again after a failure is harmless.
func (q *Queue) PublishAll(ctx context.Context, items []Item) error {
	for start := 0; start < len(items); start += publishWindow {
		window := items[start:min(start+publishWindow, len(items))]
		acks := make([]jetstream.PubAckFuture, 0, len(window))
		for _, item := range window {
			// When every pending slot is taken, a publish waits for one:
			// never past the caller's deadline.
			if err := ctx.Err(); err != nil {
				return err
			}
			var opts []jetstream.PublishOpt
			if deadline, ok := ctx.Deadline(); ok {
				opts = append(opts, jetstream.WithStallWait(max(time.Until(deadline), time.Millisecond)))
			}
			msg, err := message(item)
			if err != nil {
				return err
			}
			ack, err := q.js.PublishMsgAsync(msg, opts...)
			if err != nil {
				return err
			}
			acks = append(acks, ack)
		}
		for _, ack := range acks {
			select {
			case <-ack.Ok():
			case err := <-ack.Err():
				return err
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	return nil
}

func message(item Item) (*nats.Msg, error) {
	data, err := json.Marshal(item)
	if err != nil {
		return nil, err
	}
	msg := nats.NewMsg(SubjectPrefix + "." + item.Type)
	msg.Data = data
	if id := item.DedupID(); id != "" {
		msg.Header.Set(jetstream.MsgIDHeader, id)
	}
	return msg, nil
}
