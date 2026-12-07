// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
)

// Errors returned when an event cannot be registered for natively.
var (
	ErrRegistrationDisabled = errors.New("native registration is disabled")
	ErrEventNotConfigured   = errors.New("event is not configured for native registration")
	ErrEventNotEnabled      = errors.New("event is not enabled for native registration")
)

// Eligibility says who may register for an approved ticket.
type Eligibility string

const (
	// EligibilityPublic tickets may be offered to any signed-in user.
	EligibilityPublic Eligibility = "public"
	// EligibilityEntitled tickets need an approved, authoritative
	// entitlement verifier. None is approved yet, so they are never offered.
	EligibilityEntitled Eligibility = "entitled"
)

// Ticket is a ticket the operators approved for native registration on an
// event. Approval does not establish that the ticket is free or that a person
// is eligible for it; both are checked against Cvent when registering.
type Ticket struct {
	RegistrationTypeID string      `json:"registration_type_id"`
	AdmissionItemID    string      `json:"admission_item_id"`
	Eligibility        Eligibility `json:"eligibility"`
}

// EventRegistration holds one event's native registration settings.
type EventRegistration struct {
	Enabled      bool     `json:"enabled"`
	CventEventID string   `json:"cvent_event_id"`
	Tickets      []Ticket `json:"tickets"`
	// FallbackURL is the operator-provided Cvent registration page offered when
	// the event cannot be registered for natively. It is never constructed.
	FallbackURL string `json:"fallback_url,omitempty"`
}

// Registrations holds the native registration settings of every configured
// event, keyed by LFX event UID, behind the global switch.
type Registrations struct {
	enabled bool
	events  map[string]EventRegistration
}

// ParseRegistrations validates the per-event settings. raw is a JSON object
// keyed by LFX event UID; an empty string means no events are configured.
func ParseRegistrations(enabled bool, raw string) (*Registrations, error) {
	events := map[string]EventRegistration{}
	if strings.TrimSpace(raw) != "" {
		dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&events); err != nil {
			return nil, fmt.Errorf("invalid event registration config: %w", err)
		}
		if _, err := dec.Token(); !errors.Is(err, io.EOF) {
			return nil, errors.New("invalid event registration config: trailing data")
		}
	}
	for uid, event := range events {
		if err := validateEvent(uid, event); err != nil {
			return nil, err
		}
	}
	return &Registrations{enabled: enabled, events: events}, nil
}

func validateEvent(uid string, event EventRegistration) error {
	if strings.TrimSpace(uid) == "" {
		return errors.New("event registration config: empty event UID")
	}
	if event.FallbackURL != "" {
		if err := validateHTTPSURL(event.FallbackURL); err != nil {
			return fmt.Errorf("event %s: fallback_url: %w", uid, err)
		}
	}
	if !event.Enabled {
		return nil
	}
	if strings.TrimSpace(event.CventEventID) == "" {
		return fmt.Errorf("event %s: cvent_event_id is required when enabled", uid)
	}
	if len(event.Tickets) == 0 {
		return fmt.Errorf("event %s: at least one ticket is required when enabled", uid)
	}
	seen := map[[2]string]bool{}
	for _, ticket := range event.Tickets {
		if strings.TrimSpace(ticket.RegistrationTypeID) == "" || strings.TrimSpace(ticket.AdmissionItemID) == "" {
			return fmt.Errorf("event %s: tickets need registration_type_id and admission_item_id", uid)
		}
		if ticket.Eligibility != EligibilityPublic && ticket.Eligibility != EligibilityEntitled {
			return fmt.Errorf("event %s: ticket eligibility must be %q or %q", uid, EligibilityPublic, EligibilityEntitled)
		}
		key := [2]string{strings.ToLower(ticket.RegistrationTypeID), strings.ToLower(ticket.AdmissionItemID)}
		if seen[key] {
			return fmt.Errorf("event %s: duplicate ticket", uid)
		}
		seen[key] = true
	}
	return nil
}

// Enabled reports whether the global native-registration switch is on.
func (r *Registrations) Enabled() bool {
	return r.enabled
}

// Native returns the settings of an event that may be registered for natively:
// the global switch is on and the event is configured and enabled.
func (r *Registrations) Native(eventUID string) (EventRegistration, error) {
	if !r.enabled {
		return EventRegistration{}, ErrRegistrationDisabled
	}
	event, ok := r.events[eventUID]
	if !ok {
		return EventRegistration{}, ErrEventNotConfigured
	}
	if !event.Enabled {
		return EventRegistration{}, ErrEventNotEnabled
	}
	event.Tickets = slices.Clone(event.Tickets)
	return event, nil
}

// CventEventID returns the Cvent event of a configured event, whether or not
// native registration is on for it, so attempts already recorded can still be
// reconciled after it is switched off.
func (r *Registrations) CventEventID(eventUID string) (string, bool) {
	event, ok := r.events[eventUID]
	if !ok || event.CventEventID == "" {
		return "", false
	}
	return event.CventEventID, true
}

// FallbackURL returns the event's configured Cvent registration page, if any.
func (r *Registrations) FallbackURL(eventUID string) (string, bool) {
	event, ok := r.events[eventUID]
	if !ok || event.FallbackURL == "" {
		return "", false
	}
	return event.FallbackURL, true
}

func validateHTTPURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("must be an absolute http or https URL")
	}
	return nil
}

func validateHTTPSURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.Scheme != "https" || u.Host == "" || u.User != nil {
		return errors.New("must be an absolute https URL without credentials")
	}
	return nil
}
