// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const eventsJSON = `{
  "enabled-event": {
    "enabled": true,
    "cvent_event_id": "cvent-1",
    "tickets": [{"registration_type_id": "type-1", "admission_item_id": "item-1", "eligibility": "public"}],
    "fallback_url": "https://cvent.example.com/register"
  },
  "disabled-event": {
    "enabled": false,
    "fallback_url": "https://cvent.example.com/other"
  }
}`

func TestNativeRegistrationGate(t *testing.T) {
	on, err := ParseRegistrations(true, eventsJSON)
	require.NoError(t, err)
	off, err := ParseRegistrations(false, eventsJSON)
	require.NoError(t, err)

	tests := []struct {
		name    string
		regs    *Registrations
		event   string
		wantErr error
	}{
		{name: "enabled event", regs: on, event: "enabled-event"},
		{name: "global switch off", regs: off, event: "enabled-event", wantErr: ErrRegistrationDisabled},
		{name: "unconfigured event", regs: on, event: "unknown-event", wantErr: ErrEventNotConfigured},
		{name: "disabled event", regs: on, event: "disabled-event", wantErr: ErrEventNotEnabled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			event, err := tt.regs.Native(tt.event)
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "cvent-1", event.CventEventID)
			assert.Equal(t, []Ticket{{RegistrationTypeID: "type-1", AdmissionItemID: "item-1", Eligibility: EligibilityPublic}}, event.Tickets)
		})
	}
}

func TestNativeReturnsCopyOfTickets(t *testing.T) {
	regs, err := ParseRegistrations(true, eventsJSON)
	require.NoError(t, err)

	event, err := regs.Native("enabled-event")
	require.NoError(t, err)
	event.Tickets[0].AdmissionItemID = "changed"

	again, err := regs.Native("enabled-event")
	require.NoError(t, err)
	assert.Equal(t, "item-1", again.Tickets[0].AdmissionItemID)
}

func TestFallbackURLIsOnlyTheConfiguredValue(t *testing.T) {
	regs, err := ParseRegistrations(false, eventsJSON)
	require.NoError(t, err)

	url, ok := regs.FallbackURL("disabled-event")
	assert.True(t, ok)
	assert.Equal(t, "https://cvent.example.com/other", url)

	_, ok = regs.FallbackURL("unknown-event")
	assert.False(t, ok, "no fallback is invented for an unconfigured event")
}

func TestCventEventIDIgnoresTheSwitches(t *testing.T) {
	off, err := ParseRegistrations(false, eventsJSON)
	require.NoError(t, err)

	id, ok := off.CventEventID("enabled-event")
	assert.True(t, ok, "attempts already recorded are reconciled after registration is switched off")
	assert.Equal(t, "cvent-1", id)
	_, ok = off.CventEventID("unknown-event")
	assert.False(t, ok)
}

func TestParseRegistrationsRejectsInvalidEvents(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		wantErr string
	}{
		{
			name:    "unknown field",
			raw:     `{"e": {"enabled": false, "required": true}}`,
			wantErr: "unknown field",
		},
		{
			name:    "enabled without Cvent event",
			raw:     `{"e": {"enabled": true, "tickets": [{"registration_type_id": "t", "admission_item_id": "i", "eligibility": "public"}]}}`,
			wantErr: "cvent_event_id is required",
		},
		{
			name:    "enabled without tickets",
			raw:     `{"e": {"enabled": true, "cvent_event_id": "c"}}`,
			wantErr: "at least one ticket",
		},
		{
			name:    "incomplete ticket",
			raw:     `{"e": {"enabled": true, "cvent_event_id": "c", "tickets": [{"admission_item_id": "i"}]}}`,
			wantErr: "registration_type_id and admission_item_id",
		},
		{
			name: "duplicate ticket",
			raw: `{"e": {"enabled": true, "cvent_event_id": "c", "tickets": [
				{"registration_type_id": "t", "admission_item_id": "i", "eligibility": "public"},
				{"registration_type_id": "t", "admission_item_id": "i", "eligibility": "public"}]}}`,
			wantErr: "duplicate ticket",
		},
		{
			name: "same ticket with another eligibility or case",
			raw: `{"e": {"enabled": true, "cvent_event_id": "c", "tickets": [
				{"registration_type_id": "t", "admission_item_id": "i", "eligibility": "public"},
				{"registration_type_id": "T", "admission_item_id": "I", "eligibility": "entitled"}]}}`,
			wantErr: "duplicate ticket",
		},
		{
			name:    "ticket without eligibility",
			raw:     `{"e": {"enabled": true, "cvent_event_id": "c", "tickets": [{"registration_type_id": "t", "admission_item_id": "i"}]}}`,
			wantErr: "eligibility must be",
		},
		{
			name:    "unknown eligibility",
			raw:     `{"e": {"enabled": true, "cvent_event_id": "c", "tickets": [{"registration_type_id": "t", "admission_item_id": "i", "eligibility": "member"}]}}`,
			wantErr: "eligibility must be",
		},
		{
			name:    "plain-HTTP fallback",
			raw:     `{"e": {"enabled": false, "fallback_url": "http://cvent.example.com"}}`,
			wantErr: "fallback_url",
		},
		{
			name:    "relative fallback",
			raw:     `{"e": {"enabled": false, "fallback_url": "/register"}}`,
			wantErr: "fallback_url",
		},
		{
			name:    "empty event UID",
			raw:     `{"": {"enabled": false}}`,
			wantErr: "empty event UID",
		},
		{
			name:    "trailing data",
			raw:     `{} {}`,
			wantErr: "trailing data",
		},
		{
			name:    "stray closing bracket",
			raw:     `{}]`,
			wantErr: "trailing data",
		},
		{
			name:    "stray closing brace",
			raw:     `{} }`,
			wantErr: "trailing data",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseRegistrations(true, tt.raw)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}
