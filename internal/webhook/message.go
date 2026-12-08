// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package webhook receives Cvent webhook messages and durably hands off the
// minimum needed to re-read Cvent: the message type, its ID and time, and the
// attendee and event IDs of each entry. Nothing else in a message, such as
// answers or contact details, is kept or logged.
package webhook

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

// Registration message types: a registration made, changed, cancelled,
// checked in or marked a no-show, substituted, or sent again by a manual
// sync. Each entry names
// its attendee (inviteeStub, the REST attendee ID) and event (eventStub).
var registrationTypes = map[string]bool{
	"InviteeOrGuestAccepted":              true,
	"InviteeOrGuestModified":              true,
	"InviteeOrGuestCancelled":             true,
	"InviteeOrGuestMarkedAsParticipant":   true,
	"InviteeOrGuestUnmarkedAsParticipant": true,
	"InviteeSubstitutedInAnEvent":         true,
	"AttendeeManualSynced":                true,
}

// maxTypeLength bounds a message type: Cvent's are short words.
const maxTypeLength = 64

// Errors returned for a message that cannot be handed off.
var (
	// ErrMalformed is a body that is not a Cvent webhook message.
	ErrMalformed = errors.New("not a Cvent webhook message")
	// ErrTooLarge is a body over the request size limit.
	ErrTooLarge = errors.New("webhook body too large")
	// ErrMissingIdentifier is a registration message with an entry lacking
	// a valid attendee or event ID: it cannot be re-read from Cvent.
	ErrMissingIdentifier = errors.New("registration message lacks an attendee or event ID")
)

// Item is the work handed off for one entry of a registration message. It
// holds identifiers only; the entry is re-read from Cvent when processed.
type Item struct {
	// Type is the Cvent message type, such as InviteeOrGuestAccepted.
	Type string `json:"type"`
	// MessageID is Cvent's messageStub; empty when Cvent sent none.
	MessageID string `json:"message_id,omitempty"`
	// MessageTime is when Cvent says the message was made; zero when absent
	// or invalid. It orders nothing: the entry is re-read from Cvent.
	MessageTime time.Time `json:"message_time,omitzero"`
	// Index is the entry's position in the message.
	Index int `json:"index"`
	// AttendeeID is the entry's inviteeStub, the Cvent REST attendee ID.
	AttendeeID string `json:"attendee_id"`
	// EventID is the entry's eventStub, the Cvent event ID.
	EventID string `json:"event_id"`
	// ReceivedAt is when this service received the message.
	ReceivedAt time.Time `json:"received_at"`
}

// DedupID identifies the entry across deliveries of the same message, or is
// empty when Cvent sent no valid message ID.
func (i Item) DedupID() string {
	if i.MessageID == "" {
		return ""
	}
	return fmt.Sprintf("%s/%d", i.MessageID, i.Index)
}

// Message is what is kept of a webhook message.
type Message struct {
	// Type is the message type, a plain name.
	Type string
	// MessageID is Cvent's messageStub, when it is a valid ID.
	MessageID string
	// Registration reports whether the type is a registration message,
	// whose Items are handed off.
	Registration bool
	Items        []Item
}

// envelope decodes only what is kept: every other field of the body, such
// as answers or contact details, is read past and dropped by the decoder.
type envelope struct {
	EventType   *string `json:"eventType"`
	MessageStub string  `json:"messageStub"`
	MessageTime string  `json:"messageTime"`
	Message     []entry `json:"message"`
}

type entry struct {
	InviteeStub string `json:"inviteeStub"`
	EventStub   string `json:"eventStub"`
}

// Parse reads a webhook body. For a registration message, every entry must
// name a valid attendee and event, or it fails with ErrMissingIdentifier and
// nothing is handed off. Error messages never quote the body.
func Parse(body io.Reader, now time.Time) (*Message, error) {
	var env envelope
	dec := json.NewDecoder(body)
	if err := dec.Decode(&env); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, ErrTooLarge
		}
		return nil, ErrMalformed
	}
	// Trailing data is read too, so an oversized body is always reported.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, ErrTooLarge
		}
		return nil, ErrMalformed
	}
	if env.EventType == nil {
		return nil, ErrMalformed
	}
	// A type that is not a plain name is not one of Cvent's: the delivery
	// is refused, so it is alerted on, rather than ignored.
	if !plainName(*env.EventType) {
		return nil, ErrMalformed
	}
	m := &Message{Type: *env.EventType}
	if validID(env.MessageStub) {
		m.MessageID = strings.ToLower(env.MessageStub)
	}
	m.Registration = registrationTypes[m.Type]
	if !m.Registration {
		return m, nil
	}
	if len(env.Message) == 0 {
		return m, ErrMissingIdentifier
	}
	// An absent or invalid time parses as the zero time.
	sent, _ := time.Parse(time.RFC3339Nano, env.MessageTime)
	for i, e := range env.Message {
		if !validID(e.InviteeStub) || !validID(e.EventStub) {
			return m, ErrMissingIdentifier
		}
		m.Items = append(m.Items, Item{
			Type:        m.Type,
			MessageID:   m.MessageID,
			MessageTime: sent.UTC(),
			Index:       i,
			AttendeeID:  strings.ToLower(e.InviteeStub),
			EventID:     strings.ToLower(e.EventStub),
			ReceivedAt:  now.UTC(),
		})
	}
	return m, nil
}

// nilID is the ID Cvent sends in place of one it does not have.
const nilID = "00000000-0000-0000-0000-000000000000"

func validID(id string) bool {
	return cvent.IsID(id) && id != nilID
}

// plainName reports whether t is a plain name, safe to log and to use in a
// subject: every message type Cvent documents is one.
func plainName(t string) bool {
	if t == "" || len(t) > maxTypeLength {
		return false
	}
	for _, r := range t {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}
