// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package config provides application configuration loaded from CLI flags and environment variables.
package config

import (
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-event-service/pkg/constants"
)

// Config holds application configuration.
type Config struct {
	Host  string
	Port  string
	Debug bool

	JWT   JWTConfig
	NATS  NATSConfig
	Cvent CventConfig
	State StateConfig
	// Webhook configures the Cvent webhook endpoints.
	Webhook WebhookConfig
	// IndexPublishing turns on publishing registrations to the LFX index and
	// FGA (#12).
	IndexPublishing bool
	// RegistrationCancel turns on DELETE /registrations/{registration_uid}
	// (#14). It needs native registration.
	RegistrationCancel bool
	// RegistrationEdit turns on PUT /registrations/{registration_uid} and
	// its form (#14). It needs native registration.
	RegistrationEdit bool

	Registrations *Registrations
}

// JWTConfig configures validation of the Heimdall-issued JWT.
type JWTConfig struct {
	JWKSURL  string
	Audience string
	Issuer   string
	// MockLocalPrincipal, when set, disables JWT validation and authenticates
	// every request as this principal. Local development only.
	MockLocalPrincipal string
	MockLocalEmail     string
}

// NATSConfig configures the NATS connection.
type NATSConfig struct {
	URL           string
	Timeout       time.Duration
	MaxReconnect  int
	ReconnectWait time.Duration
}

// CventConfig configures the Cvent API client.
type CventConfig struct {
	// BaseURL is the regional Cvent API host, for example the North America or
	// Europe platform host of LF's account.
	BaseURL      string
	ClientID     string
	ClientSecret string
	Timeout      time.Duration
	// RequestsPerSecond paces the calls of this replica.
	RequestsPerSecond float64
	// BackgroundRequestsPerSecond paces this replica's background reads,
	// apart from user requests.
	BackgroundRequestsPerSecond float64
}

// LogValue keeps the client secret out of logs.
func (c CventConfig) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("base_url", c.BaseURL),
		slog.Bool("client_id_set", c.ClientID != ""),
		slog.Bool("client_secret_set", c.ClientSecret != ""),
		slog.Duration("timeout", c.Timeout),
		slog.Float64("requests_per_second", c.RequestsPerSecond),
		slog.Float64("background_requests_per_second", c.BackgroundRequestsPerSecond),
	)
}

// StateConfig configures the durable registration attempt state.
type StateConfig struct {
	// Bucket is the NATS KV bucket, provisioned by the Helm chart.
	Bucket string
	// Key protects identity in the state: it keys the hashes in KV keys and
	// encrypts the principal and confirmation number. It is StateKeyLength
	// bytes and comes from the approved secret store.
	Key []byte
}

// WebhookConfig configures the Cvent webhook endpoints.
type WebhookConfig struct {
	// Token is the token Cvent sends in the Authorization header. Empty
	// turns the endpoints off.
	Token string
	// Stream is the JetStream stream webhook work is queued in, provisioned
	// by the Helm chart.
	Stream string
}

// Webhook token bounds: Cvent accepts at most 150 characters, and a shorter
// token than 32 would be guessable.
const (
	minWebhookTokenLength = 32
	maxWebhookTokenLength = 150
)

// Enabled reports whether the webhook endpoints are on.
func (c WebhookConfig) Enabled() bool { return c.Token != "" }

// LogValue keeps the webhook token out of logs.
func (c WebhookConfig) LogValue() slog.Value {
	return slog.GroupValue(slog.Bool("enabled", c.Enabled()), slog.String("stream", c.Stream))
}

// StateKeyLength is the length in bytes of the registration state key.
const StateKeyLength = 32

// LogValue keeps the state key out of logs.
func (c StateConfig) LogValue() slog.Value {
	return slog.GroupValue(slog.String("bucket", c.Bucket), slog.Bool("key_set", len(c.Key) > 0))
}

// LoadConfig loads configuration from CLI flags, then environment variables, then defaults.
// Priority: CLI flags > env vars > defaults.
func LoadConfig() (*Config, error) {
	slog.Info("loading application configuration")

	cfg, err := loadFromEnv(os.Getenv)
	if err != nil {
		return nil, err
	}

	portF := flag.String("p", cfg.Port, "listen port")
	hostF := flag.String("bind", cfg.Host, "interface to bind on")
	dbgF := flag.Bool("d", cfg.Debug, "enable debug logging")
	flag.Parse()

	cfg.Port = *portF
	cfg.Host = *hostF
	cfg.Debug = *dbgF
	return cfg, nil
}

func loadFromEnv(getenv func(string) string) (*Config, error) {
	env := func(key, def string) string {
		if v := getenv(key); v != "" {
			return v
		}
		return def
	}

	var errs []error
	duration := func(key string, def time.Duration) time.Duration {
		v := getenv(key)
		if v == "" {
			return def
		}
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			errs = append(errs, fmt.Errorf("%s must be a positive duration", key))
			return def
		}
		return d
	}
	integer := func(key string, def int) int {
		v := getenv(key)
		if v == "" {
			return def
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < -1 {
			errs = append(errs, fmt.Errorf("%s must be an integer >= -1", key))
			return def
		}
		return n
	}
	positiveFloat := func(key string, def float64) float64 {
		v := getenv(key)
		if v == "" {
			return def
		}
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || !(f > 0) || math.IsInf(f, 0) {
			errs = append(errs, fmt.Errorf("%s must be a positive number", key))
			return def
		}
		return f
	}
	boolean := func(key string) bool {
		v := getenv(key)
		if v == "" {
			return false
		}
		b, err := strconv.ParseBool(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s must be a boolean", key))
		}
		return b
	}

	cfg := &Config{
		Host:  env(constants.EnvHost, constants.DefaultHost),
		Port:  env(constants.EnvPort, constants.DefaultHTTPPort),
		Debug: getenv(constants.EnvDebug) == "true",
		JWT: JWTConfig{
			JWKSURL:            env(constants.EnvJWKSURL, constants.DefaultJWKSURL),
			Audience:           env(constants.EnvAudience, constants.DefaultAudience),
			Issuer:             env(constants.EnvIssuer, constants.DefaultIssuer),
			MockLocalPrincipal: getenv(constants.EnvMockLocalPrincipal),
			MockLocalEmail:     getenv(constants.EnvMockLocalEmail),
		},
		NATS: NATSConfig{
			URL:           env(constants.EnvNATSURL, constants.DefaultNATSURL),
			Timeout:       duration(constants.EnvNATSTimeout, constants.DefaultNATSTimeout),
			MaxReconnect:  integer(constants.EnvNATSMaxReconnect, constants.DefaultNATSMaxReconnect),
			ReconnectWait: duration(constants.EnvNATSReconnectWait, constants.DefaultNATSReconnectWait),
		},
		Cvent: CventConfig{
			BaseURL:      strings.TrimRight(getenv(constants.EnvCventBaseURL), "/"),
			ClientID:     getenv(constants.EnvCventClientID),
			ClientSecret: getenv(constants.EnvCventClientSecret),
			Timeout:      duration(constants.EnvCventTimeout, constants.DefaultCventTimeout),
			RequestsPerSecond: positiveFloat(constants.EnvCventRequestsPerSecond,
				constants.DefaultCventRequestsPerSecond),
			BackgroundRequestsPerSecond: positiveFloat(constants.EnvCventBackgroundRequestsPerSecond,
				constants.DefaultCventBackgroundRequestsPerSecond),
		},
	}
	enabled := boolean(constants.EnvRegistrationEnabled)
	cfg.State = StateConfig{Bucket: env(constants.EnvRegistrationStateBucket, constants.DefaultRegistrationStateBucket)}
	if raw := getenv(constants.EnvRegistrationStateKey); raw != "" {
		key, err := base64.StdEncoding.DecodeString(raw)
		if err != nil || len(key) != StateKeyLength {
			errs = append(errs, fmt.Errorf("%s must be %d bytes, base64 encoded", constants.EnvRegistrationStateKey, StateKeyLength))
		}
		cfg.State.Key = key
	}

	cfg.IndexPublishing = boolean(constants.EnvIndexPublishingEnabled)
	cfg.RegistrationCancel = boolean(constants.EnvRegistrationCancelEnabled)
	cfg.RegistrationEdit = boolean(constants.EnvRegistrationEditEnabled)

	cfg.Webhook = WebhookConfig{
		Token:  getenv(constants.EnvCventWebhookToken),
		Stream: env(constants.EnvCventWebhookStream, constants.DefaultCventWebhookStream),
	}
	if t := cfg.Webhook.Token; t != "" && (len(t) < minWebhookTokenLength || len(t) > maxWebhookTokenLength ||
		strings.ContainsFunc(t, func(r rune) bool { return r <= ' ' || r >= 0x7f })) {
		errs = append(errs, fmt.Errorf("%s must be %d to %d printable ASCII characters without spaces",
			constants.EnvCventWebhookToken, minWebhookTokenLength, maxWebhookTokenLength))
	}

	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}

	registrations, err := ParseRegistrations(enabled, getenv(constants.EnvEventRegistrationConfig))
	if err != nil {
		return nil, err
	}
	cfg.Registrations = registrations

	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Configured reports whether Cvent's base URL and credentials are set.
func (c CventConfig) Configured() bool {
	return c.BaseURL != "" && c.ClientID != "" && c.ClientSecret != ""
}

// RecoveryConfigured reports whether Cvent and the state key are set, so
// attempts already recorded can still be reconciled while native registration
// is switched off.
func (c *Config) RecoveryConfigured() bool {
	return c.Cvent.Configured() && len(c.State.Key) == StateKeyLength
}

func (c *Config) validate() error {
	var errs []error
	if c.JWT.MockLocalPrincipal == "" {
		if c.JWT.JWKSURL == "" || c.JWT.Audience == "" {
			errs = append(errs, fmt.Errorf("%s and %s are required", constants.EnvJWKSURL, constants.EnvAudience))
		} else if err := validateHTTPURL(c.JWT.JWKSURL); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", constants.EnvJWKSURL, err))
		}
	}
	if c.NATS.URL == "" {
		errs = append(errs, fmt.Errorf("%s is required", constants.EnvNATSURL))
	}
	if c.Cvent.BaseURL != "" {
		if err := validateHTTPSURL(c.Cvent.BaseURL); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", constants.EnvCventBaseURL, err))
		}
	}
	// Cvent is only called for native registration, so its settings are only
	// required once the global switch is on.
	if c.Registrations.Enabled() {
		if c.Cvent.BaseURL == "" || c.Cvent.ClientID == "" || c.Cvent.ClientSecret == "" {
			errs = append(errs, fmt.Errorf("%s, %s and %s are required when %s is true",
				constants.EnvCventBaseURL, constants.EnvCventClientID, constants.EnvCventClientSecret,
				constants.EnvRegistrationEnabled))
		}
		if len(c.State.Key) != StateKeyLength {
			errs = append(errs, fmt.Errorf("%s is required when %s is true",
				constants.EnvRegistrationStateKey, constants.EnvRegistrationEnabled))
		}
		if c.JWT.MockLocalPrincipal != "" {
			errs = append(errs, fmt.Errorf("%s must not be set when %s is true",
				constants.EnvMockLocalPrincipal, constants.EnvRegistrationEnabled))
		}
	}
	return errors.Join(errs...)
}

// ServerAddress returns the address the HTTP server should bind to.
func (c *Config) ServerAddress() string {
	if c.Host == "*" {
		return ":" + c.Port
	}
	return c.Host + ":" + c.Port
}
