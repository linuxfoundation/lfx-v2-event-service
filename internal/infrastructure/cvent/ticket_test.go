// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package cvent

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTicketNameIsTheTicketPicked(t *testing.T) {
	for _, tc := range []struct {
		name, regType, item, want string
	}{
		{"the registration type, as the form names it", "Attendee", "Event Registration", "Attendee"},
		{"trimmed", "  Attendee ", "Event Registration", "Attendee"},
		{"the admission item when the type has no name", "", " Event Registration ", "Event Registration"},
		{"the admission item when the type name is blank", "  ", "Event Registration", "Event Registration"},
		{"empty when neither is named", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := Attendee{RegistrationTypeName: tc.regType, AdmissionItemName: tc.item}
			assert.Equal(t, tc.want, a.TicketName())
		})
	}
}
