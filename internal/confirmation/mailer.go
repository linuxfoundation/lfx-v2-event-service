// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package confirmation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/nats-io/nats.go"
)

// The email service's request/reply subjects (lfx-v2-email-service pkg/api).
const (
	SendSubject   = "lfx.email-service.send_email"
	StatusSubject = "lfx.email-service.get_email_status"
	// SendTimeout is how long a send waits for the email service's reply. It
	// must outlast the service's SMTP timeout (30 s), or a send still in
	// progress is taken as lost; the email service has no way to stop it.
	SendTimeout = 45 * time.Second
	// StatusTimeout is how long a status query waits.
	StatusTimeout = 10 * time.Second
)

var (
	// ErrRefused means the email service answered that it did not send the
	// email, such as for a from address it does not allow or a failed SMTP
	// delivery.
	ErrRefused = errors.New("email refused by the email service")
	// ErrNotDelivered means the request reached no email service, so nothing
	// was sent.
	ErrNotDelivered = errors.New("no email service answered")
)

// Message is one email to send. GroupID identifies the email to the email
// service, which records it under that ID once sent.
type Message struct {
	To, Subject, HTML, Text string
	From, FromName, ReplyTo string
	GroupID                 string
}

// Mailer sends emails through the email service.
type Mailer interface {
	// Send sends the message and returns the email service's ID for it,
	// empty when the service accepted it but sent nothing, as for a
	// recipient outside its allowlist. A refusal is ErrRefused; a request
	// that reached no service is ErrNotDelivered. Any other error leaves
	// the outcome unknown.
	Send(ctx context.Context, m Message) (string, error)
	// Sent reports whether the email service recorded an email sent under
	// groupID. An error means it could not be learnt.
	Sent(ctx context.Context, groupID string) (bool, error)
}

// NATSMailer is a Mailer on the email service's NATS subjects.
type NATSMailer struct {
	nc *nats.Conn
}

// NewNATSMailer returns a mailer sending over nc.
func NewNATSMailer(nc *nats.Conn) *NATSMailer {
	return &NATSMailer{nc: nc}
}

type sendRequest struct {
	To              string `json:"to"`
	Subject         string `json:"subject"`
	HTML            string `json:"html"`
	Text            string `json:"text"`
	From            string `json:"from,omitempty"`
	FromDisplayName string `json:"from_display_name,omitempty"`
	ReplyTo         string `json:"reply_to,omitempty"`
	GroupID         string `json:"group_id,omitempty"`
}

type reply struct {
	EmailID string `json:"email_id"`
	Error   string `json:"error"`
}

// Send implements Mailer.
func (m *NATSMailer) Send(ctx context.Context, msg Message) (string, error) {
	data, err := json.Marshal(sendRequest{To: msg.To, Subject: msg.Subject, HTML: msg.HTML, Text: msg.Text,
		From: msg.From, FromDisplayName: msg.FromName, ReplyTo: msg.ReplyTo, GroupID: msg.GroupID})
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrRefused, err)
	}
	ctx, cancel := context.WithTimeout(ctx, SendTimeout)
	defer cancel()
	res, err := m.nc.RequestWithContext(ctx, SendSubject, data)
	if errors.Is(err, nats.ErrNoResponders) {
		return "", ErrNotDelivered
	}
	if err != nil {
		return "", fmt.Errorf("send email: %w", err)
	}
	var r reply
	if err := json.Unmarshal(res.Data, &r); err != nil {
		return "", fmt.Errorf("send email: unreadable reply: %w", err)
	}
	if r.Error != "" {
		// The service's error replies are fixed strings that name no one.
		return "", fmt.Errorf("%w: %s", ErrRefused, r.Error)
	}
	return r.EmailID, nil
}

// Sent implements Mailer. The email service answers a group's records, which
// it writes once an email was sent, or "not found".
func (m *NATSMailer) Sent(ctx context.Context, groupID string) (bool, error) {
	data, err := json.Marshal(map[string]string{"group_id": groupID})
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, StatusTimeout)
	defer cancel()
	res, err := m.nc.RequestWithContext(ctx, StatusSubject, data)
	if err != nil {
		return false, fmt.Errorf("email status: %w", err)
	}
	return parseStatus(res.Data)
}

// parseStatus reads a group status reply: a list of the records sent, or an
// error, of which only "not found" says that none was.
func parseStatus(data []byte) (bool, error) {
	var records []json.RawMessage
	if err := json.Unmarshal(data, &records); err == nil {
		return len(records) > 0, nil
	}
	var r reply
	if err := json.Unmarshal(data, &r); err != nil {
		return false, fmt.Errorf("email status: unreadable reply: %w", err)
	}
	if r.Error == "not found" {
		return false, nil
	}
	return false, fmt.Errorf("email status: %s", r.Error)
}
