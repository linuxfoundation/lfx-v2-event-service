// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProjectUIDIsValidated(t *testing.T) {
	const cventID = `"cvent_event_id": "e1e1e1e1-0000-4000-8000-000000000001"`
	cases := []struct {
		name, event, alias string
		wantErr            string
	}{
		{"set", `"project_uid": "p1"`, "", ""},
		{"unset", "", "", ""},
		{"empty", `"project_uid": ""`, "", "project_uid is empty"},
		{"blank", `"project_uid": "  "`, "", "project_uid is empty"},
		{"padded", `"project_uid": " p1"`, "", "surrounding spaces"},
		{"alias omits it", `"project_uid": "p1"`, `"alias_of": "event"`, ""},
		{"alias repeats it", `"project_uid": "p1"`, `"alias_of": "event", "project_uid": "p1"`, ""},
		{"alias differs", `"project_uid": "p1"`, `"alias_of": "event", "project_uid": "p2"`, "alias takes the project_uid"},
		{"alias has one its event lacks", "", `"alias_of": "event", "project_uid": "p1"`, "alias takes the project_uid"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			event := cventID + `, "enabled": false`
			if tc.event != "" {
				event += ", " + tc.event
			}
			raw := `{"event": {` + event + `}`
			if tc.alias != "" {
				raw += `, "slug": {` + cventID + `, "enabled": false, ` + tc.alias + `}`
			}
			_, err := ParseRegistrations(true, raw+`}`)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

// projectEvent is an enabled event's settings in the given project.
func projectEvent(cventID, extra string) string {
	return `{"enabled": true, "cvent_event_id": "` + cventID + `", "tickets": [
		{"registration_type_id": "t1", "admission_item_id": "a1", "eligibility": "public"}], "questions": {}` + extra + `}`
}

func TestProjectEventsListsEnabledEventsWithTheirAliases(t *testing.T) {
	r, err := ParseRegistrations(true, `{
		"b": `+projectEvent("e2e2e2e2-0000-4000-8000-000000000002", `, "project_uid": "p1"`)+`,
		"a": `+projectEvent("e1e1e1e1-0000-4000-8000-000000000001", `, "project_uid": "p1"`)+`,
		"a-slug": `+projectEvent("e1e1e1e1-0000-4000-8000-000000000001", `, "alias_of": "a"`)+`,
		"a-other": `+projectEvent("e1e1e1e1-0000-4000-8000-000000000001", `, "alias_of": "a", "project_uid": "p1"`)+`,
		"elsewhere": `+projectEvent("e3e3e3e3-0000-4000-8000-000000000003", `, "project_uid": "p2"`)+`,
		"none": `+projectEvent("e4e4e4e4-0000-4000-8000-000000000004", "")+`,
		"off": {"enabled": false, "project_uid": "p1"}
	}`)
	require.NoError(t, err)
	assert.Equal(t, []ListedEvent{
		{EventUID: "a", CventEventID: "e1e1e1e1-0000-4000-8000-000000000001", Keys: []string{"a-other", "a-slug"}},
		{EventUID: "b", CventEventID: "e2e2e2e2-0000-4000-8000-000000000002"},
	}, r.ProjectEvents("p1"))
	assert.Empty(t, r.ProjectEvents("unknown"))
}
