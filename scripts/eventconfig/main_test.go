// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
)

const (
	cventEventID = "6b0e14bf-42c2-4621-a35c-9d0b3eeb8042"
	attendee     = "50221cf5-5496-4c34-9ec0-3b52b1bf1204"
	sponsor      = "d72be681-6c46-43f9-92c2-523a71656f46"
	staff        = "e661b8c1-9503-4067-b1b9-4db003fdfcf9"
	item         = "b293b391-7fa0-46b9-bd66-01d3e0b2814d"
	consent      = "e349e28a-1251-4817-99a3-2295b702d28d"
)

func testSurvey() *registration.Survey {
	ticket := func(id, name string, r registration.Reason) registration.SurveyTicket {
		return registration.SurveyTicket{RegistrationType: cvent.RegistrationType{ID: id, Name: name},
			AdmissionItem: cvent.AdmissionItem{ID: item, Name: "Event Registration"}, Reason: r}
	}
	free := ticket(attendee, "Attendee", "")
	free.Fee = registration.Fee{Currency: "USD"}
	paid := ticket(sponsor, "Sponsor", registration.ReasonNotFree)
	paid.Paid = []cvent.FeeItem{{Amount: 10, Currency: "USD"}}
	paid.Price, paid.PriceShown = registration.Fee{AmountMinor: 1000, Currency: "USD"}, true
	return &registration.Survey{
		Event: &cvent.Event{ID: cventEventID, Name: "Test\nevent: # not YAML", Status: "Active",
			StartDate: "2027-12-01T17:00:00.000Z", EndDate: "2027-12-03T02:00:00.000Z"},
		Tickets: []registration.SurveyTicket{
			ticket(cvent.DefaultRegistrationTypeID, "", registration.ReasonUnsupportedTicket),
			free, paid, ticket(staff, "Project Staff", registration.ReasonUnsupportedTicket),
		},
		Questions: []registration.SurveyQuestion{
			{Question: cvent.Question{ID: consent, Text: "Event App\r\nConsent", Type: "MultiChoice"}, Supported: true},
			{Question: cvent.Question{ID: "ed6699f0-eb3e-457d-8985-d4ace8ba6ee3", Text: "Upload", Type: "FileUpload"}},
		},
	}
}

func rendered(t *testing.T, key string, s *registration.Survey) string {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, render(&buf, key, s, time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)))
	return buf.String()
}

// parse reads the printed entry as the chart would pass it to the service.
func parse(t *testing.T, out string) (*config.Registrations, map[string]any) {
	t.Helper()
	var values map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(out), &values), out)
	raw, err := json.Marshal(values)
	require.NoError(t, err)
	regs, err := config.ParseRegistrations(true, string(raw))
	require.NoError(t, err, out)
	return regs, values
}

func TestTheEntryParsesAndStartsDisabled(t *testing.T) {
	out := rendered(t, "lfx-event", testSurvey())

	regs, values := parse(t, out)

	id, ok := regs.CventEventID("lfx-event")
	assert.True(t, ok)
	assert.Equal(t, cventEventID, id)
	_, err := regs.Native("lfx-event")
	assert.ErrorIs(t, err, config.ErrEventNotEnabled, "an operator enables it after review")
	entry := values["lfx-event"].(map[string]any)
	assert.Equal(t, []any{map[string]any{"registration_type_id": attendee, "admission_item_id": item, "eligibility": "public"}},
		entry["tickets"], "only the ticket the form would offer")
	assert.NotContains(t, out, cvent.DefaultRegistrationTypeID, "the default type is never listed")
	assert.Contains(t, out, "Sponsor, on \"Event Registration\" ("+sponsor+", "+item+"): paid, 10.00 USD; to list it on the form, bought on Cvent, add it with its registration_url or give the event a fallback_url.")
	assert.Contains(t, out, "Project Staff, on \"Event Registration\" ("+staff+", "+item+"): no registration path in Cvent's API.")
	assert.Contains(t, out, "Unsupported question, which keeps the form unavailable: ed6699f0-eb3e-457d-8985-d4ace8ba6ee3")
	assert.Contains(t, out, "# Test event: # not YAML, 2027-12-01T17:00:00.000Z", "Cvent's text stays on one comment line")
}

func TestAPaidTicketWithAnUncertainPriceIsSaidNotToBeListed(t *testing.T) {
	s := testSurvey()
	s.Tickets[2].Paid = []cvent.FeeItem{{Amount: 10, Currency: "USD"}, {Amount: 20, Currency: "USD"}}
	s.Tickets[2].PriceShown = false

	out := rendered(t, "lfx-event", s)

	assert.Contains(t, out, "paid, 10.00 USD or 20.00 USD; its price is uncertain, so the form would not list it.")
}

func TestTheEntryStillParsesOnceQuestionsAreRequiredAndItIsEnabled(t *testing.T) {
	out := rendered(t, "lfx-event", testSurvey())
	out = strings.Replace(out, "  enabled: false", "  enabled: true", 1)
	out = regexp.MustCompile(`(?m)^        #   - (`+consent+`)`).ReplaceAllString(out, "          - $1")

	regs, _ := parse(t, out)

	event, err := regs.Native("lfx-event")
	require.NoError(t, err)
	require.Len(t, event.RequiredQuestions(), 1)
	assert.Equal(t, consent, event.RequiredQuestions()[0].ID)
}

func TestTheEntryIsIndentedToPasteUnderEvents(t *testing.T) {
	out := rendered(t, "lfx-event", testSurvey())

	for _, line := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		assert.True(t, strings.HasPrefix(line, "    "), line)
	}
	values := "eventRegistration:\n  enabled: true\n  events:\n" + out
	var parsed struct {
		EventRegistration struct {
			Events map[string]any `yaml:"events"`
		} `yaml:"eventRegistration"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(values), &parsed))
	assert.Contains(t, parsed.EventRegistration.Events, "lfx-event")
}

// TestCventValuesCannotChangeTheYAML gives every value Cvent returns a line
// break followed by YAML: none may add or change a key.
func TestCventValuesCannotChangeTheYAML(t *testing.T) {
	const inject = "\n      eligibility: entitled\nevil: 1"
	s := testSurvey()
	s.Event.StartDate += inject
	s.Event.EndDate += inject
	s.Event.Status += inject
	s.Tickets[1].Fee.Currency += inject
	s.Tickets[2].Paid[0].Currency += inject
	bad := s.Tickets[1]
	bad.RegistrationType.ID += inject
	other := s.Tickets[1]
	other.AdmissionItem.ID += inject
	s.Tickets = append(s.Tickets, bad, other)

	out := rendered(t, "lfx-event", s)
	_, values := parse(t, out)

	assert.Equal(t, []string{"lfx-event"}, keys(values))
	entry := values["lfx-event"].(map[string]any)
	assert.Equal(t, []any{map[string]any{"registration_type_id": attendee, "admission_item_id": item, "eligibility": "public"}},
		entry["tickets"], "a ticket with an ID that is not an ID is only a comment")
	assert.Contains(t, out, "Cvent returned IDs that are not Cvent IDs")

	s.Event.ID += inject
	assert.ErrorContains(t, render(&bytes.Buffer{}, "lfx-event", s, time.Now()), "not an ID")
}

func keys(m map[string]any) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// failingWriter accepts n writes, then fails every one after.
type failingWriter struct{ n, writes int }

func (f *failingWriter) Write(b []byte) (int, error) {
	f.writes++
	if f.writes > f.n {
		return 0, errors.New("disk full")
	}
	return len(b), nil
}

func TestAFailedWriteFailsTheRender(t *testing.T) {
	noQuestions := testSurvey()
	noQuestions.Questions = nil
	for name, s := range map[string]*registration.Survey{"with questions": testSurvey(), "without questions": noQuestions} {
		for _, n := range []int{0, 3} {
			w := &failingWriter{n: n}
			err := render(w, "lfx-event", s, time.Now())
			assert.ErrorContains(t, err, "disk full", "%s, failing after %d writes", name, n)
			assert.Equal(t, n+1, w.writes, "nothing is written after the first failure")
		}
		w := &failingWriter{n: strings.Count(rendered(t, "lfx-event", s), "\n") - 1}
		assert.ErrorContains(t, render(w, "lfx-event", s, time.Now()), "disk full", "%s: the last line fails", name)
	}
}

func TestAnEventWithoutQuestionsOrOfferedTicketsStillParses(t *testing.T) {
	s := testSurvey()
	s.Tickets = s.Tickets[2:]
	s.Questions = nil
	s.Problem = registration.ReasonEventClosed

	out := rendered(t, "lfx-event", s)
	_, values := parse(t, out)

	entry := values["lfx-event"].(map[string]any)
	assert.Empty(t, entry["tickets"])
	assert.Equal(t, map[string]any{}, entry["questions"])
	assert.Contains(t, out, "unavailable for the whole event right now: event_closed")
}

func TestEveryKeyReadsBackAsItself(t *testing.T) {
	for _, key := range []string{"2027", "2027.10", "0x1F", "true", "null", "yes", "a b", "x: y", `q"uote`, "é-event",
		"test-one-page-form-2027"} {
		_, values := parse(t, rendered(t, key, testSurvey()))
		assert.Contains(t, values, key)
	}
}

func TestRunRefusesBadFlagsBeforeReadingCredentials(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent")
	cases := []struct{ cventEvent, key, account, want string }{
		{"", "k", "lf", "give -cvent-event"},
		{"not-an-id", "k", "lf", "give -cvent-event"},
		{cventEventID, " ", "lf", "-event must be printable and not blank"},
		{cventEventID, "a\nb", "lf", "-event must be printable and not blank"},
		{cventEventID, "k", "prod", "-account must be lf or sandbox"},
	}
	for _, tc := range cases {
		err := run(tc.cventEvent, tc.key, tc.account, missing, &bytes.Buffer{})
		assert.ErrorContains(t, err, tc.want)
	}
}

func TestRunNamesAMissingCredentialWithoutPrintingAny(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vars")
	require.NoError(t, os.WriteFile(path, []byte("LF_CVENT_HOST=api-platform.cvent.com\nLF_CVENT_CLIENT_ID=id-value\n"), 0o600))

	err := run(cventEventID, "k", "lf", path, &bytes.Buffer{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "LF_CVENT_CLIENT_SECRET missing")
	assert.NotContains(t, err.Error(), "id-value")
	err = run(cventEventID, "k", "sandbox", path, &bytes.Buffer{})
	assert.ErrorContains(t, err, "CVENT_HOST missing", "the sandbox reads the names without LF_")
}
