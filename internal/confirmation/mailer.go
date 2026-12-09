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

const (
	// SendSubject is the email service's send request/reply subject
	// (lfx-v2-email-service pkg/api).
	SendSubject = "lfx.email-service.send_email"
	// SendTimeout is how long a send waits for the email service's reply. It
	// outlasts the service's SMTP timeout (30 s), so a reply that is still
	// coming is not taken as lost.
	SendTimeout = 45 * time.Second
)

var (
	// ErrRefused means the email service refused the email before sending
	// it, so it was certainly not sent.
	ErrRefused = errors.New("email refused by the email service")
	// ErrNotDelivered means the request reached no email service, so nothing
	// was sent.
	ErrNotDelivered = errors.New("no email service answered")
)

// refusals are the email service's error replies given before it sends, or
// when the mail server refused the message (lfx-v2-email-service
// send_email_handler.go). Any other error, such as "email delivery failed",
// which an SMTP timeout also gives while the send may still complete, leaves
// the outcome unknown.
var refusals = map[string]bool{
	"invalid request payload":                  true,
	"to, subject, html, and text are required": true,
	"to address too long":                      true,
	"from address too long":                    true,
	"reply_to address too long":                true,
	"subject too long":                         true,
	"from_display_name too long":               true,
	"invalid from address":                     true,
	"from address domain not allowed":          true,
	"invalid reply_to address":                 true,
	"reply_to address domain not allowed":      true,
	"sending throttled":                        true,
}

// unsureErrors are the email service's other known error replies, after
// which the email may have been sent. A reply outside both lists is not
// repeated in logs, in case it is not a fixed string.
var unsureErrors = map[string]bool{
	"email delivery failed": true,
	"internal error":        true,
}

// Message is one email to send.
type Message struct {
	To, Subject, HTML, Text string
	From, FromName, ReplyTo string
}

// Mailer sends emails through the email service.
type Mailer interface {
	// Send sends the message and returns the email service's ID for it,
	// empty when the service accepted it but sent nothing, as for a
	// recipient outside its allowlist. ErrRefused and ErrNotDelivered mean
	// it was not sent; any other error leaves the outcome unknown.
	Send(ctx context.Context, m Message) (string, error)
}

// NATSMailer is a Mailer on the email service's NATS subject.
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
}

type reply struct {
	EmailID string `json:"email_id"`
	Error   string `json:"error"`
}

// Send implements Mailer.
func (m *NATSMailer) Send(ctx context.Context, msg Message) (string, error) {
	data, err := json.Marshal(sendRequest{To: msg.To, Subject: msg.Subject, HTML: msg.HTML, Text: msg.Text,
		From: msg.From, FromDisplayName: msg.FromName, ReplyTo: msg.ReplyTo})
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
	// The service's known error replies are fixed strings that name no one.
	switch {
	case r.Error == "":
		return r.EmailID, nil
	case refusals[r.Error]:
		return "", fmt.Errorf("%w: %s", ErrRefused, r.Error)
	case unsureErrors[r.Error]:
		return "", fmt.Errorf("send email: %s", r.Error)
	default:
		return "", errors.New("send email: unrecognized error reply")
	}
}
