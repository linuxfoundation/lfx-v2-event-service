// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package constants defines application-wide constants.
package constants

import "time"

// ServiceName identifies this service to NATS and in logs.
const ServiceName = "lfx-v2-event-service"

// Environment variable names
const (
	EnvPort  = "PORT"
	EnvHost  = "HOST"
	EnvDebug = "DEBUG"

	EnvJWKSURL  = "JWKS_URL"
	EnvAudience = "JWT_AUDIENCE"
	EnvIssuer   = "JWT_ISSUER"
	// EnvMockLocalPrincipal disables JWT validation and authenticates every
	// request as this principal. Local development only.
	EnvMockLocalPrincipal = "JWT_AUTH_DISABLED_MOCK_LOCAL_PRINCIPAL"
	EnvMockLocalEmail     = "JWT_AUTH_DISABLED_MOCK_LOCAL_EMAIL"

	EnvNATSURL           = "NATS_URL"
	EnvNATSTimeout       = "NATS_TIMEOUT"
	EnvNATSMaxReconnect  = "NATS_MAX_RECONNECT"
	EnvNATSReconnectWait = "NATS_RECONNECT_WAIT"

	EnvCventBaseURL      = "CVENT_BASE_URL"
	EnvCventClientID     = "CVENT_CLIENT_ID"
	EnvCventClientSecret = "CVENT_CLIENT_SECRET"
	EnvCventTimeout      = "CVENT_TIMEOUT"
	// EnvCventRequestsPerSecond paces the Cvent calls of each replica.
	EnvCventRequestsPerSecond = "CVENT_REQUESTS_PER_SECOND"
	// EnvCventBackgroundRequestsPerSecond paces each replica's background
	// Cvent reads (reconciliation and contact checks), on their own budget.
	EnvCventBackgroundRequestsPerSecond = "CVENT_BACKGROUND_REQUESTS_PER_SECOND"

	// EnvRegistrationEnabled is the global switch for native registration.
	EnvRegistrationEnabled = "REGISTRATION_ENABLED"
	// EnvEventRegistrationConfig holds the per-event registration settings as JSON.
	EnvEventRegistrationConfig = "EVENT_REGISTRATION_CONFIG"
	// EnvRegistrationAllowedPrincipals lists, separated by commas, the
	// principals (LFIDs) that may register for an event configured as
	// restricted. Set it from a Secret: it names people.
	EnvRegistrationAllowedPrincipals = "REGISTRATION_ALLOWED_PRINCIPALS"
	// EnvRegistrationOnBehalfAllowedPrincipals lists, in the same form, the
	// principals that may register other people. Empty allows no one. Set it
	// from a Secret: it names people.
	EnvRegistrationOnBehalfAllowedPrincipals = "REGISTRATION_ON_BEHALF_ALLOWED_PRINCIPALS"
	// EnvRegistrationStateBucket is the NATS KV bucket of registration attempts.
	EnvRegistrationStateBucket = "REGISTRATION_STATE_BUCKET"
	// EnvCompanyCodesEnabled turns on company codes (#145): creating, listing
	// and revealing them, counting their uses and publishing them to the index.
	EnvCompanyCodesEnabled = "COMPANY_CODES_ENABLED"
	// EnvCompanyCodesBucket is the NATS KV bucket of company code records.
	EnvCompanyCodesBucket = "COMPANY_CODES_BUCKET"
	// EnvRegistrationStateKey is the base64 32-byte key protecting identity in
	// registration attempt state.
	EnvRegistrationStateKey = "REGISTRATION_STATE_KEY"

	// EnvCventWebhookToken is the token Cvent sends in the Authorization
	// header of webhook requests. Unset turns the webhook endpoints off.
	EnvCventWebhookToken = "CVENT_WEBHOOK_TOKEN"
	// EnvCventWebhookStream is the JetStream stream webhook work is queued in.
	EnvCventWebhookStream = "CVENT_WEBHOOK_STREAM"
	// EnvIndexPublishingEnabled turns on publishing registrations to the LFX
	// index and FGA (#12). Off by default.
	EnvIndexPublishingEnabled = "INDEX_PUBLISHING_ENABLED"
	// EnvRegistrationCancelEnabled turns on cancelling registrations through
	// the API (#14). Off by default.
	EnvRegistrationCancelEnabled = "REGISTRATION_CANCEL_ENABLED"
	// EnvRegistrationDiscountsEnabled turns on discount codes in native
	// registration (lfx-self-serve#6555). Off by default. It needs a Cvent
	// app with extra scopes; see the README.
	EnvRegistrationDiscountsEnabled = "REGISTRATION_DISCOUNTS_ENABLED"
	// EnvRegistrationFormReuse is how long an event's form read from Cvent
	// is reused by form opens and submissions on every replica (Go
	// duration); 0 reads Cvent every time.
	EnvRegistrationFormReuse = "REGISTRATION_FORM_REUSE"
	// EnvRegistrationEditEnabled turns on editing registrations' answers
	// through the API (#14). Off by default.
	EnvRegistrationEditEnabled = "REGISTRATION_EDIT_ENABLED"
	// EnvConfirmationEmailEnabled turns on the LFX confirmation email of
	// registrations made here (#17). Off by default.
	EnvConfirmationEmailEnabled = "CONFIRMATION_EMAIL_ENABLED"
	// EnvConfirmationEmailFrom and EnvConfirmationEmailFromName are the
	// email's sender address and display name; unset for the email
	// service's default.
	EnvConfirmationEmailFrom     = "CONFIRMATION_EMAIL_FROM"
	EnvConfirmationEmailFromName = "CONFIRMATION_EMAIL_FROM_NAME"
	// EnvConfirmationEmailReplyTo is the email's Reply-To address; unset for
	// none.
	EnvConfirmationEmailReplyTo = "CONFIRMATION_EMAIL_REPLY_TO"
	// EnvConfirmationEmailMyEventsURL is the https link to the person's
	// registrations in the email. Required when the email is on.
	EnvConfirmationEmailMyEventsURL = "CONFIRMATION_EMAIL_MY_EVENTS_URL"

	// EnvSnowflakeAccount, EnvSnowflakeUser, EnvSnowflakeRole,
	// EnvSnowflakeWarehouse and EnvSnowflakePrivateKey configure the
	// read-only Snowflake user the platform's LFX to Cvent event mapping is
	// read with. Unset turns the mapping off; the private key is an RSA key
	// in PEM, given as is or base64 encoded.
	EnvSnowflakeAccount    = "SNOWFLAKE_ACCOUNT"
	EnvSnowflakeUser       = "SNOWFLAKE_USER"
	EnvSnowflakeRole       = "SNOWFLAKE_ROLE"
	EnvSnowflakeWarehouse  = "SNOWFLAKE_WAREHOUSE"
	EnvSnowflakePrivateKey = "SNOWFLAKE_PRIVATE_KEY"
)

// Default values
const (
	DefaultHost     = "0.0.0.0"
	DefaultHTTPPort = "8080"

	DefaultJWKSURL  = "http://heimdall:4457/.well-known/jwks"
	DefaultAudience = "lfx-v2-event-service"
	DefaultIssuer   = "heimdall"

	DefaultNATSURL     = "nats://nats:4222"
	DefaultNATSTimeout = 10 * time.Second
	// DefaultNATSMaxReconnect retries forever (-1); a connection that gives up
	// never recovers.
	DefaultNATSMaxReconnect  = -1
	DefaultNATSReconnectWait = 2 * time.Second

	DefaultCventTimeout = 10 * time.Second
	// DefaultCventRequestsPerSecond is per replica. Cvent's limit applies to
	// the whole account (25/s on LF's Premium tier), shared with every replica
	// and other integration on it.
	DefaultCventRequestsPerSecond = 5.0
	// DefaultRegistrationFormReuse covers filling in the form: a submission
	// within it reuses the read the form was opened from.
	DefaultRegistrationFormReuse = 5 * time.Minute
	// MaxRegistrationFormReuse bounds how stale a reused form read can be.
	MaxRegistrationFormReuse = time.Hour
	// DefaultCventBackgroundRequestsPerSecond keeps background reads well
	// below the user-facing ones.
	DefaultCventBackgroundRequestsPerSecond = 1.0

	DefaultRegistrationStateBucket = "event-registrations"
	// DefaultCompanyCodesBucket is the NATS KV bucket of company code records.
	DefaultCompanyCodesBucket = "event-company-codes"
	DefaultCventWebhookStream = "event-cvent-webhooks"

	// DefaultSnowflakeTimeout bounds one read of the event mapping.
	DefaultSnowflakeTimeout = time.Minute
)

// AuthUserMetadataSubject is the platform auth service's NATS request/reply
// subject that returns a person's LFX profile.
const AuthUserMetadataSubject = "lfx.auth-service.user_metadata.read"

// AuthEmailToUsernameSubject is the platform auth service's NATS
// request/reply subject that returns the username of the account holding an
// email, verified, as its primary or a linked address.
const AuthEmailToUsernameSubject = "lfx.auth-service.email_to_username"

// MemberB2BOrgLookupSubject is the member service's request/reply subject that
// reads an organization by id.
const MemberB2BOrgLookupSubject = "lfx.member.b2b_org_lookup"

// AuthUserEmailsSubject is the auth service's request/reply subject that reads
// a person's email addresses.
const AuthUserEmailsSubject = "lfx.auth-service.user_emails.read"

// The project service's request/reply subjects that read one attribute of a
// project by UID.
const (
	ProjectGetNameSubject      = "lfx.projects-api.get_name"
	ProjectGetLogoSubject      = "lfx.projects-api.get_logo"
	ProjectGetParentUIDSubject = "lfx.projects-api.get_parent_uid"
)

// V1MappingSubject is lfx-v1-sync-helper's request/reply subject that answers
// a v1 to v2 ID mapping key, such as "project.sfid.<sfid>".
const V1MappingSubject = "lfx.lookup_v1_mapping"

// AccessCheckSubject is fga-sync's request/reply subject that checks
// relationships, one "object#relation@user:principal" line each.
const AccessCheckSubject = "lfx.access_check.request"

// AnonymousPrincipal is the principal of a caller who is not signed in.
const AnonymousPrincipal = "_anonymous"

// EnvCompanyCodesRegisterBaseURL is the site whose registration pages the
// shared-code email links to; empty uses the confirmation email's site.
const EnvCompanyCodesRegisterBaseURL = "COMPANY_CODES_REGISTER_BASE_URL"

// EnvWebsiteEventLogosEnabled puts the events website's event logos on public
// pages. On unless set false.
const EnvWebsiteEventLogosEnabled = "WEBSITE_EVENT_LOGOS_ENABLED"

// EnvWebsiteEventsURL is the events website's list of events, whose slugs,
// images and descriptions public pages take. Unset means
// DefaultWebsiteEventsURL, set and empty turns it off.
const (
	EnvWebsiteEventsURL     = "WEBSITE_EVENTS_URL"
	DefaultWebsiteEventsURL = "https://events.linuxfoundation.org/wp-json/lfevents/v1/events"
)

// EnvWebsiteDescriptionsEnabled, set to false, keeps Cvent's description on
// public pages instead of the events website's.
const EnvWebsiteDescriptionsEnabled = "WEBSITE_DESCRIPTIONS_ENABLED"
