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
	js jetstream.JetStream
}

// QueueOption configures a Queue.
type QueueOption func(*queueOptions)

type queueOptions struct {
	ackTimeout time.Duration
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
	o := queueOptions{ackTimeout: handOffTimeout}
	for _, opt := range opts {
		opt(&o)
	}
	js, err := jetstream.New(nc, jetstream.WithPublishAsyncTimeout(o.ackTimeout))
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
		return nil, fmt.Errorf("webhook stream %s must not expire messages", stream)
	}
	return &Queue{js: js}, nil
}

// publishWindow bounds the publishes awaiting JetStream's acknowledgement,
// well below the client's limit on pending asynchronous publishes.
const publishWindow = 256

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
			msg, err := message(item)
			if err != nil {
				return err
			}
			ack, err := q.js.PublishMsgAsync(msg)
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
