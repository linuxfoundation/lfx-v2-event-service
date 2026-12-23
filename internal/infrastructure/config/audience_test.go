// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package config

import (
	"bytes"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const restrictedJSON = `{
  "restricted": {
    "enabled": true, "cvent_event_id": "c", "restricted": true, "questions": {},
    "tickets": [{"registration_type_id": "t", "admission_item_id": "i", "eligibility": "public"}]
  },
  "restricted-off": {"enabled": false, "cvent_event_id": "d", "restricted": true},
  "open": {
    "enabled": true, "cvent_event_id": "e", "questions": {},
    "tickets": [{"registration_type_id": "t", "admission_item_id": "i", "eligibility": "public"}]
  }
}`

func TestARestrictedEventAdmitsOnlyTheAllowedPrincipals(t *testing.T) {
	regs, err := ParseRegistrations(true, restrictedJSON)
	require.NoError(t, err)
	regs.WithAllowedPrincipals([]string{"jdoe", "tester2"})

	for name, tc := range map[string]struct {
		event, principal string
		want             bool
	}{
		"allowed":                       {"restricted", "jdoe", true},
		"another allowed":               {"restricted", "tester2", true},
		"not allowed":                   {"restricted", "someone", false},
		"compared exactly":              {"restricted", "JDoe", false},
		"no principal":                  {"restricted", "", false},
		"an open event admits everyone": {"open", "someone", true},
		// The registration read serves disabled keys too.
		"a key not enabled is still restricted": {"restricted-off", "someone", false},
		"a key not enabled, allowed":            {"restricted-off", "jdoe", true},
		"an event not configured":               {"unknown", "someone", true},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, regs.Admits(tc.event, tc.principal))
		})
	}
}

func TestWithNativeRegistrationOffTheRestrictionStillHolds(t *testing.T) {
	regs, err := ParseRegistrations(false, restrictedJSON)
	require.NoError(t, err)
	regs.WithAllowedPrincipals([]string{"jdoe"})

	assert.False(t, regs.Admits("restricted", "someone"), "the registration read serves it still")
	assert.True(t, regs.Admits("restricted", "jdoe"))
}

func TestARestrictedEventWithNoAllowedPrincipalsAdmitsNoOne(t *testing.T) {
	regs, err := ParseRegistrations(true, restrictedJSON)
	require.NoError(t, err)

	assert.False(t, regs.Admits("restricted", "jdoe"))
}

func TestParseAllowedPrincipals(t *testing.T) {
	for name, tc := range map[string]struct {
		raw  string
		want []string
	}{
		"empty":                    {"", nil},
		"one":                      {"jdoe", []string{"jdoe"}},
		"spaces and empty entries": {" jdoe , ,tester2,", []string{"jdoe", "tester2"}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := ParseAllowedPrincipals("TEST_LIST", tc.raw)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
	for name, raw := range map[string]string{"a space inside": "j doe", "a line break": "jdoe\ntester2",
		"a control character": "jdoe\x7f", "a zero-width space": "jdoe\u200b",
		"a leading line break": "\njdoe", "a trailing tab": "jdoe\t", "only a line break": "\n"} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseAllowedPrincipals("TEST_LIST", raw)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "doe", "the principal is not repeated in the error")
		})
	}
}

func TestKeysOfOneCventEventMustShareTheRestriction(t *testing.T) {
	for name, config := range map[string]string{
		"an alias": `{"a": {"enabled": false, "cvent_event_id": "c", "alias_of": "b"},
			"b": {"enabled": false, "cvent_event_id": "c", "restricted": true}}`,
		"another key, not an alias, and the ID in another case": `{"a": {"enabled": false, "cvent_event_id": "C"},
			"b": {"enabled": false, "cvent_event_id": "c", "restricted": true}}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseRegistrations(true, config)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "events a and b: keys of one Cvent event need the same restricted setting")
		})
	}
	_, err := ParseRegistrations(true, `{"a": {"enabled": false, "cvent_event_id": "c", "restricted": true},
		"b": {"enabled": false, "cvent_event_id": "c", "restricted": true}, "d": {"enabled": false, "cvent_event_id": "d"},
		"e": {"enabled": false}, "f": {"enabled": false, "restricted": true}}`)
	assert.NoError(t, err, "the same setting, other Cvent events, and keys without one are fine")
}

func TestRestrictedEventsWithNoOneAllowedAreReported(t *testing.T) {
	regs, err := ParseRegistrations(true, restrictedJSON)
	require.NoError(t, err)

	assert.Equal(t, []string{"restricted"}, regs.RestrictedWithNoOneAllowed(), "an event not enabled is not reported")
	assert.Nil(t, regs.WithAllowedPrincipals([]string{"jdoe"}).RestrictedWithNoOneAllowed())
	off, err := ParseRegistrations(false, restrictedJSON)
	require.NoError(t, err)
	assert.Nil(t, off.RestrictedWithNoOneAllowed(), "nothing is served with native registration off")
}

func TestLoadReadsTheAllowedPrincipals(t *testing.T) {
	env := enabledEnv()
	env["EVENT_REGISTRATION_CONFIG"] = restrictedJSON
	env["REGISTRATION_ALLOWED_PRINCIPALS"] = "jdoe, tester2"
	cfg, err := loadFromEnv(getenv(env))
	require.NoError(t, err)

	assert.True(t, cfg.Registrations.Admits("restricted", "tester2"))
	assert.False(t, cfg.Registrations.Admits("restricted", "someone"))

	env["REGISTRATION_ALLOWED_PRINCIPALS"] = "j doe"
	_, err = loadFromEnv(getenv(env))
	assert.ErrorContains(t, err, "REGISTRATION_ALLOWED_PRINCIPALS")

	env["REGISTRATION_ALLOWED_PRINCIPALS"] = ""
	env["REGISTRATION_ON_BEHALF_ALLOWED_PRINCIPALS"] = "tester2"
	cfg, err = loadFromEnv(getenv(env))
	require.NoError(t, err)
	assert.True(t, cfg.Registrations.MayRegisterOthers("tester2"))
	assert.False(t, cfg.Registrations.MayRegisterOthers("someone"))

	env["REGISTRATION_ON_BEHALF_ALLOWED_PRINCIPALS"] = "j doe"
	_, err = loadFromEnv(getenv(env))
	assert.ErrorContains(t, err, "REGISTRATION_ON_BEHALF_ALLOWED_PRINCIPALS")
}

func TestRegistrationsLogValueOmitsThePrincipals(t *testing.T) {
	regs, err := ParseRegistrations(true, restrictedJSON)
	require.NoError(t, err)
	regs.WithAllowedPrincipals([]string{"jdoe"})
	var buf bytes.Buffer

	slog.New(slog.NewTextHandler(&buf, nil)).Info("config", "registrations", regs)

	assert.NotContains(t, buf.String(), "jdoe")
	assert.Contains(t, buf.String(), "registrations.allowed_principals=1")
}

func TestOnlyTheNamedPrincipalsMayRegisterOthers(t *testing.T) {
	regs, err := ParseRegistrations(true, restrictedJSON)
	require.NoError(t, err)
	assert.False(t, regs.MayRegisterOthers("jdoe"), "no list allows no one")

	regs.WithOnBehalfPrincipals([]string{"jdoe"})

	assert.True(t, regs.MayRegisterOthers("jdoe"))
	for _, p := range []string{"JDoe", "someone", ""} {
		assert.False(t, regs.MayRegisterOthers(p), "%q", p)
	}
	assert.False(t, regs.Admits("restricted", "jdoe"), "the list is not the restricted events'")
	var buf bytes.Buffer
	slog.New(slog.NewTextHandler(&buf, nil)).Info("config", "registrations", regs)
	assert.NotContains(t, buf.String(), "jdoe")
	assert.Contains(t, buf.String(), "registrations.on_behalf_principals=1")
}
