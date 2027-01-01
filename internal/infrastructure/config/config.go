// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package config provides application configuration loaded from CLI flags and environment variables.
package config

import (
	"crypto/rsa"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"math"
	"net/mail"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/snowflake"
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
	// RegistrationDiscounts turns on discount codes in native registration
	// (lfx-self-serve#6555): POST .../discount-check and the discount_code
	// of a submission. Needs native registration and Cvent scopes the
	// registration app may lack (README).
	RegistrationDiscounts bool
	// WebsiteEventsURL is the events website's list of events; empty turns
	// it off.
	WebsiteEventsURL string
	// WebsiteEventLogos adds the website's event logos to public pages.
	WebsiteEventLogos bool
	// WebsiteDescriptions gives public pages the events website's
	// description rather than Cvent's. It is on unless turned off.
	WebsiteDescriptions bool
	// CompanyCodes turns on company codes (#145). It needs native registration.
	CompanyCodes bool
	// CompanyCodesBucket is the KV bucket of company code records.
	CompanyCodesBucket string
	// CompanyCodesRegisterBaseURL is the site the shared-code email links to.
	// Empty turns sharing off.
	CompanyCodesRegisterBaseURL string
	// FormReuse is how long an event's form read from Cvent is reused by
	// form opens and submissions on every replica; 0 reads Cvent every time.
	FormReuse time.Duration
	// ConfirmationEmail configures the LFX confirmation email (#17).
	ConfirmationEmail ConfirmationEmailConfig
	// Snowflake configures the read of the platform's LFX to Cvent event
	// mapping. It is off while its account is unset, and while its settings
	// are invalid.
	Snowflake SnowflakeConfig
	// SnowflakeProblem says why Snowflake settings that were given are not
	// used. The map is optional, so a bad setting turns it off rather than
	// stopping the service. It never quotes a value.
	SnowflakeProblem error

	Registrations *Registrations
}

// SnowflakeConfig configures the read-only Snowflake user the platform's
// event table is read with.
type SnowflakeConfig struct {
	Account    string
	User       string
	Role       string
	Warehouse  string
	PrivateKey *rsa.PrivateKey
}

// Enabled reports whether the event mapping is read.
func (c SnowflakeConfig) Enabled() bool { return c.Account != "" }

// LogValue keeps the private key out of logs.
func (c SnowflakeConfig) LogValue() slog.Value {
	return slog.GroupValue(slog.Bool("enabled", c.Enabled()), slog.String("account", c.Account),
		slog.String("user", c.User), slog.String("role", c.Role), slog.String("warehouse", c.Warehouse),
		slog.Bool("private_key_set", c.PrivateKey != nil))
}

// accountIdentifier reduces an account given as its URL or host to the
// account identifier, such as ORG-ACCOUNT.
func accountIdentifier(s string) string {
	lower := strings.ToLower(s)
	for _, prefix := range []string{"https://", "http://"} {
		if strings.HasPrefix(lower, prefix) {
			s, lower = s[len(prefix):], lower[len(prefix):]
		}
	}
	s, lower = strings.TrimRight(s, "/"), strings.TrimRight(lower, "/")
	if strings.HasSuffix(lower, ".snowflakecomputing.com") {
		s = s[:len(s)-len(".snowflakecomputing.com")]
	}
	return s
}

// snowflakeIdentifier matches the account and object names the Snowflake
// settings hold.
var snowflakeIdentifier = regexp.MustCompile(`^[A-Za-z0-9_$.-]{1,255}$`)

// loadSnowflake reads the Snowflake settings: all unset, or all set, the
// private key one that parses.
func loadSnowflake(getenv func(string) string) (SnowflakeConfig, []error) {
	names := []string{constants.EnvSnowflakeAccount, constants.EnvSnowflakeUser, constants.EnvSnowflakeRole,
		constants.EnvSnowflakeWarehouse, constants.EnvSnowflakePrivateKey}
	values := make([]string, len(names))
	var missing []string
	for i, name := range names {
		values[i] = strings.TrimSpace(getenv(name))
		if values[i] == "" {
			missing = append(missing, name)
		}
	}
	values[0] = accountIdentifier(values[0])
	switch len(missing) {
	case len(names):
		return SnowflakeConfig{}, nil
	case 0:
	default:
		return SnowflakeConfig{}, []error{fmt.Errorf("%s: set all of %s, or none", strings.Join(missing, ", "),
			strings.Join(names, ", "))}
	}
	var errs []error
	for i, name := range names[:4] {
		if !snowflakeIdentifier.MatchString(values[i]) {
			errs = append(errs, fmt.Errorf("%s must be a Snowflake identifier", name))
		}
	}
	key, err := snowflake.ParsePrivateKey(values[4])
	if err != nil {
		errs = append(errs, fmt.Errorf("%s: %w", constants.EnvSnowflakePrivateKey, err))
	}
	return SnowflakeConfig{Account: values[0], User: values[1], Role: values[2], Warehouse: values[3],
		PrivateKey: key}, errs
}

// ConfirmationEmailConfig configures the LFX confirmation email of
// registrations made here. None of it is secret.
type ConfirmationEmailConfig struct {
	Enabled bool
	// From and FromName are the sender; empty for the email service's
	// default.
	From     string
	FromName string
	// ReplyTo is the Reply-To address; empty for none.
	ReplyTo string
	// MyEventsURL is the https link to the person's registrations.
	MyEventsURL string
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

	cfg.WebsiteEventsURL = websiteEventsURL(os.LookupEnv)

	portF := flag.String("p", cfg.Port, "listen port")
	hostF := flag.String("bind", cfg.Host, "interface to bind on")
	dbgF := flag.Bool("d", cfg.Debug, "enable debug logging")
	flag.Parse()

	cfg.Port = *portF
	cfg.Host = *hostF
	cfg.Debug = *dbgF
	return cfg, nil
}

// websiteEventsURL tells an unset setting, the default, from an empty one, off.
func websiteEventsURL(lookup func(string) (string, bool)) string {
	if v, ok := lookup(constants.EnvWebsiteEventsURL); ok {
		return strings.TrimSpace(v)
	}
	return constants.DefaultWebsiteEventsURL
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
	cfg.WebsiteEventLogos = getenv(constants.EnvWebsiteEventLogosEnabled) == "" ||
		boolean(constants.EnvWebsiteEventLogosEnabled)
	cfg.RegistrationCancel = boolean(constants.EnvRegistrationCancelEnabled)
	cfg.RegistrationEdit = boolean(constants.EnvRegistrationEditEnabled)
	cfg.RegistrationDiscounts = boolean(constants.EnvRegistrationDiscountsEnabled)
	cfg.CompanyCodes = boolean(constants.EnvCompanyCodesEnabled)
	// On unless turned off.
	cfg.WebsiteDescriptions = getenv(constants.EnvWebsiteDescriptionsEnabled) == "" ||
		boolean(constants.EnvWebsiteDescriptionsEnabled)
	cfg.CompanyCodesBucket = env(constants.EnvCompanyCodesBucket, constants.DefaultCompanyCodesBucket)
	cfg.FormReuse = constants.DefaultRegistrationFormReuse
	if v := getenv(constants.EnvRegistrationFormReuse); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 || d > constants.MaxRegistrationFormReuse {
			errs = append(errs, fmt.Errorf("%s must be a duration from 0 to %s",
				constants.EnvRegistrationFormReuse, constants.MaxRegistrationFormReuse))
		} else {
			cfg.FormReuse = d
		}
	}
	cfg.ConfirmationEmail = ConfirmationEmailConfig{
		Enabled:     boolean(constants.EnvConfirmationEmailEnabled),
		From:        strings.TrimSpace(getenv(constants.EnvConfirmationEmailFrom)),
		FromName:    strings.TrimSpace(getenv(constants.EnvConfirmationEmailFromName)),
		ReplyTo:     strings.TrimSpace(getenv(constants.EnvConfirmationEmailReplyTo)),
		MyEventsURL: strings.TrimSpace(getenv(constants.EnvConfirmationEmailMyEventsURL)),
	}
	errs = append(errs, cfg.ConfirmationEmail.validate()...)
	if base := strings.TrimSpace(getenv(constants.EnvCompanyCodesRegisterBaseURL)); base != "" {
		if u, err := url.Parse(base); err != nil || u.Scheme != "https" || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
			errs = append(errs, fmt.Errorf("%s must be an https URL", constants.EnvCompanyCodesRegisterBaseURL))
		} else {
			cfg.CompanyCodesRegisterBaseURL = strings.TrimSuffix(base, "/")
		}
	} else if u, err := url.Parse(cfg.ConfirmationEmail.MyEventsURL); err == nil && u.Scheme == "https" && u.Host != "" {
		// My Events is on the site that serves registration.
		cfg.CompanyCodesRegisterBaseURL = "https://" + u.Host
	}

	if sf, sfErrs := loadSnowflake(getenv); len(sfErrs) > 0 {
		cfg.SnowflakeProblem = errors.Join(sfErrs...)
	} else {
		cfg.Snowflake = sf
	}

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
	allowed, err := ParseAllowedPrincipals(constants.EnvRegistrationAllowedPrincipals,
		getenv(constants.EnvRegistrationAllowedPrincipals))
	if err != nil {
		return nil, err
	}
	onBehalf, err := ParseAllowedPrincipals(constants.EnvRegistrationOnBehalfAllowedPrincipals,
		getenv(constants.EnvRegistrationOnBehalfAllowedPrincipals))
	if err != nil {
		return nil, err
	}
	cfg.Registrations = registrations.WithAllowedPrincipals(allowed).WithOnBehalfPrincipals(onBehalf)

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

// validate checks the settings used while the email is on.
func (c ConfirmationEmailConfig) validate() []error {
	if !c.Enabled {
		return nil
	}
	var errs []error
	for _, f := range [][2]string{
		{constants.EnvConfirmationEmailFrom, c.From},
		{constants.EnvConfirmationEmailReplyTo, c.ReplyTo},
	} {
		key, v := f[0], f[1]
		if a, err := mail.ParseAddress(v); v != "" && (err != nil || a.Address != v) {
			errs = append(errs, fmt.Errorf("%s must be a bare email address", key))
		}
	}
	if strings.ContainsFunc(c.FromName, unicode.IsControl) {
		errs = append(errs, fmt.Errorf("%s must be one line", constants.EnvConfirmationEmailFromName))
	}
	if u, err := url.Parse(c.MyEventsURL); err != nil || u.Scheme != "https" || u.Host == "" {
		errs = append(errs, fmt.Errorf("%s must be an https URL when %s is on",
			constants.EnvConfirmationEmailMyEventsURL, constants.EnvConfirmationEmailEnabled))
	}
	return errs
}
