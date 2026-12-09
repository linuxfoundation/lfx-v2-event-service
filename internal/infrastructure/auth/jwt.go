// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package auth validates the Heimdall-issued JWT that identifies the caller.
package auth

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/auth0/go-jwt-middleware/v2/jwks"
	"github.com/auth0/go-jwt-middleware/v2/validator"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"gopkg.in/go-jose/go-jose.v2/jwt"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
)

const (
	// PS256 is the default algorithm of Heimdall's JWT finalizer.
	signatureAlgorithm = validator.PS256
	jwksCacheTTL       = 5 * time.Minute
	jwksClientTimeout  = 10 * time.Second
	allowedClockSkew   = 5 * time.Second
)

// ErrUnauthenticated is returned for a missing or invalid token. The cause is
// logged, not returned, so callers cannot leak validation details.
var ErrUnauthenticated = errors.New("unauthenticated")

// Principal identifies the authenticated caller.
type Principal struct {
	// Principal is the Heimdall principal (the LFID username for users).
	Principal string
	// Email is present when Heimdall resolves it for the user; it is empty for
	// machine or anonymous tokens and is not proof of registration ownership.
	Email string
	// EmailVerified is true when Email is one the identity provider verified.
	// Heimdall puts an email in its JWT only then: its create_jwt finalizer
	// fails the request when the OIDC userinfo says the email is unverified,
	// and forwards no email_verified claim (lfx-v2-argocd
	// values/global/lfx-platform.yaml). A mock principal's email is not.
	EmailVerified bool
	// Impersonated is true when someone else, such as support staff, acts as
	// this principal. Heimdall then adds an act claim naming the actor
	// (lfx-v2-argocd values/global/lfx-platform.yaml); the principal and
	// email stay those of the person impersonated.
	Impersonated bool
}

// heimdallClaims are the custom claims Heimdall adds to the JWT.
type heimdallClaims struct {
	Principal string `json:"principal"`
	Email     string `json:"email"`
	// Act is present only under impersonation. It is kept raw so a present
	// but null or malformed act fails validation instead of reading as no
	// actor.
	Act json.RawMessage `json:"act,omitempty"`
}

// actorClaim is the RFC 8693 actor Heimdall adds under impersonation.
type actorClaim struct {
	Sub      string `json:"sub"`
	Username string `json:"username"`
}

// Validate requires the principal claim.
func (c *heimdallClaims) Validate(_ context.Context) error {
	if c.Principal == "" {
		return errors.New("principal must be provided")
	}
	if c.Act != nil {
		var actor actorClaim
		if err := json.Unmarshal(c.Act, &actor); err != nil ||
			strings.TrimSpace(actor.Sub) == "" || strings.TrimSpace(actor.Username) == "" {
			return errors.New("act must name the actor")
		}
	}
	return nil
}

// JWTAuth validates Heimdall JWTs against the Heimdall JWKS.
type JWTAuth struct {
	validator     *validator.Validator
	mockPrincipal *Principal
}

// NewJWTAuth creates the validator. Keys are fetched lazily and cached, so
// Heimdall does not need to be reachable at startup.
func NewJWTAuth(cfg config.JWTConfig) (*JWTAuth, error) {
	if cfg.MockLocalPrincipal != "" {
		slog.Warn("JWT validation is disabled; every request is authenticated as the mock local principal")
		return &JWTAuth{mockPrincipal: &Principal{Principal: cfg.MockLocalPrincipal, Email: cfg.MockLocalEmail}}, nil
	}

	jwksURL, err := url.Parse(cfg.JWKSURL)
	if err != nil {
		return nil, err
	}
	// The key provider fetches lazily, so an unusable URL would otherwise only
	// surface when the first token is validated.
	if (jwksURL.Scheme != "http" && jwksURL.Scheme != "https") || jwksURL.Host == "" {
		return nil, errors.New("JWKS URL must be an absolute http or https URL")
	}
	issuer, err := url.Parse(cfg.Issuer)
	if err != nil {
		return nil, err
	}
	client := &http.Client{
		Transport: otelhttp.NewTransport(http.DefaultTransport),
		Timeout:   jwksClientTimeout,
	}
	provider := jwks.NewCachingProvider(issuer, jwksCacheTTL,
		jwks.WithCustomJWKSURI(jwksURL), jwks.WithCustomClient(client))

	v, err := validator.New(
		provider.KeyFunc,
		signatureAlgorithm,
		issuer.String(),
		[]string{cfg.Audience},
		validator.WithCustomClaims(func() validator.CustomClaims { return &heimdallClaims{} }),
		validator.WithAllowedClockSkew(allowedClockSkew),
	)
	if err != nil {
		return nil, err
	}
	return &JWTAuth{validator: v}, nil
}

// ParsePrincipal validates the token and returns the caller's identity.
func (j *JWTAuth) ParsePrincipal(ctx context.Context, token string) (Principal, error) {
	if j.mockPrincipal != nil {
		return *j.mockPrincipal, nil
	}
	if token == "" {
		return Principal{}, ErrUnauthenticated
	}

	parsed, err := j.validator.ValidateToken(ctx, token)
	if err != nil {
		// Only the kind of failure: the validator's errors can quote parts
		// of the token, which the caller wrote.
		slog.WarnContext(ctx, "JWT validation failed", "failure", authFailure(err))
		return Principal{}, ErrUnauthenticated
	}
	claims, ok := parsed.(*validator.ValidatedClaims)
	if !ok {
		return Principal{}, ErrUnauthenticated
	}
	custom, ok := claims.CustomClaims.(*heimdallClaims)
	if !ok {
		return Principal{}, ErrUnauthenticated
	}
	return Principal{Principal: custom.Principal, Email: custom.Email, EmailVerified: custom.Email != "",
		Impersonated: custom.Act != nil}, nil
}

// authFailure classifies a validation error without its text. The validator
// wraps every error under a fixed prefix; claim failures are go-jose
// sentinels.
func authFailure(err error) string {
	switch {
	case errors.Is(err, jwt.ErrExpired):
		return "expired"
	case errors.Is(err, jwt.ErrNotValidYet), errors.Is(err, jwt.ErrIssuedInTheFuture):
		return "not_yet_valid"
	case errors.Is(err, jwt.ErrInvalidIssuer):
		return "issuer"
	case errors.Is(err, jwt.ErrInvalidAudience):
		return "audience"
	}
	msg := err.Error()
	for _, f := range []struct{ prefix, kind string }{
		{"invalid token format", "malformed"},
		{"could not parse the token", "malformed"},
		{"signing method is invalid", "algorithm"},
		{"failed to deserialize token claims: error getting the keys", "keys_unavailable"},
		{"failed to deserialize token claims", "signature"},
		{"expected claims not validated", "claims"},
		{"custom claims not validated", "custom_claims"},
	} {
		if strings.HasPrefix(msg, f.prefix) {
			return f.kind
		}
	}
	return "other"
}
