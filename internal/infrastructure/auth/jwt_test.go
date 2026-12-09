// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package auth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	jose "gopkg.in/go-jose/go-jose.v2"
	"gopkg.in/go-jose/go-jose.v2/jwt"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
)

const (
	testAudience = "lfx-v2-event-service"
	testIssuer   = "heimdall"
	testKeyID    = "test-key"
)

func newKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	return key
}

// newJWKSServer serves the public half of key as Heimdall's JWKS.
func newJWKSServer(t *testing.T, key *rsa.PrivateKey) *httptest.Server {
	t.Helper()
	set := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{
		Key: &key.PublicKey, KeyID: testKeyID, Algorithm: string(jose.PS256), Use: "sig",
	}}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(set)
	}))
	t.Cleanup(srv.Close)
	return srv
}

type tokenOptions struct {
	key      *rsa.PrivateKey
	audience string
	issuer   string
	expiry   time.Time
	claims   map[string]any
}

func signToken(t *testing.T, opts tokenOptions) string {
	t.Helper()
	signer, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.PS256, Key: jose.JSONWebKey{Key: opts.key, KeyID: testKeyID}},
		(&jose.SignerOptions{}).WithType("JWT"),
	)
	require.NoError(t, err)
	token, err := jwt.Signed(signer).
		Claims(jwt.Claims{
			Issuer:   opts.issuer,
			Audience: jwt.Audience{opts.audience},
			IssuedAt: jwt.NewNumericDate(time.Now()),
			Expiry:   jwt.NewNumericDate(opts.expiry),
		}).
		Claims(opts.claims).
		CompactSerialize()
	require.NoError(t, err)
	return token
}

func newTestAuth(t *testing.T, jwksURL string) *JWTAuth {
	t.Helper()
	a, err := NewJWTAuth(config.JWTConfig{JWKSURL: jwksURL, Audience: testAudience, Issuer: testIssuer})
	require.NoError(t, err)
	return a
}

func TestParsePrincipal(t *testing.T) {
	key := newKey(t)
	a := newTestAuth(t, newJWKSServer(t, key).URL)
	valid := tokenOptions{
		key:      key,
		audience: testAudience,
		issuer:   testIssuer,
		expiry:   time.Now().Add(time.Hour),
		claims:   map[string]any{"principal": "jdoe", "email": "jdoe@example.com"},
	}

	t.Run("valid token", func(t *testing.T) {
		p, err := a.ParsePrincipal(context.Background(), signToken(t, valid))
		require.NoError(t, err)
		assert.Equal(t, Principal{Principal: "jdoe", Email: "jdoe@example.com", EmailVerified: true}, p,
			"Heimdall issues only verified emails")
	})

	t.Run("token without an email", func(t *testing.T) {
		opts := valid
		opts.claims = map[string]any{"principal": "jdoe"}
		p, err := a.ParsePrincipal(context.Background(), signToken(t, opts))
		require.NoError(t, err)
		assert.Equal(t, Principal{Principal: "jdoe"}, p, "no email, so nothing verified")
	})

	t.Run("impersonated token", func(t *testing.T) {
		opts := valid
		opts.claims = map[string]any{"principal": "jdoe", "email": "jdoe@example.com",
			"act": map[string]any{"sub": "auth0|staff", "username": "staff"}}
		p, err := a.ParsePrincipal(context.Background(), signToken(t, opts))
		require.NoError(t, err)
		assert.Equal(t, Principal{Principal: "jdoe", Email: "jdoe@example.com", EmailVerified: true,
			Impersonated: true}, p, "the person impersonated, marked as such")
	})

	rejected := []struct {
		name   string
		token  func() string
		change func(*tokenOptions)
	}{
		{name: "missing token", token: func() string { return "" }},
		{name: "malformed token", token: func() string { return "not-a-jwt" }},
		{name: "wrong audience", change: func(o *tokenOptions) { o.audience = "another-service" }},
		{name: "wrong issuer", change: func(o *tokenOptions) { o.issuer = "someone-else" }},
		{name: "expired", change: func(o *tokenOptions) { o.expiry = time.Now().Add(-time.Hour) }},
		{name: "missing principal", change: func(o *tokenOptions) { o.claims = map[string]any{"email": "jdoe@example.com"} }},
		{name: "signed by another key", change: func(o *tokenOptions) { o.key = newKey(t) }},
		{name: "unreadable actor", change: func(o *tokenOptions) {
			o.claims = map[string]any{"principal": "jdoe", "act": "staff"}
		}},
		{name: "null actor", change: func(o *tokenOptions) {
			o.claims = map[string]any{"principal": "jdoe", "act": nil}
		}},
		{name: "actor without identity", change: func(o *tokenOptions) {
			o.claims = map[string]any{"principal": "jdoe", "act": map[string]any{"sub": "", "username": "staff"}}
		}},
	}
	for _, tt := range rejected {
		t.Run(tt.name, func(t *testing.T) {
			token := ""
			if tt.token != nil {
				token = tt.token()
			} else {
				opts := valid
				tt.change(&opts)
				token = signToken(t, opts)
			}
			_, err := a.ParsePrincipal(context.Background(), token)
			assert.ErrorIs(t, err, ErrUnauthenticated)
		})
	}
}

func TestNewJWTAuthRejectsUnusableJWKSURL(t *testing.T) {
	for _, jwksURL := range []string{"/jwks", "heimdall:4457/jwks", "ftp://heimdall/jwks", "http:///jwks"} {
		t.Run(jwksURL, func(t *testing.T) {
			_, err := NewJWTAuth(config.JWTConfig{JWKSURL: jwksURL, Audience: testAudience, Issuer: testIssuer})
			assert.Error(t, err)
		})
	}
}

func TestMockLocalPrincipal(t *testing.T) {
	a, err := NewJWTAuth(config.JWTConfig{MockLocalPrincipal: "local-dev", MockLocalEmail: "dev@example.com"})
	require.NoError(t, err)

	p, err := a.ParsePrincipal(context.Background(), "")
	require.NoError(t, err)
	assert.Equal(t, Principal{Principal: "local-dev", Email: "dev@example.com"}, p)
}

// A rejected token is logged by kind of failure only: the validator's errors
// can quote parts of the token, such as a header crafted to hold an email.
func TestRejectedTokensAreLoggedWithoutTheirContent(t *testing.T) {
	const canary = "zq7canary@example.test"
	key := newKey(t)
	a := newTestAuth(t, newJWKSServer(t, key).URL)
	valid := tokenOptions{key: key, audience: testAudience, issuer: testIssuer, expiry: time.Now().Add(time.Hour),
		claims: map[string]any{"principal": "jdoe", "email": canary}}
	crafted := func(header map[string]any) string {
		h, err := json.Marshal(header)
		require.NoError(t, err)
		body := base64.RawURLEncoding.EncodeToString([]byte(`{"principal":"` + canary + `"}`))
		return base64.RawURLEncoding.EncodeToString(h) + "." + body + "." + base64.RawURLEncoding.EncodeToString([]byte(canary))
	}
	expired, other := valid, valid
	expired.expiry = time.Now().Add(-time.Hour)
	other.key = newKey(t)
	for want, token := range map[string]string{
		"malformed": crafted(map[string]any{"alg": []string{canary}, "typ": "JWT", "kid": testKeyID}),
		"algorithm": crafted(map[string]any{"alg": canary, "typ": "JWT", "kid": testKeyID}),
		"expired":   signToken(t, expired),
		"signature": signToken(t, other),
	} {
		var logs bytes.Buffer
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))

		_, err := a.ParsePrincipal(context.Background(), token)

		slog.SetDefault(previous)
		require.ErrorIs(t, err, ErrUnauthenticated, want)
		assert.Contains(t, logs.String(), `"failure":"`+want+`"`)
		assert.NotContains(t, strings.ToLower(logs.String()), canary, want)
	}
}
