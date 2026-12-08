// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package webhook

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	messageStub = "61B429DC-5A38-4837-B165-F804FA53FEB5"
	inviteeA    = "8F4C1E7A-2B3D-4E5F-8A9B-0C1D2E3F4A5B"
	inviteeB    = "1A2B3C4D-5E6F-4A8B-9C0D-1E2F3A4B5C6D"
	eventStub   = "3D0F49A2-A362-4405-9B47-BCC00C1CEF0B"
)

// Values of a real message that must never be kept or logged.
var personalValues = []string{"jdoe@example.com", "Jane", "Quillfeather", "Vienna", "22180", "Katana", "lfid-jdoe",
	"74B1CA86-EEBB-463D-8392-EE5AB7670133", "ABC123XYZ"}

// registrationBody is shaped like Cvent's InviteeOrGuestAccepted sample:
// contact details, answers and orders around the identifiers.
func registrationBody(eventType string, entries ...string) string {
	if len(entries) == 0 {
		entries = []string{entryJSON(inviteeA, eventStub)}
	}
	return `{"eventType":"` + eventType + `","messageTime":"2026-12-08T15:36:09.463Z",` +
		`"messageStub":"` + messageStub + `","message":[` + strings.Join(entries, ",") + `]}`
}

func entryJSON(invitee, event string) string {
	return `{"contactStub":"74B1CA86-EEBB-463D-8392-EE5AB7670133","contactSourceId":"lfid-jdoe",` +
		`"isGuest":false,"email":"jdoe@example.com","firstName":"Jane","lastName":"Quillfeather","workCity":"Vienna",` +
		`"workZipcode":"22180","confirmationNumber":"ABC123XYZ","inviteeStatus":"Accepted",` +
		`"questionTags":{"975EB855-0C06-4119-AD30-C6B7CC79B3C9":"Katana"},` +
		`"orders":[{"orderNumber":"HSNJRDHKZLM","orderDetails":[{"amount":0}]}],` +
		`"inviteeStub":"` + invitee + `","eventStub":"` + event + `","eventForInvitee":{"eventTitle":"Conf"}}`
}

var now = time.Date(2026, 12, 8, 16, 0, 0, 0, time.UTC)

func TestARegistrationMessageKeepsOnlyIdentifiers(t *testing.T) {
	m, err := Parse(strings.NewReader(registrationBody("InviteeOrGuestAccepted",
		entryJSON(inviteeA, eventStub), entryJSON(inviteeB, eventStub))), now)
	require.NoError(t, err)

	assert.True(t, m.Registration)
	assert.Equal(t, strings.ToLower(messageStub), m.MessageID)
	sent := time.Date(2026, 12, 8, 15, 36, 9, 463000000, time.UTC)
	assert.Equal(t, []Item{
		{Type: "InviteeOrGuestAccepted", MessageID: strings.ToLower(messageStub), MessageTime: sent, Index: 0,
			AttendeeID: strings.ToLower(inviteeA), EventID: strings.ToLower(eventStub), ReceivedAt: now},
		{Type: "InviteeOrGuestAccepted", MessageID: strings.ToLower(messageStub), MessageTime: sent, Index: 1,
			AttendeeID: strings.ToLower(inviteeB), EventID: strings.ToLower(eventStub), ReceivedAt: now},
	}, m.Items)

	queued, err := json.Marshal(m.Items)
	require.NoError(t, err)
	for _, v := range personalValues {
		assert.NotContains(t, strings.ToLower(string(queued)), strings.ToLower(v), "only identifiers are queued")
	}
}

func TestEveryRegistrationTypeIsHandedOff(t *testing.T) {
	for _, typ := range []string{"InviteeOrGuestAccepted", "InviteeOrGuestModified", "InviteeOrGuestCancelled",
		"InviteeOrGuestMarkedAsParticipant", "InviteeOrGuestUnmarkedAsParticipant", "InviteeSubstitutedInAnEvent",
		"AttendeeManualSynced"} {
		m, err := Parse(strings.NewReader(registrationBody(typ)), now)
		require.NoError(t, err, typ)
		assert.True(t, m.Registration, typ)
		assert.Len(t, m.Items, 1, typ)
	}
}

func TestOtherMessagesAreNotHandedOff(t *testing.T) {
	for _, typ := range []string{"EventModified", "InviteeAbandonedRegistrationInAnEvent", "SessionCreated"} {
		m, err := Parse(strings.NewReader(`{"eventType":"`+typ+`","messageStub":"`+messageStub+
			`","message":[{"eventStub":"`+eventStub+`"}]}`), now)
		require.NoError(t, err, typ)
		assert.False(t, m.Registration, typ)
		assert.Empty(t, m.Items, typ)
		assert.Equal(t, typ, m.Type)
	}
}

func TestATypeThatIsNotAPlainNameIsRefused(t *testing.T) {
	for _, typ := range []string{"", "Invitee.Accepted", "Invitee Accepted", `InviteeOrGuestAccepted\n`,
		"lfx.>", strings.Repeat("a", maxTypeLength+1)} {
		m, err := Parse(strings.NewReader(registrationBody(typ)), now)
		require.ErrorIs(t, err, ErrMalformed, "%q: refused and alerted on, not ignored", typ)
		assert.Nil(t, m, "%q", typ)
	}
	m, err := Parse(strings.NewReader(registrationBody(strings.Repeat("a", maxTypeLength))), now)
	require.NoError(t, err)
	assert.Equal(t, strings.Repeat("a", maxTypeLength), m.Type, "the longest plain name is kept")
}

func TestARegistrationEntryWithoutIdentifiersIsRefusedWhole(t *testing.T) {
	for name, entries := range map[string][]string{
		"no attendee":        {entryJSON("", eventStub)},
		"no event":           {entryJSON(inviteeA, "")},
		"nil attendee":       {entryJSON(nilID, eventStub)},
		"nil event":          {entryJSON(inviteeA, nilID)},
		"attendee not an ID": {entryJSON("jdoe@example.com", eventStub)},
		"second entry":       {entryJSON(inviteeA, eventStub), entryJSON("", eventStub)},
	} {
		m, err := Parse(strings.NewReader(registrationBody("InviteeOrGuestCancelled", entries...)), now)
		require.ErrorIs(t, err, ErrMissingIdentifier, name)
		require.NotNil(t, m, name)
		assert.Equal(t, "InviteeOrGuestCancelled", m.Type, "the type is kept for the alert: %s", name)
	}

	m, err := Parse(strings.NewReader(`{"eventType":"InviteeOrGuestAccepted","message":[]}`), now)
	require.ErrorIs(t, err, ErrMissingIdentifier, "a registration message with no entries")
	assert.Equal(t, "InviteeOrGuestAccepted", m.Type)
}

func TestAMessageWithoutAValidStubIsStillHandedOffWithoutDedup(t *testing.T) {
	for _, stub := range []string{`"messageStub":"",`, ``, `"messageStub":"not-an-id",`, `"messageStub":"` + nilID + `",`} {
		m, err := Parse(strings.NewReader(`{"eventType":"InviteeOrGuestModified",`+stub+
			`"message":[`+entryJSON(inviteeA, eventStub)+`]}`), now)
		require.NoError(t, err, stub)
		require.Len(t, m.Items, 1)
		assert.Empty(t, m.Items[0].MessageID)
		assert.Empty(t, m.Items[0].DedupID(), "no ID is invented: %s", stub)
		assert.True(t, m.Items[0].MessageTime.IsZero(), "an absent time stays zero")
	}
}

func TestDedupIDNamesTheMessageAndEntry(t *testing.T) {
	assert.Equal(t, "m-1/0", Item{MessageID: "m-1"}.DedupID())
	assert.Equal(t, "m-1/2", Item{MessageID: "m-1", Index: 2}.DedupID())
}

func TestAMalformedBodyIsRefused(t *testing.T) {
	for name, body := range map[string]string{
		"empty":         ``,
		"not JSON":      `eventType=InviteeOrGuestAccepted`,
		"no type":       `{"messageStub":"` + messageStub + `","message":[]}`,
		"type a number": `{"eventType":1}`,
		"message a map": `{"eventType":"InviteeOrGuestAccepted","message":{}}`,
		"trailing data": registrationBody("InviteeOrGuestAccepted") + `{}`,
		"cut short":     registrationBody("InviteeOrGuestAccepted")[:60],
	} {
		m, err := Parse(strings.NewReader(body), now)
		assert.ErrorIs(t, err, ErrMalformed, name)
		assert.Nil(t, m, name)
	}
}

func TestAnOversizedBodyIsReportedAsTooLarge(t *testing.T) {
	big := registrationBody("InviteeOrGuestAccepted")
	for name, limit := range map[string]int64{
		"inside the message": int64(len(big) / 2),
		"in trailing data":   int64(len(big) + 1),
	} {
		body := big
		if name == "in trailing data" {
			body += strings.Repeat(" ", 10) + "{}"
		}
		rec := httptest.NewRecorder()
		r := http.MaxBytesReader(rec, readCloser{strings.NewReader(body)}, limit)
		_, err := Parse(r, now)
		assert.ErrorIs(t, err, ErrTooLarge, name)
	}
}

type readCloser struct{ *strings.Reader }

func (readCloser) Close() error { return nil }
