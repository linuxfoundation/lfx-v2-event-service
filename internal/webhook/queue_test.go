// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package webhook

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const streamName = "event-cvent-webhooks"

// newJetStream starts a JetStream server and returns a connection to it and
// a JetStream client on that connection.
func newJetStream(t *testing.T) (jetstream.JetStream, *nats.Conn, *server.Server) {
	t.Helper()
	srv, err := server.NewServer(&server.Options{
		Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true,
		JetStream: true, StoreDir: t.TempDir(),
	})
	require.NoError(t, err)
	go srv.Start()
	require.True(t, srv.ReadyForConnections(5*time.Second))
	t.Cleanup(srv.Shutdown)
	nc, err := nats.Connect(srv.ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	require.NoError(t, err)
	return js, nc, srv
}

// createStream makes the stream as the Helm chart does.
func createStream(t *testing.T, js jetstream.JetStream, subjects ...string) jetstream.Stream {
	t.Helper()
	if len(subjects) == 0 {
		subjects = []string{SubjectPrefix + ".>"}
	}
	s, err := js.CreateStream(context.Background(), jetstream.StreamConfig{
		Name: streamName, Subjects: subjects, Retention: jetstream.WorkQueuePolicy,
		Storage: jetstream.FileStorage, Discard: jetstream.DiscardNew, Duplicates: time.Hour,
	})
	require.NoError(t, err)
	return s
}

func TestTheQueueNeedsItsStream(t *testing.T) {
	js, nc, _ := newJetStream(t)
	ctx := context.Background()

	_, err := OpenQueue(ctx, nc, streamName)
	require.ErrorIs(t, err, jetstream.ErrStreamNotFound, "a missing stream stops startup")

	createStream(t, js, "other.>")
	_, err = OpenQueue(ctx, nc, streamName)
	require.ErrorContains(t, err, "does not take "+SubjectPrefix+".>")
}

func TestTheQueueNeedsAStreamThatKeepsEveryItem(t *testing.T) {
	durable := jetstream.StreamConfig{Retention: jetstream.WorkQueuePolicy, Storage: jetstream.FileStorage,
		Discard: jetstream.DiscardNew}
	for name, tc := range map[string]struct {
		change  func(*jetstream.StreamConfig)
		wantErr string
	}{
		"limits retention": {func(c *jetstream.StreamConfig) { c.Retention = jetstream.LimitsPolicy }, "must be a work queue"},
		"interest":         {func(c *jetstream.StreamConfig) { c.Retention = jetstream.InterestPolicy }, "must be a work queue"},
		"memory":           {func(c *jetstream.StreamConfig) { c.Storage = jetstream.MemoryStorage }, "must use file storage"},
		"discard old":      {func(c *jetstream.StreamConfig) { c.Discard = jetstream.DiscardOld }, "must discard new"},
		"expiring":         {func(c *jetstream.StreamConfig) { c.MaxAge = 720 * time.Hour }, "must not expire messages: its max age is 720h0m0s"},
		"per-subject limit": {func(c *jetstream.StreamConfig) { c.MaxMsgsPerSubject = 1 },
			"must discard new messages at its per-subject limit"},
	} {
		t.Run(name, func(t *testing.T) {
			js, nc, _ := newJetStream(t)
			cfg := durable
			tc.change(&cfg)
			cfg.Name, cfg.Subjects = streamName, []string{SubjectPrefix + ".>"}
			_, err := js.CreateStream(context.Background(), cfg)
			require.NoError(t, err)
			_, err = OpenQueue(context.Background(), nc, streamName)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestQueuedItemsAreStoredOnceAndHoldOnlyIdentifiers(t *testing.T) {
	js, nc, _ := newJetStream(t)
	ctx := context.Background()
	stream := createStream(t, js)
	q, err := OpenQueue(ctx, nc, streamName)
	require.NoError(t, err)

	m, err := Parse(strings.NewReader(registrationBody("InviteeOrGuestAccepted",
		entryJSON(inviteeA, eventStub), entryJSON(inviteeB, eventStub))), now)
	require.NoError(t, err)
	for range 2 { // Cvent delivers the same message twice
		require.NoError(t, q.PublishAll(ctx, m.Items))
	}

	info, err := stream.Info(ctx)
	require.NoError(t, err)
	assert.EqualValues(t, 2, info.State.Msgs, "a redelivered entry is stored once")

	msg, err := stream.GetMsg(ctx, 1)
	require.NoError(t, err)
	assert.Equal(t, SubjectPrefix+".InviteeOrGuestAccepted", msg.Subject)
	assert.Equal(t, strings.ToLower(messageStub)+"/0", msg.Header.Get(jetstream.MsgIDHeader))
	assert.Contains(t, string(msg.Data), strings.ToLower(inviteeA))
	for _, v := range personalValues {
		assert.NotContains(t, strings.ToLower(string(msg.Data)), strings.ToLower(v), "only identifiers are stored")
	}
}

func TestItemsWithoutAMessageIDAreAllStored(t *testing.T) {
	js, nc, _ := newJetStream(t)
	ctx := context.Background()
	stream := createStream(t, js)
	q, err := OpenQueue(ctx, nc, streamName)
	require.NoError(t, err)

	item := Item{Type: "InviteeOrGuestModified", AttendeeID: strings.ToLower(inviteeA), EventID: strings.ToLower(eventStub)}
	require.NoError(t, q.PublishAll(ctx, []Item{item, item}))

	info, err := stream.Info(ctx)
	require.NoError(t, err)
	assert.EqualValues(t, 2, info.State.Msgs, "without Cvent's ID nothing is deduplicated; processing is idempotent")
}

func TestAPublishFailsWhenJetStreamDoesNotAcknowledge(t *testing.T) {
	js, nc, srv := newJetStream(t)
	ctx := context.Background()
	createStream(t, js)
	q, err := OpenQueue(ctx, nc, streamName)
	require.NoError(t, err)

	srv.Shutdown()
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	assert.Error(t, q.PublishAll(ctx, []Item{{Type: "InviteeOrGuestAccepted", AttendeeID: "a", EventID: "e"}}))
}

func TestAFullStreamRefusesNewWork(t *testing.T) {
	js, nc, _ := newJetStream(t)
	ctx := context.Background()
	_, err := js.CreateStream(ctx, jetstream.StreamConfig{
		Name: streamName, Subjects: []string{SubjectPrefix + ".>"}, Retention: jetstream.WorkQueuePolicy,
		Discard: jetstream.DiscardNew, MaxMsgs: 1,
	})
	require.NoError(t, err)
	q, err := OpenQueue(ctx, nc, streamName)
	require.NoError(t, err)

	err = q.PublishAll(ctx, []Item{
		{Type: "InviteeOrGuestAccepted", MessageID: "m-1", Index: 0, AttendeeID: "a", EventID: "e"},
		{Type: "InviteeOrGuestAccepted", MessageID: "m-1", Index: 1, AttendeeID: "b", EventID: "e"},
	})
	assert.Error(t, err, "the item JetStream refuses fails the handoff, so the delivery is not acknowledged")
}

func TestAMessageWithManyEntriesIsStoredWhole(t *testing.T) {
	js, nc, _ := newJetStream(t)
	ctx := context.Background()
	stream := createStream(t, js)
	q, err := OpenQueue(ctx, nc, streamName)
	require.NoError(t, err)

	n := 2*publishWindow + 3
	items := make([]Item, n)
	for i := range items {
		items[i] = Item{Type: "AttendeeManualSynced", MessageID: "m-1", Index: i, AttendeeID: "a", EventID: "e"}
	}
	ctx, cancel := context.WithTimeout(ctx, handOffTimeout)
	defer cancel()
	require.NoError(t, q.PublishAll(ctx, items))
	require.NoError(t, q.PublishAll(ctx, items), "a redelivery")

	info, err := stream.Info(ctx)
	require.NoError(t, err)
	assert.EqualValues(t, n, info.State.Msgs, "every window is acknowledged, each entry stored once")
}

func TestAPublishWhoseAckNeverComesIsReleased(t *testing.T) {
	js, nc, _ := newJetStream(t)
	ctx := context.Background()
	createStream(t, js)
	q, err := OpenQueue(ctx, nc, streamName, WithAckTimeout(200*time.Millisecond))
	require.NoError(t, err)

	// The stream goes, and something takes its subject without answering:
	// the connection stays up, but no acknowledgement comes.
	require.NoError(t, js.DeleteStream(ctx, streamName))
	sub, err := nc.Subscribe(SubjectPrefix+".>", func(*nats.Msg) {})
	require.NoError(t, err)

	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	start := time.Now()
	err = q.PublishAll(waitCtx, []Item{{Type: "InviteeOrGuestAccepted", AttendeeID: "a", EventID: "e"}})
	require.ErrorIs(t, err, jetstream.ErrAsyncPublishTimeout)
	assert.Less(t, time.Since(start), 5*time.Second, "the ack timeout, not the caller's deadline, ends the wait")
	assert.Zero(t, q.js.PublishAsyncPending(), "nothing is left pending to block later deliveries")

	require.NoError(t, sub.Unsubscribe())
	createStream(t, js)
	require.NoError(t, q.PublishAll(ctx, []Item{{Type: "InviteeOrGuestAccepted", AttendeeID: "a", EventID: "e"}}),
		"deliveries succeed again once JetStream answers")
}

func TestAPerSubjectLimitThatDiscardsNewIsAccepted(t *testing.T) {
	js, nc, _ := newJetStream(t)
	ctx := context.Background()
	_, err := js.CreateStream(ctx, jetstream.StreamConfig{
		Name: streamName, Subjects: []string{SubjectPrefix + ".>"}, Retention: jetstream.WorkQueuePolicy,
		Storage: jetstream.FileStorage, Discard: jetstream.DiscardNew, MaxMsgsPerSubject: 1000,
		DiscardNewPerSubject: true,
	})
	require.NoError(t, err)
	_, err = OpenQueue(ctx, nc, streamName)
	assert.NoError(t, err)
}

// stalledQueue returns a queue whose single pending slot is taken by a
// publish no one acknowledges.
func stalledQueue(t *testing.T) *Queue {
	t.Helper()
	js, nc, _ := newJetStream(t)
	ctx := context.Background()
	createStream(t, js)
	q, err := OpenQueue(ctx, nc, streamName, WithMaxPending(1), WithAckTimeout(time.Minute))
	require.NoError(t, err)
	require.NoError(t, js.DeleteStream(ctx, streamName))
	_, err = nc.Subscribe(SubjectPrefix+".>", func(*nats.Msg) {})
	require.NoError(t, err)
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	require.Error(t, q.PublishAll(short, []Item{{Type: "InviteeOrGuestAccepted", AttendeeID: "a", EventID: "e"}}))
	require.Equal(t, 1, q.js.PublishAsyncPending(), "the slot stays taken")
	return q
}

func TestAPublishWaitingForASlotStopsAtTheDeadline(t *testing.T) {
	q := stalledQueue(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := q.PublishAll(ctx, []Item{{Type: "InviteeOrGuestAccepted", AttendeeID: "b", EventID: "e"}})

	require.ErrorIs(t, err, jetstream.ErrTooManyStalledMsgs, "it waited for a slot")
	assert.Less(t, time.Since(start), 150*time.Millisecond,
		"the wait for a slot is bounded by the deadline, not the client's 200 ms stall wait")
}

func TestNothingIsPublishedPastTheDeadline(t *testing.T) {
	js, nc, _ := newJetStream(t)
	stream := createStream(t, js)
	q, err := OpenQueue(context.Background(), nc, streamName)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	require.ErrorIs(t, q.PublishAll(ctx, []Item{{Type: "InviteeOrGuestAccepted", AttendeeID: "a", EventID: "e"}}),
		context.Canceled)

	info, err := stream.Info(context.Background())
	require.NoError(t, err)
	assert.Zero(t, info.State.Msgs)
}
