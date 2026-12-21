// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package config

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func getenv(vars map[string]string) func(string) string {
	return func(key string) string { return vars[key] }
}

func enabledEnv() map[string]string {
	return map[string]string{
		"REGISTRATION_ENABLED": "true",
		"CVENT_BASE_URL":       "https://cvent.example.com/",
		"CVENT_CLIENT_ID":      "client-id",
		"CVENT_CLIENT_SECRET":  "client-secret",
		// 32 bytes, base64 encoded.
		"REGISTRATION_STATE_KEY": "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
	}
}

func TestLoadFromEnvDefaults(t *testing.T) {
	cfg, err := loadFromEnv(getenv(nil))
	require.NoError(t, err)

	assert.Equal(t, "lfx-v2-event-service", cfg.JWT.Audience)
	assert.Equal(t, "heimdall", cfg.JWT.Issuer)
	assert.Equal(t, 10*time.Second, cfg.NATS.Timeout)
	assert.False(t, cfg.Registrations.Enabled(), "native registration is off unless switched on")
}

func TestLoadFromEnvReadsChartAudience(t *testing.T) {
	cfg, err := loadFromEnv(getenv(map[string]string{"JWT_AUDIENCE": "custom-audience"}))
	require.NoError(t, err)
	assert.Equal(t, "custom-audience", cfg.JWT.Audience)
}

func TestLoadFromEnvRegistrationEnabled(t *testing.T) {
	cfg, err := loadFromEnv(getenv(enabledEnv()))
	require.NoError(t, err)
	assert.True(t, cfg.Registrations.Enabled())
	assert.Equal(t, "https://cvent.example.com", cfg.Cvent.BaseURL)
	assert.Equal(t, "event-registrations", cfg.State.Bucket)
	assert.Equal(t, []byte("0123456789abcdef0123456789abcdef"), cfg.State.Key)
}

func TestLoadFromEnvRejectsInvalidConfig(t *testing.T) {
	tests := []struct {
		name    string
		change  func(map[string]string)
		wantErr string
	}{
		{
			name:    "enabled without Cvent credentials",
			change:  func(env map[string]string) { delete(env, "CVENT_CLIENT_SECRET") },
			wantErr: "CVENT_CLIENT_SECRET are required",
		},
		{
			name:    "enabled without Cvent host",
			change:  func(env map[string]string) { delete(env, "CVENT_BASE_URL") },
			wantErr: "are required when REGISTRATION_ENABLED",
		},
		{
			name:    "enabled with JWT validation disabled",
			change:  func(env map[string]string) { env["JWT_AUTH_DISABLED_MOCK_LOCAL_PRINCIPAL"] = "dev" },
			wantErr: "must not be set when REGISTRATION_ENABLED",
		},
		{
			name:    "enabled without state key",
			change:  func(env map[string]string) { delete(env, "REGISTRATION_STATE_KEY") },
			wantErr: "REGISTRATION_STATE_KEY is required when REGISTRATION_ENABLED",
		},
		{
			name:    "short state key",
			change:  func(env map[string]string) { env["REGISTRATION_STATE_KEY"] = "c2hvcnQ=" },
			wantErr: "REGISTRATION_STATE_KEY must be 32 bytes",
		},
		{
			name:    "plain-HTTP Cvent host",
			change:  func(env map[string]string) { env["CVENT_BASE_URL"] = "http://cvent.example.com" },
			wantErr: "CVENT_BASE_URL",
		},
		{
			name:    "invalid switch",
			change:  func(env map[string]string) { env["REGISTRATION_ENABLED"] = "yes please" },
			wantErr: "REGISTRATION_ENABLED must be a boolean",
		},
		{
			name:    "invalid timeout",
			change:  func(env map[string]string) { env["CVENT_TIMEOUT"] = "-1s" },
			wantErr: "CVENT_TIMEOUT must be a positive duration",
		},
		{
			name:    "invalid Cvent request rate",
			change:  func(env map[string]string) { env["CVENT_REQUESTS_PER_SECOND"] = "NaN" },
			wantErr: "CVENT_REQUESTS_PER_SECOND must be a positive number",
		},
		{
			name:    "relative JWKS URL",
			change:  func(env map[string]string) { env["JWKS_URL"] = "/jwks" },
			wantErr: "JWKS_URL",
		},
		{
			name:    "invalid event config",
			change:  func(env map[string]string) { env["EVENT_REGISTRATION_CONFIG"] = "{" },
			wantErr: "invalid event registration config",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := enabledEnv()
			tt.change(env)
			_, err := loadFromEnv(getenv(env))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestLoadFromEnvRegistrationDisabledNeedsNoCvent(t *testing.T) {
	_, err := loadFromEnv(getenv(map[string]string{"REGISTRATION_ENABLED": "false"}))
	assert.NoError(t, err)
}

func TestStateConfigLogValueOmitsKey(t *testing.T) {
	var out strings.Builder
	logger := slog.New(slog.NewTextHandler(&out, nil))
	logger.Info("config", "state", StateConfig{Bucket: "b", Key: []byte("0123456789abcdef0123456789abcdef")})

	assert.NotContains(t, out.String(), "0123456789")
	assert.Contains(t, out.String(), "key_set=true")
}

func TestCventConfigLogValueOmitsSecret(t *testing.T) {
	var out strings.Builder
	logger := slog.New(slog.NewTextHandler(&out, nil))
	logger.Info("config", "cvent", CventConfig{BaseURL: "https://cvent.example.com", ClientID: "id", ClientSecret: "s3cret"})

	assert.NotContains(t, out.String(), "s3cret")
	assert.Contains(t, out.String(), "client_secret_set=true")
}

func TestRecoveryNeedsCventAndTheStateKey(t *testing.T) {
	complete := func() *Config {
		return &Config{
			Cvent: CventConfig{BaseURL: "https://api.example.com/ea", ClientID: "id", ClientSecret: "secret"},
			State: StateConfig{Key: make([]byte, StateKeyLength)},
		}
	}
	assert.True(t, complete().RecoveryConfigured())
	for name, drop := range map[string]func(*Config){
		"no base URL":      func(c *Config) { c.Cvent.BaseURL = "" },
		"no client ID":     func(c *Config) { c.Cvent.ClientID = "" },
		"no client secret": func(c *Config) { c.Cvent.ClientSecret = "" },
		"no state key":     func(c *Config) { c.State.Key = nil },
		"short state key":  func(c *Config) { c.State.Key = make([]byte, StateKeyLength-1) },
	} {
		t.Run(name, func(t *testing.T) {
			c := complete()
			drop(c)
			assert.False(t, c.RecoveryConfigured())
		})
	}
}

func TestWebhooksAreOffWithoutAToken(t *testing.T) {
	cfg, err := loadFromEnv(getenv(nil))
	require.NoError(t, err)
	assert.False(t, cfg.Webhook.Enabled())
	assert.Equal(t, "event-cvent-webhooks", cfg.Webhook.Stream)
}

func TestTheWebhookTokenIsValidated(t *testing.T) {
	valid := strings.Repeat("a", 32)
	for name, token := range map[string]string{
		"too short": valid[:31],
		"too long":  strings.Repeat("a", 151),
		"space":     valid + " x",
		"control":   valid + "\t",
		"non-ASCII": valid + "é",
		"DEL":       valid + "\x7f",
	} {
		_, err := loadFromEnv(getenv(map[string]string{"CVENT_WEBHOOK_TOKEN": token}))
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "CVENT_WEBHOOK_TOKEN", name)
		assert.NotContains(t, err.Error(), token, "the token is never quoted: %s", name)
	}
	for _, token := range []string{valid, strings.Repeat("a", 150), valid + "-_.~!#$%&'*+/=?^`|"} {
		cfg, err := loadFromEnv(getenv(map[string]string{"CVENT_WEBHOOK_TOKEN": token,
			"CVENT_WEBHOOK_STREAM": "webhooks"}))
		require.NoError(t, err)
		assert.True(t, cfg.Webhook.Enabled())
		assert.Equal(t, token, cfg.Webhook.Token)
		assert.Equal(t, "webhooks", cfg.Webhook.Stream)
	}
}

func TestWebhookConfigLogValueOmitsToken(t *testing.T) {
	c := WebhookConfig{Token: strings.Repeat("s", 40), Stream: "webhooks"}
	var out strings.Builder
	slog.New(slog.NewTextHandler(&out, nil)).Info("config", "webhook", c)
	assert.NotContains(t, out.String(), c.Token)
	assert.Contains(t, out.String(), "webhook.enabled=true")
	assert.Contains(t, out.String(), "webhook.stream=webhooks")
}

func TestIndexPublishingIsOffUnlessSwitchedOn(t *testing.T) {
	cfg, err := loadFromEnv(getenv(nil))
	require.NoError(t, err)
	assert.False(t, cfg.IndexPublishing)

	cfg, err = loadFromEnv(getenv(map[string]string{"INDEX_PUBLISHING_ENABLED": "true"}))
	require.NoError(t, err)
	assert.True(t, cfg.IndexPublishing)

	_, err = loadFromEnv(getenv(map[string]string{"INDEX_PUBLISHING_ENABLED": "yes please"}))
	require.ErrorContains(t, err, "INDEX_PUBLISHING_ENABLED")
}

func TestRegistrationEditIsOffUnlessSwitchedOn(t *testing.T) {
	cfg, err := loadFromEnv(getenv(nil))
	require.NoError(t, err)
	assert.False(t, cfg.RegistrationEdit)

	cfg, err = loadFromEnv(getenv(map[string]string{"REGISTRATION_EDIT_ENABLED": "true"}))
	require.NoError(t, err)
	assert.True(t, cfg.RegistrationEdit)

	_, err = loadFromEnv(getenv(map[string]string{"REGISTRATION_EDIT_ENABLED": "maybe"}))
	require.ErrorContains(t, err, "REGISTRATION_EDIT_ENABLED")
}

func TestRegistrationCancelIsOffUnlessSwitchedOn(t *testing.T) {
	cfg, err := loadFromEnv(getenv(nil))
	require.NoError(t, err)
	assert.False(t, cfg.RegistrationCancel)

	cfg, err = loadFromEnv(getenv(map[string]string{"REGISTRATION_CANCEL_ENABLED": "true"}))
	require.NoError(t, err)
	assert.True(t, cfg.RegistrationCancel)

	_, err = loadFromEnv(getenv(map[string]string{"REGISTRATION_CANCEL_ENABLED": "maybe"}))
	require.ErrorContains(t, err, "REGISTRATION_CANCEL_ENABLED")
}

func TestConfirmationEmailIsOffUnlessSwitchedOn(t *testing.T) {
	cfg, err := loadFromEnv(getenv(map[string]string{"CONFIRMATION_EMAIL_MY_EVENTS_URL": "not checked while off"}))
	require.NoError(t, err)
	assert.False(t, cfg.ConfirmationEmail.Enabled)

	cfg, err = loadFromEnv(getenv(map[string]string{
		"CONFIRMATION_EMAIL_ENABLED":       "true",
		"CONFIRMATION_EMAIL_FROM":          " events@lfx.linuxfoundation.org ",
		"CONFIRMATION_EMAIL_FROM_NAME":     "LFX Events",
		"CONFIRMATION_EMAIL_REPLY_TO":      "help@example.org",
		"CONFIRMATION_EMAIL_MY_EVENTS_URL": "https://app.example.org/my-events",
	}))
	require.NoError(t, err)
	assert.Equal(t, ConfirmationEmailConfig{Enabled: true, From: "events@lfx.linuxfoundation.org", FromName: "LFX Events",
		ReplyTo: "help@example.org", MyEventsURL: "https://app.example.org/my-events"}, cfg.ConfirmationEmail)

	cfg, err = loadFromEnv(getenv(map[string]string{"CONFIRMATION_EMAIL_ENABLED": "true",
		"CONFIRMATION_EMAIL_MY_EVENTS_URL": "https://app.example.org/my-events"}))
	require.NoError(t, err, "the sender defaults to the email service's")
	assert.Empty(t, cfg.ConfirmationEmail.From)
}

func TestConfirmationEmailSettingsAreValidated(t *testing.T) {
	tests := map[string]struct {
		key, value, want string
	}{
		"invalid switch":       {"CONFIRMATION_EMAIL_ENABLED", "maybe", "CONFIRMATION_EMAIL_ENABLED must be a boolean"},
		"no link":              {"CONFIRMATION_EMAIL_MY_EVENTS_URL", "", "CONFIRMATION_EMAIL_MY_EVENTS_URL must be an https URL"},
		"plain-HTTP link":      {"CONFIRMATION_EMAIL_MY_EVENTS_URL", "http://app.example.org", "CONFIRMATION_EMAIL_MY_EVENTS_URL"},
		"link without a host":  {"CONFIRMATION_EMAIL_MY_EVENTS_URL", "https:///my-events", "CONFIRMATION_EMAIL_MY_EVENTS_URL"},
		"unparsable link":      {"CONFIRMATION_EMAIL_MY_EVENTS_URL", "https://[::1", "CONFIRMATION_EMAIL_MY_EVENTS_URL"},
		"invalid from":         {"CONFIRMATION_EMAIL_FROM", "not an address", "CONFIRMATION_EMAIL_FROM must be a bare email address"},
		"named from":           {"CONFIRMATION_EMAIL_FROM", "LFX <events@example.org>", "CONFIRMATION_EMAIL_FROM must be"},
		"invalid reply-to":     {"CONFIRMATION_EMAIL_REPLY_TO", "help@", "CONFIRMATION_EMAIL_REPLY_TO must be a bare email address"},
		"multi-line from name": {"CONFIRMATION_EMAIL_FROM_NAME", "LFX\nBcc: x@example.com", "CONFIRMATION_EMAIL_FROM_NAME must be one line"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			env := map[string]string{"CONFIRMATION_EMAIL_ENABLED": "true",
				"CONFIRMATION_EMAIL_MY_EVENTS_URL": "https://app.example.org/my-events"}
			env[tt.key] = tt.value
			_, err := loadFromEnv(getenv(env))
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestFormReuseDefaultsToFiveMinutes(t *testing.T) {
	cfg, err := loadFromEnv(getenv(nil))
	require.NoError(t, err)
	assert.Equal(t, 5*time.Minute, cfg.FormReuse)

	for v, want := range map[string]time.Duration{"0": 0, "0s": 0, "90s": 90 * time.Second, "1h": time.Hour} {
		cfg, err = loadFromEnv(getenv(map[string]string{"REGISTRATION_FORM_REUSE": v}))
		require.NoError(t, err, v)
		assert.Equal(t, want, cfg.FormReuse, v)
	}
	for _, v := range []string{"-1s", "61m", "five minutes", "5"} {
		_, err = loadFromEnv(getenv(map[string]string{"REGISTRATION_FORM_REUSE": v}))
		require.ErrorContains(t, err, "REGISTRATION_FORM_REUSE", v)
	}
}

func TestRegistrationDiscountsAreOffUnlessSwitchedOn(t *testing.T) {
	cfg, err := loadFromEnv(getenv(nil))
	require.NoError(t, err)
	assert.False(t, cfg.RegistrationDiscounts)

	cfg, err = loadFromEnv(getenv(map[string]string{"REGISTRATION_DISCOUNTS_ENABLED": "true"}))
	require.NoError(t, err)
	assert.True(t, cfg.RegistrationDiscounts)

	_, err = loadFromEnv(getenv(map[string]string{"REGISTRATION_DISCOUNTS_ENABLED": "maybe"}))
	require.ErrorContains(t, err, "REGISTRATION_DISCOUNTS_ENABLED")
}
