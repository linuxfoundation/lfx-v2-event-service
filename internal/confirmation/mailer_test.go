// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package confirmation

import (
	"context"
	"encoding/json"
	"strings"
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
	got := answer(t, nc, SendSubject, `{"email_id":"email-1","group_id":"reg-1"}`)

	id, err := NewNATSMailer(nc).Send(context.Background(), Message{To: "a@example.com", Subject: "S",
		HTML: "<p>H</p>", Text: "T", From: "f@example.org", FromName: "F", ReplyTo: "r@example.org", GroupID: "reg-1"})

	require.NoError(t, err)
	assert.Equal(t, "email-1", id)
	var req map[string]string
	require.NoError(t, json.Unmarshal(<-got, &req))
	assert.Equal(t, map[string]string{"to": "a@example.com", "subject": "S", "html": "<p>H</p>", "text": "T",
		"from": "f@example.org", "from_display_name": "F", "reply_to": "r@example.org", "group_id": "reg-1"}, req)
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
		known   bool
	}{
		{name: "suppressed", reply: `{"email_id":"","group_id":"reg-1"}`, known: true},
		{name: "refused", reply: `{"error":"from address domain not allowed"}`, refused: true},
		{name: "unreadable", reply: `not json`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nc := connect(t)
			answer(t, nc, SendSubject, tt.reply)

			id, err := NewNATSMailer(nc).Send(context.Background(), Message{GroupID: "reg-1"})

			assert.Equal(t, tt.id, id)
			assert.Equal(t, tt.refused, err != nil && strings.Contains(err.Error(), ErrRefused.Error()))
			assert.Equal(t, tt.known, err == nil)
			if tt.refused {
				assert.ErrorIs(t, err, ErrRefused)
				assert.ErrorContains(t, err, "from address domain not allowed")
			}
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

func TestTheMailerLooksUpAGroup(t *testing.T) {
	tests := []struct {
		name  string
		reply string
		sent  bool
		err   bool
	}{
		{name: "sent", reply: `[{"email_id":"email-1","group_id":"reg-1"}]`, sent: true},
		{name: "none listed", reply: `[]`},
		{name: "not found", reply: `{"error":"not found"}`},
		{name: "failed", reply: `{"error":"internal error"}`, err: true},
		{name: "no error named", reply: `{}`, err: true},
		{name: "unreadable", reply: `nope`, err: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nc := connect(t)
			got := answer(t, nc, StatusSubject, tt.reply)

			sent, err := NewNATSMailer(nc).Sent(context.Background(), "reg-1")

			assert.Equal(t, tt.sent, sent)
			assert.Equal(t, tt.err, err != nil, err)
			assert.JSONEq(t, `{"group_id":"reg-1"}`, string(<-got))
		})
	}
}

func TestALookupNoServiceAnsweredFails(t *testing.T) {
	nc := connect(t)

	_, err := NewNATSMailer(nc).Sent(context.Background(), "reg-1")

	require.Error(t, err, "without the email service's records, a send cannot be ruled out")
}
