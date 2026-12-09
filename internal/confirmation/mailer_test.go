// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package confirmation

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func connect(t *testing.T) *nats.Conn {
	t.Helper()
	srv, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true})
	require.NoError(t, err)
	go srv.Start()
	require.True(t, srv.ReadyForConnections(5*time.Second))
	t.Cleanup(srv.Shutdown)
	nc, err := nats.Connect(srv.ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	return nc
}

// answer serves subject with a fixed reply, recording the requests.
func answer(t *testing.T, nc *nats.Conn, subject, reply string) chan []byte {
	t.Helper()
	got := make(chan []byte, 4)
	sub, err := nc.Subscribe(subject, func(m *nats.Msg) {
		got <- m.Data
		_ = m.Respond([]byte(reply))
	})
	require.NoError(t, err)
	require.NoError(t, nc.Flush())
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	return got
}

func TestTheMailerSendsTheEmailServiceRequest(t *testing.T) {
	nc := connect(t)
	got := answer(t, nc, SendSubject, `{"email_id":"email-1","group_id":"grp_0123"}`)

	id, err := NewNATSMailer(nc).Send(context.Background(), Message{To: "a@example.com", Subject: "S",
		HTML: "<p>H</p>", Text: "T", From: "f@example.org", FromName: "F", ReplyTo: "r@example.org"})

	require.NoError(t, err)
	assert.Equal(t, "email-1", id)
	var req map[string]string
	require.NoError(t, json.Unmarshal(<-got, &req))
	assert.Equal(t, map[string]string{"to": "a@example.com", "subject": "S", "html": "<p>H</p>", "text": "T",
		"from": "f@example.org", "from_display_name": "F", "reply_to": "r@example.org"}, req,
		"no group_id: the email service accepts only groups it issued")
}

func TestTheMailerLeavesTheDefaultSenderToTheEmailService(t *testing.T) {
	nc := connect(t)
	got := answer(t, nc, SendSubject, `{"email_id":"email-1"}`)

	_, err := NewNATSMailer(nc).Send(context.Background(), Message{To: "a@example.com", Subject: "S", HTML: "H", Text: "T"})

	require.NoError(t, err)
	body := string(<-got)
	for _, key := range []string{"from", "from_display_name", "reply_to", "group_id"} {
		assert.NotContains(t, body, `"`+key+`"`)
	}
}

func TestTheMailerSendOutcomes(t *testing.T) {
	tests := []struct {
		name    string
		reply   string
		id      string
		refused bool
		unknown bool
	}{
		{name: "sent", reply: `{"email_id":"email-1","group_id":"grp_1"}`, id: "email-1"},
		{name: "suppressed", reply: `{"email_id":"","group_id":""}`},
		{name: "refused before sending", reply: `{"error":"from address domain not allowed"}`, refused: true},
		{name: "throttled by the mail server", reply: `{"error":"sending throttled"}`, refused: true},
		{name: "a delivery error may have sent it", reply: `{"error":"email delivery failed"}`, unknown: true},
		{name: "an error not known to come before sending", reply: `{"error":"internal error"}`, unknown: true},
		{name: "unreadable", reply: `not json`, unknown: true},
		{name: "an unrecognized error", reply: `{"error":"bounced for jane@example.com"}`, unknown: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nc := connect(t)
			answer(t, nc, SendSubject, tt.reply)

			id, err := NewNATSMailer(nc).Send(context.Background(), Message{})

			assert.Equal(t, tt.id, id)
			assert.Equal(t, tt.refused, errors.Is(err, ErrRefused))
			assert.Equal(t, tt.unknown, err != nil && !errors.Is(err, ErrRefused))
		})
	}
}

func TestASendNoServiceAnsweredIsNotDelivered(t *testing.T) {
	nc := connect(t)

	_, err := NewNATSMailer(nc).Send(context.Background(), Message{})

	require.ErrorIs(t, err, ErrNotDelivered)
}

func TestASendWithoutAReplyIsOfUnknownOutcome(t *testing.T) {
	nc := connect(t)
	sub, err := nc.Subscribe(SendSubject, func(*nats.Msg) {})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	require.NoError(t, nc.Flush())
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	_, err = NewNATSMailer(nc).Send(ctx, Message{})

	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrRefused)
	assert.NotErrorIs(t, err, ErrNotDelivered)
}

func TestAnUnrecognizedErrorReplyIsNotRepeated(t *testing.T) {
	nc := connect(t)
	answer(t, nc, SendSubject, `{"error":"bounced for jane@example.com"}`)

	_, err := NewNATSMailer(nc).Send(context.Background(), Message{})

	require.Error(t, err)
	assert.NotContains(t, err.Error(), "jane@example.com")
	_, err = func() (string, error) {
		nc := connect(t)
		answer(t, nc, SendSubject, `{"error":"email delivery failed"}`)
		return NewNATSMailer(nc).Send(context.Background(), Message{})
	}()
	assert.ErrorContains(t, err, "email delivery failed", "a known reply is kept")
}
