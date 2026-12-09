// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package webhook

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// fakeHandler fails the first failures calls, and every item whose index
// is below failBelow, then returns outcome.
type fakeHandler struct {
	mu        sync.Mutex
	items     []Item
	failures  int
	failBelow int
	outcome   string
}

func (h *fakeHandler) HandleWebhook(_ context.Context, item Item) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.items = append(h.items, item)
	if len(h.items) <= h.failures || item.Index < h.failBelow {
		return "", errors.New("cvent: unavailable")
	}
	return h.outcome, nil
}

func (h *fakeHandler) handled() []Item {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]Item(nil), h.items...)
}

type workerHarness struct {
	queue   *Queue
	stream  jetstream.Stream
	nc      *nats.Conn
	handler *fakeHandler
	reader  *sdkmetric.ManualReader
	logs    *syncBuffer
}

// syncBuffer is a log sink the worker's goroutine and the test share.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// runWorker starts a worker on a fresh queue, retrying failed work after
// the given delays, until the test ends.
func runWorker(t *testing.T, h *fakeHandler, delays ...time.Duration) *workerHarness {
	t.Helper()
	logs := &syncBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	js, nc, _ := newJetStream(t)
	stream := createStream(t, js)
	q, err := OpenQueue(context.Background(), nc, streamName)
	require.NoError(t, err)
	reader := sdkmetric.NewManualReader()
	w := NewWorker(q, h, WithRetryDelays(delays...),
		WithWorkerMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
		slog.SetDefault(previous)
	})
	return &workerHarness{queue: q, stream: stream, nc: nc, handler: h, reader: reader, logs: logs}
}

func (h *workerHarness) publish(t *testing.T, items ...Item) {
	t.Helper()
	require.NoError(t, h.queue.PublishAll(context.Background(), items))
}

// drained waits until the stream holds no item.
func (h *workerHarness) drained(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		info, err := h.stream.Info(context.Background())
		return err == nil && info.State.Msgs == 0
	}, 10*time.Second, 10*time.Millisecond)
}

// processed returns MetricProcessed by outcome and message type.
func (h *workerHarness) processed(t *testing.T) map[[2]string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, h.reader.Collect(context.Background(), &rm))
	out := map[[2]string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != MetricProcessed {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				get := func(k string) string { v, _ := dp.Attributes.Value(attribute.Key(k)); return v.AsString() }
				out[[2]string{get("outcome"), get("message_type")}] = dp.Value
			}
		}
	}
	return out
}

func queued(typ, messageID string, index int) Item {
	return Item{Type: typ, MessageID: messageID, Index: index, AttendeeID: strings.ToLower(inviteeA),
		EventID: strings.ToLower(eventStub), ReceivedAt: now}
}

func TestQueuedWorkIsDoneAndRemoved(t *testing.T) {
	h := runWorker(t, &fakeHandler{outcome: "reconciled"}, time.Millisecond)
	accepted := queued("InviteeOrGuestAccepted", strings.ToLower(messageStub), 0)
	cancelled := queued("InviteeOrGuestCancelled", strings.ToLower(inviteeB), 0)

	h.publish(t, accepted, cancelled)
	h.drained(t)

	assert.ElementsMatch(t, []Item{accepted, cancelled}, h.handler.handled())
	assert.Equal(t, map[[2]string]int64{
		{"reconciled", "InviteeOrGuestAccepted"}: 1, {"reconciled", "InviteeOrGuestCancelled"}: 1,
	}, h.processed(t))
	assert.Contains(t, h.logs.String(), "cvent webhook work done")
}

func TestARedeliveredMessageIsWorkedOnce(t *testing.T) {
	h := runWorker(t, &fakeHandler{outcome: "reconciled"}, time.Millisecond)
	accepted := queued("InviteeOrGuestAccepted", strings.ToLower(messageStub), 0)

	// Cvent sent the message again after a lost response.
	h.publish(t, accepted)
	h.publish(t, accepted)
	h.drained(t)

	assert.Len(t, h.handler.handled(), 1)
}

func TestFailedWorkIsRetriedThenSucceeds(t *testing.T) {
	h := runWorker(t, &fakeHandler{failures: 2, outcome: "reconciled"}, time.Millisecond, time.Millisecond, time.Millisecond)

	h.publish(t, queued("InviteeOrGuestModified", strings.ToLower(messageStub), 0))
	h.drained(t)

	assert.Len(t, h.handler.handled(), 3)
	assert.Equal(t, map[[2]string]int64{
		{outcomeRetried, "InviteeOrGuestModified"}: 2, {"reconciled", "InviteeOrGuestModified"}: 1,
	}, h.processed(t))
	assert.Contains(t, h.logs.String(), "cvent webhook work failed; retrying")
	assert.NotContains(t, h.logs.String(), "level=ERROR")
}

func TestWorkThatKeepsFailingIsGivenUpWithAnAlert(t *testing.T) {
	h := runWorker(t, &fakeHandler{failures: 100}, time.Millisecond, time.Millisecond)

	h.publish(t, queued("InviteeOrGuestCancelled", strings.ToLower(messageStub), 3))
	h.drained(t)

	assert.Len(t, h.handler.handled(), 3, "one delivery and one per retry delay")
	assert.Equal(t, map[[2]string]int64{
		{outcomeRetried, "InviteeOrGuestCancelled"}: 2, {outcomeFailed, "InviteeOrGuestCancelled"}: 1,
	}, h.processed(t))
	logs := h.logs.String()
	assert.Contains(t, logs, "level=ERROR")
	assert.Contains(t, logs, `msg="cvent webhook work needs attention; given up"`)
	for _, id := range []string{"message_id=" + strings.ToLower(messageStub), "index=3", "deliveries=3"} {
		assert.Contains(t, logs, id, "an operator can find the delivery in Cvent's reports")
	}
	assert.NotContains(t, strings.ToLower(logs), strings.ToLower(inviteeA), "logs outlive an erasure")
}

func TestAnUnreadableItemIsDroppedWithAnAlert(t *testing.T) {
	h := runWorker(t, &fakeHandler{outcome: "reconciled"}, time.Millisecond)
	// Published through JetStream, so each item is stored before the stream
	// is checked: a core publish could find the stream still empty.
	js, err := jetstream.New(h.nc)
	require.NoError(t, err)
	for _, data := range []string{`{"type":`, `{"type":"EventModified","attendee_id":"` + strings.ToLower(inviteeA) + `"}`,
		`{"type":"InviteeOrGuestAccepted","attendee_id":"jdoe@example.com"}`} {
		_, err := js.Publish(context.Background(), SubjectPrefix+".InviteeOrGuestAccepted", []byte(data))
		require.NoError(t, err)
	}
	h.drained(t)

	assert.Empty(t, h.handler.handled())
	assert.Equal(t, map[[2]string]int64{{outcomeUnreadable, ""}: 3}, h.processed(t))
	assert.Contains(t, h.logs.String(), "level=ERROR")
	assert.NotContains(t, h.logs.String(), "jdoe", "the item is not logged")
}

// blockingHandler holds each item until its context ends.
type blockingHandler struct{ started chan struct{} }

func (h *blockingHandler) HandleWebhook(ctx context.Context, _ Item) (string, error) {
	close(h.started)
	<-ctx.Done()
	return "", ctx.Err()
}

func TestWorkStoppedByShutdownIsNotCountedAsFailed(t *testing.T) {
	js, nc, _ := newJetStream(t)
	stream := createStream(t, js)
	q, err := OpenQueue(context.Background(), nc, streamName)
	require.NoError(t, err)
	reader := sdkmetric.NewManualReader()
	h := &blockingHandler{started: make(chan struct{})}
	// The only delivery: failing it would give the item up.
	w := NewWorker(q, h, WithRetryDelays(), WithWorkerMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))))
	require.NoError(t, q.PublishAll(context.Background(), []Item{queued("InviteeOrGuestAccepted", strings.ToLower(messageStub), 0)}))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx) }()
	<-h.started

	cancel()
	<-done

	wh := &workerHarness{reader: reader}
	assert.Empty(t, wh.processed(t), "neither retried nor given up")
	info, err := stream.Info(context.Background())
	require.NoError(t, err)
	assert.Equal(t, uint64(1), info.State.Msgs, "the item waits for the next replica")

	// Its only delivery is spent, yet it is still worked and given up, not
	// stranded in the stream.
	next := &fakeHandler{failures: 100}
	nextReader := sdkmetric.NewManualReader()
	ctx, cancel = context.WithCancel(context.Background())
	done = make(chan struct{})
	go func() {
		defer close(done)
		NewWorker(q, next, WithRetryDelays(),
			WithWorkerMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(nextReader)))).Run(ctx)
	}()
	defer func() { cancel(); <-done }()
	(&workerHarness{stream: stream}).drained(t)
	assert.Len(t, next.handled(), 1)
	assert.Equal(t, map[[2]string]int64{{outcomeFailed, "InviteeOrGuestAccepted"}: 1},
		(&workerHarness{reader: nextReader}).processed(t))
}

func TestWorkWaitingToBeRetriedDoesNotHoldUpNewWork(t *testing.T) {
	// More failing items than a small pending limit would allow.
	h := runWorker(t, &fakeHandler{failBelow: 80, outcome: "reconciled"}, time.Hour)
	var failing []Item
	for i := range 80 {
		failing = append(failing, queued("InviteeOrGuestModified", strings.ToLower(messageStub), i))
	}
	h.publish(t, failing...)
	require.Eventually(t, func() bool { return len(h.handler.handled()) == 80 }, 10*time.Second, 10*time.Millisecond)

	h.publish(t, queued("InviteeOrGuestAccepted", strings.ToLower(messageStub), 100))

	require.Eventually(t, func() bool { return len(h.handler.handled()) == 81 }, 10*time.Second, 10*time.Millisecond)
}

func TestReplicasShareTheQueue(t *testing.T) {
	h := runWorker(t, &fakeHandler{outcome: "reconciled"}, time.Millisecond)
	q, err := OpenQueue(context.Background(), h.nc, streamName)
	require.NoError(t, err)
	other := &fakeHandler{outcome: "reconciled"}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); NewWorker(q, other).Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })

	var items []Item
	for i := range 20 {
		items = append(items, queued("InviteeOrGuestAccepted", strings.ToLower(messageStub), i))
	}
	h.publish(t, items...)
	h.drained(t)

	assert.Len(t, append(h.handler.handled(), other.handled()...), 20, "each item is worked once")
	assert.NotContains(t, h.logs.String(), "worker stopped")
}

func TestTheWorkerStopsWithItsContext(t *testing.T) {
	js, nc, _ := newJetStream(t)
	createStream(t, js)
	q, err := OpenQueue(context.Background(), nc, streamName)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); NewWorker(q, &fakeHandler{}).Run(ctx) }()

	cancel()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker did not stop")
	}
}
