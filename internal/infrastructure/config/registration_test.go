// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const eventsJSON = `{
  "enabled-event": {
    "enabled": true,
    "cvent_event_id": "cvent-1",
    "tickets": [{"registration_type_id": "type-1", "admission_item_id": "item-1", "eligibility": "public"}],
    "fallback_url": "https://cvent.example.com/register",
    "questions": {}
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

func TestConfiguredIgnoresTheSwitches(t *testing.T) {
	off, err := ParseRegistrations(false, eventsJSON)
	require.NoError(t, err)

	assert.True(t, off.Configured("enabled-event"), "whatever the global switch")
	assert.True(t, off.Configured("disabled-event"), "whatever the event's switch")
	assert.False(t, off.Configured("unknown-event"))
}

func TestCventEventsListsEveryEventWithACventEvent(t *testing.T) {
	regs, err := ParseRegistrations(false, `{
		"b-lookup-only": {"enabled": false, "cvent_event_id": "cvent-2"},
		"a-enabled": {"enabled": true, "cvent_event_id": "cvent-1", "questions": {},
			"tickets": [{"registration_type_id": "t", "admission_item_id": "i", "eligibility": "public"}]},
		"c-no-cvent": {"enabled": false}
	}`)
	require.NoError(t, err)

	assert.Equal(t, []CventEvent{{EventUID: "a-enabled", CventEventID: "cvent-1"}, {EventUID: "b-lookup-only", CventEventID: "cvent-2"}},
		regs.CventEvents(), "whatever the switches, in UID order")
}

func TestHasCventEventMatchesInEitherCase(t *testing.T) {
	off, err := ParseRegistrations(false, eventsJSON)
	require.NoError(t, err)

	assert.True(t, off.HasCventEvent("cvent-1"), "whatever the switches")
	assert.True(t, off.HasCventEvent("CVENT-1"))
	assert.False(t, off.HasCventEvent("cvent-9"))
	assert.False(t, off.HasCventEvent(""))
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
			raw: `{"e": {"enabled": true, "cvent_event_id": "c", "questions": {}, "tickets": [
				{"registration_type_id": "t", "admission_item_id": "i", "eligibility": "public"},
				{"registration_type_id": "t", "admission_item_id": "i", "eligibility": "public"}]}}`,
			wantErr: "duplicate ticket",
		},
		{
			name: "same ticket with another eligibility or case",
			raw: `{"e": {"enabled": true, "cvent_event_id": "c", "questions": {}, "tickets": [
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
			name:    "enabled without questions",
			raw:     `{"e": {"enabled": true, "cvent_event_id": "c", "tickets": [{"registration_type_id": "t", "admission_item_id": "i", "eligibility": "public"}]}}`,
			wantErr: "questions is required",
		},
		{
			name:    "unknown template",
			raw:     `{"e": {"enabled": false, "questions": {"template": "lf-other"}}}`,
			wantErr: "unknown template",
		},
		{
			name:    "template slot without a question",
			raw:     `{"e": {"enabled": false, "questions": {"template": "lf-standard", "slots": {"industry": "` + q1 + `", "job_function": "` + q2 + `", "areas_of_interest": "` + q3 + `"}}}}`,
			wantErr: `slot "shirt_size" needs a question ID`,
		},
		{
			name:    "slot not in the template",
			raw:     `{"e": {"enabled": false, "questions": {"slots": {"industry": "` + q1 + `"}}}}`,
			wantErr: `slot "industry" is not in the template`,
		},
		{
			name:    "not_required slot not in the template",
			raw:     `{"e": {"enabled": false, "questions": {"template": "lf-standard", "not_required": ["diet"]}}}`,
			wantErr: `not_required slot "diet"`,
		},
		{
			name:    "opted-out slot mapped to a label",
			raw:     `{"e": {"enabled": false, "questions": {"template": "lf-standard", "slots": {"shirt_size": "T-shirt size"}, "not_required": ["industry", "job_function", "areas_of_interest", "shirt_size"]}}}`,
			wantErr: "not a Cvent question ID",
		},
		{
			name: "opted-out slot reusing another slot's ID",
			raw: `{"e": {"enabled": false, "questions": {"template": "lf-standard",
				"slots": {"industry": "` + q1 + `", "job_function": "` + q2 + `", "areas_of_interest": "` + q3 + `", "shirt_size": "` + q1 + `"},
				"not_required": ["shirt_size"]}}}`,
			wantErr: "listed twice",
		},
		{
			name:    "label instead of an ID",
			raw:     `{"e": {"enabled": false, "questions": {"required": ["T-shirt size"]}}}`,
			wantErr: "not a Cvent question ID",
		},
		{
			name: "question listed twice",
			raw: `{"e": {"enabled": false, "questions": {"template": "lf-standard",
				"slots": {"industry": "` + q1 + `"}, "not_required": ["job_function", "areas_of_interest", "shirt_size"],
				"required": ["` + strings.ToUpper(q1) + `"]}}}`,
			wantErr: "listed twice",
		},
		{
			name:    "plain-HTTP fallback",
			raw:     `{"e": {"enabled": false, "fallback_url": "http://cvent.example.com"}}`,
			wantErr: "fallback_url",
		},
		{
			name: "plain-HTTP ticket registration URL",
			raw: `{"e": {"enabled": true, "cvent_event_id": "c", "questions": {}, "tickets": [{"registration_type_id": "t",
				"admission_item_id": "i", "eligibility": "public", "registration_url": "http://cvent.example.com/t"}]}}`,
			wantErr: "ticket registration_url",
		},
		{
			name: "ticket registration URL with credentials",
			raw: `{"e": {"enabled": true, "cvent_event_id": "c", "questions": {}, "tickets": [{"registration_type_id": "t",
				"admission_item_id": "i", "eligibility": "public", "registration_url": "https://u:p@cvent.example.com/t"}]}}`,
			wantErr: "ticket registration_url",
		},
		{
			name:    "non-ASCII fallback",
			raw:     `{"e": {"enabled": false, "fallback_url": "https://cvent.ex\u0430mple.com"}}`,
			wantErr: "printable ASCII",
		},
		{
			name:    "event given twice",
			raw:     `{"e": {"enabled": false}, "e": {"enabled": false}}`,
			wantErr: "given twice",
		},
		{
			name: "ticket key given twice",
			raw: `{"e": {"enabled": true, "cvent_event_id": "c", "questions": {}, "tickets": [
				{"registration_type_id": "t1", "admission_item_id": "i", "eligibility": "public"},
				{"registration_type_id": "t2", "admission_item_id": "i", "eligibility": "entitled", "eligibility": "public"}]}}`,
			wantErr: "given twice",
		},
		{
			name:    "setting given twice in another case",
			raw:     `{"e": {"Enabled": true, "enabled": false}}`,
			wantErr: "given twice",
		},
		{
			name: "setting given twice with a long s",
			raw: `{"e": {"enabled": false, "questions": {"required": ["` + q1 + `"]},
				"queſtions": {"required": []}}}`,
			wantErr: "given twice",
		}, {
			name:    "event given twice in another case",
			raw:     `{"ab": {"enabled": false}, "AB": {"enabled": false}}`,
			wantErr: "given twice",
		},
		{
			name:    "fallback without a host",
			raw:     `{"e": {"enabled": false, "fallback_url": "https://:443/register"}}`,
			wantErr: "must name a host",
		}, {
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

const (
	q1 = "a1111111-1111-4111-8111-111111111111"
	q2 = "b2222222-2222-4222-8222-222222222222"
	q3 = "c3333333-3333-4333-8333-333333333333"
	q4 = "d4444444-4444-4444-8444-444444444444"
)

func TestRequiredQuestionsResolveTheTemplateAndOverrides(t *testing.T) {
	regs, err := ParseRegistrations(true, `{"e": {"enabled": true, "cvent_event_id": "c",
		"tickets": [{"registration_type_id": "t", "admission_item_id": "i", "eligibility": "public"}],
		"questions": {"template": "lf-standard",
			"slots": {"industry": "`+q1+`", "job_function": "`+q2+`", "areas_of_interest": "`+q3+`"},
			"not_required": ["shirt_size"], "required": ["`+q4+`"]}}}`)
	require.NoError(t, err)
	event, err := regs.Native("e")
	require.NoError(t, err)

	assert.Equal(t, []RequiredQuestion{
		{ID: q1, Slot: "industry"}, {ID: q2, Slot: "job_function"}, {ID: q3, Slot: "areas_of_interest"}, {ID: q4},
	}, event.RequiredQuestions(), "the slots not opted out, in template order, then the event's own")
}

func TestQuestionLinksAreValidated(t *testing.T) {
	event := func(links string) string {
		return `{"e": {"enabled": false, "questions": {"links": ` + links + `}}}`
	}
	for name, tc := range map[string]struct {
		links   string
		wantErr string
	}{
		"not a question ID":   {`{"coc": "https://example.org/coc"}`, "not a Cvent question ID"},
		"plain HTTP":          {`{"` + q1 + `": "http://example.org/coc"}`, "https"},
		"relative":            {`{"` + q1 + `": "/coc"}`, "https"},
		"credentials":         {`{"` + q1 + `": "https://user:pw@example.org/coc"}`, "https"},
		"javascript":          {`{"` + q1 + `": "javascript:alert(1)"}`, "https"},
		"space":               {`{"` + q1 + `": "https://example.org/code of conduct"}`, "printable ASCII"},
		"control character":   {`{"` + q1 + `": "https://example.org/coc\u0007"}`, "printable ASCII"},
		"look-alike host":     {`{"` + q1 + `": "https://ex\u0430mple.org/coc"}`, "printable ASCII"},
		"right-to-left mark":  {`{"` + q1 + `": "https://example.org/\u202ecoc"}`, "printable ASCII"},
		"no-break space":      {`{"` + q1 + `": "https://example.org/co\u00a0c"}`, "printable ASCII"},
		"same key twice":      {`{"` + q1 + `": "https://example.org/a", "` + q1 + `": "https://example.org/b"}`, "given twice"},
		"port only":           {`{"` + q1 + `": "https://:443/coc"}`, "must name a host"},
		"encoded look-alike":  {`{"` + q1 + `": "https://ex%D0%B0mple.org/coc"}`, "must name a host"},
		"too long":            {`{"` + q1 + `": "https://example.org/` + strings.Repeat("a", 2000) + `"}`, "longer than 2000"},
		"two links, any case": {`{"` + q1 + `": "https://example.org/a", "` + strings.ToUpper(q1) + `": "https://example.org/b"}`, "given twice"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseRegistrations(true, event(tc.links))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}

	regs, err := ParseRegistrations(true, `{"e": {"enabled": true, "cvent_event_id": "c",
		"tickets": [{"registration_type_id": "t", "admission_item_id": "i", "eligibility": "public"}],
		"questions": {"required": ["`+q1+`"], "links": {"`+q1+`": "https://events.example.org/coc"}}}}`)
	require.NoError(t, err)
	native, err := regs.Native("e")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{q1: "https://events.example.org/coc"}, native.QuestionLinks())
}

func TestEqualKeysInDifferentObjectsAreNotDuplicates(t *testing.T) {
	_, err := ParseRegistrations(true, `{"e": {"enabled": true, "cvent_event_id": "c", "questions": {}, "tickets": [
		{"registration_type_id": "t1", "admission_item_id": "i", "eligibility": "public"},
		{"registration_type_id": "t2", "admission_item_id": "i", "eligibility": "entitled"}]},
		"f": {"enabled": false}}`)
	require.NoError(t, err)
}

func TestEventForCventFindsTheOneEventConfiguredWithIt(t *testing.T) {
	r, err := ParseRegistrations(false, eventsJSON)
	require.NoError(t, err)

	uid, ok := r.EventForCvent("CVENT-1")
	assert.True(t, ok, "whatever the switches, in either case")
	assert.Equal(t, "enabled-event", uid)
	_, ok = r.EventForCvent("unknown")
	assert.False(t, ok)

	shared, err := ParseRegistrations(true, `{
		"a": {"enabled": false, "cvent_event_id": "cvent-9"},
		"b": {"enabled": false, "cvent_event_id": "cvent-9"}
	}`)
	require.NoError(t, err)
	_, ok = shared.EventForCvent("cvent-9")
	assert.False(t, ok, "two LFX events with one Cvent event: unknown, not a guess")
}

func TestEventForCventSkipsAliases(t *testing.T) {
	r, err := ParseRegistrations(true, `{
		"event-slug": {"enabled": false, "cvent_event_id": "CVENT-9", "alias_of": "lfx-id"},
		"lfx-id": {"enabled": false, "cvent_event_id": "cvent-9"}
	}`)
	require.NoError(t, err)

	uid, ok := r.EventForCvent("cvent-9")
	assert.True(t, ok)
	assert.Equal(t, "lfx-id", uid, "the event the alias names, in either case")
	assert.True(t, r.Configured("event-slug"), "the alias is still served under its own key")
	id, ok := r.CventEventID("event-slug")
	assert.True(t, ok)
	assert.Equal(t, "CVENT-9", id)

	third, err := ParseRegistrations(true, `{
		"event-slug": {"enabled": false, "cvent_event_id": "cvent-9", "alias_of": "lfx-id"},
		"lfx-id": {"enabled": false, "cvent_event_id": "cvent-9"},
		"lfx-other": {"enabled": false, "cvent_event_id": "cvent-9"}
	}`)
	require.NoError(t, err)
	_, ok = third.EventForCvent("cvent-9")
	assert.False(t, ok, "an alias does not settle two events that are not aliases")
}

func TestAnEventIsServedAsTheEventItsAliasNames(t *testing.T) {
	r, err := ParseRegistrations(true, `{
		"event-slug": {"enabled": false, "cvent_event_id": "cvent-9", "alias_of": "lfx-id"},
		"lfx-id": {"enabled": false, "cvent_event_id": "cvent-9"}
	}`)
	require.NoError(t, err)

	for key, want := range map[string]string{"event-slug": "lfx-id", "lfx-id": "lfx-id"} {
		got, ok := r.ServedAs(key)
		assert.True(t, ok, key)
		assert.Equal(t, want, got, key)
	}
	_, ok := r.ServedAs("unknown")
	assert.False(t, ok)
}

func TestAnAliasMustNameAnotherEventWithItsCventEvent(t *testing.T) {
	for name, tc := range map[string]struct{ config, want string }{
		"itself": {`{"a": {"enabled": false, "cvent_event_id": "c", "alias_of": "a"}}`,
			"event a: alias_of names the event itself"},
		"not configured": {`{"a": {"enabled": false, "cvent_event_id": "c", "alias_of": "b"}}`,
			"event a: alias_of names an event that is not configured"},
		"another alias": {`{"a": {"enabled": false, "cvent_event_id": "c", "alias_of": "b"},
			"b": {"enabled": false, "cvent_event_id": "c", "alias_of": "x"},
			"x": {"enabled": false, "cvent_event_id": "c"}}`,
			"alias_of names another alias"},
		"another Cvent event": {`{"a": {"enabled": false, "cvent_event_id": "c", "alias_of": "b"},
			"b": {"enabled": false, "cvent_event_id": "d"}}`,
			"event a: an alias needs the cvent_event_id of the event it names"},
		"no Cvent event": {`{"a": {"enabled": false, "alias_of": "b"}, "b": {"enabled": false}}`,
			"event a: an alias needs the cvent_event_id of the event it names"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseRegistrations(true, tc.config)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestReusableQuestionsAreTheSlotsAndTheListedOnes(t *testing.T) {
	regs, err := ParseRegistrations(true, `{"e": {"enabled": true, "cvent_event_id": "c",
		"tickets": [{"registration_type_id": "t", "admission_item_id": "i", "eligibility": "public"}],
		"questions": {"template": "lf-standard",
			"slots": {"industry": "`+q1+`", "job_function": "`+q2+`", "areas_of_interest": "`+q3+`"},
			"not_required": ["shirt_size"], "reusable": ["`+q4+`"]}}}`)
	require.NoError(t, err)
	event, err := regs.Native("e")
	require.NoError(t, err)

	assert.Equal(t, []string{q1, q2, q3, q4}, event.ReusableQuestions(), "an unmapped slot is not")

	regs, err = ParseRegistrations(true, `{"e": {"enabled": true, "cvent_event_id": "c",
		"tickets": [{"registration_type_id": "t", "admission_item_id": "i", "eligibility": "public"}],
		"questions": {"required": ["`+q1+`"]}}}`)
	require.NoError(t, err)
	event, err = regs.Native("e")
	require.NoError(t, err)
	assert.Empty(t, event.ReusableQuestions(), "without a template or list, every question is sensitive")

	for name, tc := range map[string]struct{ reusable, wantErr string }{
		"not an ID":    {`["diet"]`, "not a Cvent question ID"},
		"listed twice": {`["` + q1 + `", "` + strings.ToUpper(q1) + `"]`, "listed twice"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseRegistrations(true, `{"e": {"enabled": false, "questions": {"reusable": `+tc.reusable+`}}}`)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestShownQuestionsAreValidatedAtLoad(t *testing.T) {
	const (
		a = "a1111111-1111-4111-8111-111111111111"
		b = "b2222222-2222-4222-8222-222222222222"
	)
	parse := func(questions string) (*Registrations, error) {
		return ParseRegistrations(true, `{"e1": {"enabled": true, "cvent_event_id": "c3333333-3333-4333-8333-333333333333",
			"tickets": [{"registration_type_id": "`+a+`", "admission_item_id": "`+b+`", "eligibility": "public"}],
			"questions": `+questions+`}}`)
	}
	for name, tc := range map[string]struct {
		questions, want string
	}{
		"not an ID":            {`{"shown": ["country"]}`, "is not a Cvent question ID"},
		"listed twice":         {`{"shown": ["` + a + `", "` + strings.ToUpper(a) + `"]}`, "listed twice"},
		"hides a required one": {`{"shown": ["` + a + `"], "required": ["` + b + `"]}`, "required question"},
		"hides a linked one":   {`{"shown": [], "links": {"` + a + `": "https://example.org"}}`, "linked question"},
		"hides a slot's": {`{"template": "lf-standard", "shown": [],
			"slots": {"industry": "` + a + `"}, "not_required": ["job_function", "areas_of_interest", "shirt_size"]}`, "required question"},
		"contact without shown":  {`{"from_contact": {"` + a + `": "postal_code"}}`, "needs shown"},
		"unknown contact detail": {`{"shown": [], "from_contact": {"` + a + `": "city"}}`, "is not country_code or postal_code"},
		"asked and from contact": {`{"shown": ["` + a + `"], "from_contact": {"` + a + `": "postal_code"}}`, "also shown"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parse(tc.questions)
			assert.ErrorContains(t, err, tc.want)
		})
	}

	regs, err := parse(`{"shown": ["` + a + `"], "required": ["` + strings.ToUpper(a) + `"]}`)
	require.NoError(t, err)
	event, err := regs.Native("e1")
	require.NoError(t, err)
	ids, ok := event.ShownQuestions()
	assert.True(t, ok)
	assert.Equal(t, []string{a}, ids)
	assert.Empty(t, regs.AskingEveryQuestion())

	regs, err = parse(`{}`)
	require.NoError(t, err)
	assert.Equal(t, []string{"e1"}, regs.AskingEveryQuestion())
}

func TestAnAliasWithoutShownQuestionsIsReportedOncePerEvent(t *testing.T) {
	const id = "c3333333-3333-4333-8333-333333333333"
	event := func(extra string) string {
		return `{"enabled": true, "cvent_event_id": "` + id + `", "tickets": [{"registration_type_id": "` + id +
			`", "admission_item_id": "` + id + `", "eligibility": "public"}]` + extra + `}`
	}
	for name, tc := range map[string]struct {
		main, alias string
		want        []string
	}{
		"neither lists them": {`, "questions": {}`, `, "questions": {}`, []string{"main"}},
		"only the alias":     {`, "questions": {"shown": []}`, `, "questions": {}`, []string{"alias"}},
		"only the main key":  {`, "questions": {}`, `, "questions": {"shown": []}`, []string{"main"}},
		"both list them":     {`, "questions": {"shown": []}`, `, "questions": {"shown": []}`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			regs, err := ParseRegistrations(true, `{"main": `+event(tc.main)+
				`, "alias": `+event(`, "alias_of": "main"`+tc.alias)+`}`)
			require.NoError(t, err)
			assert.ElementsMatch(t, tc.want, regs.AskingEveryQuestion())
		})
	}
}
