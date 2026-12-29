// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	jose "gopkg.in/go-jose/go-jose.v2"
	"gopkg.in/go-jose/go-jose.v2/jwt"

	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/confirmation"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/container"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/webhook"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/constants"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/telemetry"
)

// The privacy regression test (#16) runs the real service, wired by the
// container and served by the production handler stack, against an
// in-process NATS JetStream server, a fake Cvent and a JWKS, with synthetic
// data only. Every value that must never leave its place carries the canary
// mark, and the fake Cvent repeats submitted values in its error bodies. The
// test walks the success, failure, timeout, retry and webhook dead-letter
// paths, checks that each really happened, then looks for every canary in
// every sink: logs, spans, metrics, HTTP responses, every NATS message
// published, and what the KV bucket and streams hold at the end.

// canaryMark starts every synthetic personal value, so any value missed by
// name is still found.
const canaryMark = "zq7canary"

const (
	canaryFreeText       = "zq7canary free text answer"
	canaryAccessibility  = "zq7canary wheelchair access and peanut allergy"
	canaryGiven          = "Zq7canaryGiven"
	canaryFamily         = "Zq7canaryFamily"
	canaryOrg            = "Zq7canary Org"
	canaryJobTitle       = "Zq7canary Title"
	canaryAddress1       = "Zq7canary 1 Main Street"
	canaryAddress2       = "Zq7canary Suite 9"
	canaryCity           = "Zq7canaryCity"
	canaryPostal         = "zq7canaryzip"
	canaryClientSecret   = "zq7canary-cvent-client-secret"
	canaryAccessToken    = "zq7canary-cvent-access-token"
	canaryWebhookToken   = "zq7canary-webhook-token-0123456789abcdef"
	canaryWrongToken     = "zq7canary-wrong-webhook-token-012345678"
	canaryStateKey       = "zq7canary-state-key-32-bytes-xx!"
	canaryAllowedLFID    = "zq7canary-allowed-lfid"
	canaryBaggage        = "zq7canarybaggage"
	canaryClientIP       = "203.0.113.77"
	canaryRequestID      = "7a3cf00dbeef5eed0dd5ca1ab1e5afe07a3cf00dbeef5eed0dd5ca1ab1e5afe0" // a hex token
	canaryUserAgent      = "zq7canary-user-agent"
	canaryTraceState     = "zq7canarytracestate"
	canaryHost           = "zq7canary-host.example.test"
	canaryPath           = "zq7canary-path@example.test"
	canaryMethod         = "ZQ7CANARY-METHOD"
	canaryQuery          = "zq7canary-query@example.test"
	canaryJWTHeader      = "zq7canary-jwt-header@example.test"
	canaryGCLID          = "zq7canarygclid123"
	canaryInviteeEmail   = "zq7canary-invitee@example.test"
	canaryInviteeFirst   = "Zq7canaryInviteeFirst"
	canaryInviteeLast    = "Zq7canaryInviteeLast"
	canaryInviteeAnswer  = "zq7canary invitee answer"
	canaryCventBody      = "zq7canary-raw-cvent-body"
	canaryProfileError   = "zq7canary profile service error"
	canaryMalformed      = "zq7canary malformed answer"
	canaryWrongType      = "zq7canary wrong type answer"
	canaryNotAChoice     = "zq7canary not a choice"
	canaryBadKey         = "zq7canary key with spaces"
	canaryLongValue      = "zq7canary long value"
	canaryWebhookPerson  = "zq7canary-webhook@example.test"
	canaryWebhookBadBody = "zq7canary malformed webhook"
	canaryEditAnswer     = "zq7canary edited accessibility answer"

	cventClientID = "privacy-test-client"
	cventTimeout  = time.Second
)

// TestPrivacyRegression is the automated privacy regression check of #16.
func TestPrivacyRegression(t *testing.T) {
	h := newHarness(t)
	t.Run("success", h.success)
	t.Run("on_behalf", h.onBehalf)
	t.Run("edit", h.edit)
	t.Run("failure", h.failure)
	t.Run("timeout", h.timeout)
	t.Run("retry", h.retry)
	t.Run("webhook_dead_letter", h.webhookDeadLetter)
	t.Run("restricted", h.restricted)
	t.Run("company_codes", h.companyCodes)
	h.checkSinks(t)
}

type canary struct {
	name, value string
}

type sentRequest struct {
	label  string
	header http.Header
	body   []byte
}

type harness struct {
	ctx      context.Context
	eventUID string
	cont     *container.Container
	api      string
	cvent    *fakeCvent
	key      *rsa.PrivateKey

	js jetstream.JetStream
	kv jetstream.KeyValue
	// codesKV holds the company code records.
	codesKV jetstream.KeyValue

	logs   *syncBuffer
	spans  *tracetest.InMemoryExporter
	reader *sdkmetric.ManualReader

	capture   *nats.Subscription
	captureMu sync.Mutex
	captured  []*nats.Msg
	// excluded are the reply subjects of the test's own profile responder:
	// it, not the service, publishes the profile.
	excluded map[string]bool
	indexed  []string
	// emails are the requests the email service received: the one place the
	// registrant's address and first name may go.
	emails []map[string]string
	// lookups are the emails the auth service was asked about: the other
	// place an address may go.
	lookups []string

	canaries  []canary
	responses []sentRequest

	revision string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	ctx := context.Background()
	h := &harness{ctx: ctx, eventUID: uuid.NewString(), excluded: map[string]bool{}}

	// NATS, provisioned as the Helm chart does.
	ns, err := server.NewServer(&server.Options{
		Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true, JetStream: true, StoreDir: t.TempDir(),
	})
	require.NoError(t, err)
	go ns.Start()
	require.True(t, ns.ReadyForConnections(5*time.Second))
	t.Cleanup(ns.Shutdown)

	// Every message from the start, on a connection of its own.
	capConn, err := nats.Connect(ns.ClientURL())
	require.NoError(t, err)
	t.Cleanup(capConn.Close)
	h.capture, err = capConn.Subscribe(">", func(m *nats.Msg) {
		h.captureMu.Lock()
		h.captured = append(h.captured, m)
		h.captureMu.Unlock()
	})
	require.NoError(t, err)
	require.NoError(t, h.capture.SetPendingLimits(-1, -1))
	require.NoError(t, capConn.Flush())

	h.js, err = jetstream.New(capConn)
	require.NoError(t, err)
	h.kv, err = h.js.CreateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket: constants.DefaultRegistrationStateBucket, History: 1, Storage: jetstream.FileStorage,
		MaxValueSize: 65536, MaxBytes: 1 << 30, Compression: true, Replicas: 1,
	})
	require.NoError(t, err)
	_, err = h.js.CreateStream(ctx, jetstream.StreamConfig{
		Name: constants.DefaultCventWebhookStream, Subjects: []string{webhook.SubjectPrefix + ".>"},
		Retention: jetstream.WorkQueuePolicy, Discard: jetstream.DiscardNew, Storage: jetstream.FileStorage,
		Replicas: 1, MaxBytes: 268435456, MaxMsgSize: 4096, Duplicates: time.Hour,
	})
	require.NoError(t, err)
	h.codesKV, err = h.js.CreateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket: constants.DefaultCompanyCodesBucket, History: 1, Storage: jetstream.FileStorage,
		MaxValueSize: 16384, MaxBytes: 1 << 28, Compression: true, Replicas: 1,
	})
	require.NoError(t, err)
	h.startResponders(t, ns.ClientURL())

	// Telemetry and logs, set before anything is built.
	h.logs = &syncBuffer{}
	h.spans = tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(telemetry.RedactingProcessor{}),
		sdktrace.WithSyncer(h.spans))
	h.reader = sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(h.reader))
	prevTP, prevMP, prevProp, prevLog := otel.GetTracerProvider(), otel.GetMeterProvider(),
		otel.GetTextMapPropagator(), slog.Default()
	otel.SetTracerProvider(tp)
	otel.SetMeterProvider(mp)
	otel.SetTextMapPropagator(telemetry.NewPropagator("tracecontext,baggage"))
	slog.SetDefault(slog.New(log.NewHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug})))

	// The fake Cvent is https; the client uses the default transport.
	h.cvent = newFakeCvent()
	cventSrv := httptest.NewTLSServer(h.cvent)
	transport := http.DefaultTransport.(*http.Transport)
	prevTLS := transport.TLSClientConfig
	transport.TLSClientConfig = cventSrv.Client().Transport.(*http.Transport).TLSClientConfig
	t.Cleanup(func() {
		transport.TLSClientConfig = prevTLS
		otel.SetTracerProvider(prevTP)
		otel.SetMeterProvider(prevMP)
		otel.SetTextMapPropagator(prevProp)
		slog.SetDefault(prevLog)
		_ = tp.Shutdown(context.Background())
		_ = mp.Shutdown(context.Background())
	})
	t.Cleanup(cventSrv.Close)

	h.key, err = rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	jwks := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{
		Key: &h.key.PublicKey, KeyID: "privacy-test", Algorithm: string(jose.PS256), Use: "sig",
	}}}
	jwksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, jwks)
	}))
	t.Cleanup(jwksSrv.Close)

	ids := h.cvent.ids
	eventConfig, err := json.Marshal(map[string]any{h.eventUID: map[string]any{
		"enabled":        true,
		"cvent_event_id": ids.event,
		"tickets": []map[string]string{{
			"registration_type_id": ids.regType, "admission_item_id": ids.item, "eligibility": "public",
		}},
		"fallback_url": "https://cvent.example.test/register",
		"questions":    map[string]any{"required": []string{ids.qText}, "reusable": []string{ids.qChoice}},
	}, restrictedEventUID: map[string]any{
		// Restricted to the canary principal alone: everyone else is
		// refused before Cvent is read, so it needs no Cvent event here.
		"enabled":        true,
		"restricted":     true,
		"cvent_event_id": restrictedCventEvent,
		"tickets": []map[string]string{{
			"registration_type_id": ids.regType, "admission_item_id": ids.item, "eligibility": "public",
		}},
		"questions": map[string]any{},
	}})
	require.NoError(t, err)
	stateKey := base64.StdEncoding.EncodeToString([]byte(canaryStateKey))
	// The Snowflake key is configured, so its handling at startup is
	// covered; the event map's reads, a background worker, do not run here.
	sfKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	sfDER, err := x509.MarshalPKCS8PrivateKey(sfKey)
	require.NoError(t, err)
	sfPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: sfDER}))
	for k, v := range map[string]string{
		constants.EnvSnowflakeAccount:                      "example-account",
		constants.EnvSnowflakeUser:                         "LFX_EVENT_SERVICE_USER",
		constants.EnvSnowflakeRole:                         "LFX_EVENT_SERVICE_USER",
		constants.EnvSnowflakeWarehouse:                    "LFX_EVENT_SERVICE_WH",
		constants.EnvSnowflakePrivateKey:                   sfPEM,
		constants.EnvJWKSURL:                               jwksSrv.URL,
		constants.EnvNATSURL:                               ns.ClientURL(),
		constants.EnvCventBaseURL:                          cventSrv.URL,
		constants.EnvCventClientID:                         cventClientID,
		constants.EnvCventClientSecret:                     canaryClientSecret,
		constants.EnvCventTimeout:                          cventTimeout.String(),
		constants.EnvCventRequestsPerSecond:                "1000",
		constants.EnvCventBackgroundRequestsPerSecond:      "1000",
		constants.EnvRegistrationEnabled:                   "true",
		constants.EnvEventRegistrationConfig:               string(eventConfig),
		constants.EnvRegistrationStateKey:                  stateKey,
		constants.EnvRegistrationAllowedPrincipals:         canaryAllowedLFID,
		constants.EnvRegistrationOnBehalfAllowedPrincipals: "lfx-registrar-user",
		constants.EnvCventWebhookToken:                     canaryWebhookToken,
		constants.EnvIndexPublishingEnabled:                "true",
		constants.EnvCompanyCodesEnabled:                   "true",
		constants.EnvRegistrationCancelEnabled:             "true",
		constants.EnvRegistrationEditEnabled:               "true",
		constants.EnvConfirmationEmailEnabled:              "true",
		constants.EnvConfirmationEmailMyEventsURL:          "https://app.example.test/my-events",
		constants.EnvDebug:                                 "",
	} {
		t.Setenv(k, v)
	}

	cfg, err := config.LoadConfig()
	require.NoError(t, err)
	h.cont, err = container.NewContainer(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.cont.Close() })
	require.NotNil(t, h.cont.Registrar)
	require.NotNil(t, h.cont.WebhookWorker)
	require.NotNil(t, h.cont.IndexPublisher)
	require.NotNil(t, h.cont.EmailSender)
	require.NotNil(t, h.cont.CompanyCodes)
	require.NotNil(t, h.cont.CodePublisher)

	apiSrv := httptest.NewServer(newHandler(cfg, svc.NewEndpoints(h.cont.Service)))
	t.Cleanup(apiSrv.Close)
	h.api = apiSrv.URL

	basic := base64.StdEncoding.EncodeToString([]byte(cventClientID + ":" + canaryClientSecret))
	h.addCanary("cvent client secret", canaryClientSecret)
	h.addCanary("cvent basic credentials", basic)
	h.addCanary("cvent access token", canaryAccessToken)
	h.addCanary("webhook token", canaryWebhookToken)
	h.addCanary("state key", canaryStateKey)
	h.addCanary("allowed principal", canaryAllowedLFID)
	h.addCanary("state key (base64)", stateKey)
	h.addCanary("state key (hex)", hex.EncodeToString([]byte(canaryStateKey)))
	h.addCanary("snowflake private key", base64.StdEncoding.EncodeToString(sfDER)[64:128])
	h.addCanary("snowflake private exponent", sfKey.D.String()[:40])
	require.NotNil(t, h.cont.EventMap, "the event map is set up")
	h.addCanary("baggage", canaryBaggage)
	h.addCanary("client IP", canaryClientIP)
	h.addCanary("request ID", canaryRequestID)
	h.addCanary("user agent", canaryUserAgent)
	h.addCanary("tracestate", canaryTraceState)
	h.addCanary("host", canaryHost)
	h.addCanary("path", canaryPath)
	h.addCanary("method", canaryMethod)
	h.addCanary("query", canaryQuery)
	h.addCanary("JWT header", canaryJWTHeader)
	for name, v := range map[string]string{
		"free-text answer": canaryFreeText, "accessibility answer": canaryAccessibility,
		"profile given name": canaryGiven, "profile family name": canaryFamily, "profile company": canaryOrg,
		"profile job title": canaryJobTitle, "profile address1": canaryAddress1,
		"profile address2": canaryAddress2, "profile city": canaryCity, "profile postal code": canaryPostal,
		"ad click ID": canaryGCLID, "webhook invitee email": canaryInviteeEmail,
		"webhook invitee first name": canaryInviteeFirst, "webhook invitee last name": canaryInviteeLast,
		"webhook invitee answer": canaryInviteeAnswer, "raw Cvent body": canaryCventBody,
		"profile service error": canaryProfileError, "wrong webhook token": canaryWrongToken,
		"webhook contact email": canaryWebhookPerson, "edited answer": canaryEditAnswer,
	} {
		h.addCanary(name, v)
	}
	return h
}

// startResponders answers the profile and indexer requests, as the auth
// service and indexer would.
func (h *harness) startResponders(t *testing.T, natsURL string) {
	t.Helper()
	nc, err := nats.Connect(natsURL)
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	_, err = nc.Subscribe(constants.AuthUserMetadataSubject, func(m *nats.Msg) {
		var reply any = map[string]any{"success": true, "data": map[string]string{
			"given_name": canaryGiven, "family_name": canaryFamily, "job_title": canaryJobTitle,
			"organization": canaryOrg, "address": canaryAddress1 + "\n" + canaryAddress2, "city": canaryCity,
			"state_province": "CA", "postal_code": canaryPostal, "country": "US",
		}}
		if string(m.Data) == "lfx-noprofile-user" {
			reply = map[string]any{"success": false,
				"error": canaryProfileError + " for " + canaryMark + "-noprofile@example.test"}
		}
		data, _ := json.Marshal(reply)
		h.captureMu.Lock()
		h.excluded[m.Reply] = true
		h.captureMu.Unlock()
		_ = m.Respond(data)
	})
	require.NoError(t, err)
	// The member service's organizations, and the auth service's addresses.
	_, err = nc.Subscribe(constants.MemberB2BOrgLookupSubject, func(m *nats.Msg) {
		var req map[string]string
		_ = json.Unmarshal(m.Data, &req)
		data, _ := json.Marshal(map[string]any{"id": req["id"], "primary_domain": "example.test"})
		_ = m.Respond(data)
	})
	require.NoError(t, err)
	_, err = nc.Subscribe(constants.AuthUserEmailsSubject, func(m *nats.Msg) {
		h.captureMu.Lock()
		h.excluded[m.Reply] = true
		h.captureMu.Unlock()
		_ = m.Respond([]byte(`{"success":true,"data":{"alternate_emails":[]}}`))
	})
	require.NoError(t, err)
	_, err = nc.Subscribe(constants.AuthEmailToUsernameSubject, func(m *nats.Msg) {
		h.captureMu.Lock()
		h.lookups = append(h.lookups, string(m.Data))
		h.captureMu.Unlock()
		name, ok := strings.CutPrefix(strings.TrimSuffix(string(m.Data), "@example.test"), canaryMark+"-")
		if !ok || name == "nobody" {
			_ = m.Respond([]byte(`{"success":false,"error":"user not found"}`))
			return
		}
		_ = m.Respond([]byte("lfx-" + name + "-user"))
	})
	require.NoError(t, err)
	_, err = nc.Subscribe(confirmation.SendSubject, func(m *nats.Msg) {
		var req map[string]string
		_ = json.Unmarshal(m.Data, &req)
		h.captureMu.Lock()
		h.emails = append(h.emails, req)
		h.captureMu.Unlock()
		if req["group_id"] != "" {
			// As the email service: it accepts only groups it issued.
			_ = m.Respond([]byte(`{"error":"invalid group_id"}`))
			return
		}
		_ = m.Respond([]byte(`{"email_id":"email-` + uuid.NewString() + `","group_id":"grp_` + strings.ReplaceAll(uuid.NewString(), "-", "") + `"}`))
	})
	require.NoError(t, err)
	_, err = nc.Subscribe("lfx.indexer.index.>", func(m *nats.Msg) {
		h.captureMu.Lock()
		h.indexed = append(h.indexed, string(m.Data))
		h.captureMu.Unlock()
		_ = m.Respond([]byte("OK"))
	})
	require.NoError(t, err)
	require.NoError(t, nc.Flush())
}

func (h *harness) addCanary(name, value string) {
	h.canaries = append(h.canaries, canary{name: name, value: value})
}

type person struct {
	name, principal, email, token string
}

// person is a synthetic registrant with a signed Heimdall token.
func (h *harness) person(t *testing.T, name string) person {
	t.Helper()
	p := person{name: name, principal: "lfx-" + name + "-user", email: canaryMark + "-" + name + "@example.test"}
	p.token = h.sign(t, h.key, map[string]any{"principal": p.principal, "email": p.email}, time.Now().Add(time.Hour))
	h.addCanary("email of "+name, p.email)
	h.addToken("JWT of "+name, p.token)
	return p
}

func (h *harness) addToken(name, token string) {
	h.addCanary(name, token)
	parts := strings.Split(token, ".")
	if len(parts) == 3 {
		h.addCanary(name+" (claims)", parts[1])
		h.addCanary(name+" (signature)", parts[2])
	}
}

func (h *harness) sign(t *testing.T, key *rsa.PrivateKey, claims map[string]any, expiry time.Time) string {
	t.Helper()
	signer, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.PS256, Key: jose.JSONWebKey{Key: key, KeyID: "privacy-test"}},
		(&jose.SignerOptions{}).WithType("JWT"))
	require.NoError(t, err)
	token, err := jwt.Signed(signer).Claims(jwt.Claims{
		Issuer: constants.DefaultIssuer, Audience: jwt.Audience{constants.DefaultAudience},
		IssuedAt: jwt.NewNumericDate(time.Now().Add(-time.Minute)), Expiry: jwt.NewNumericDate(expiry),
	}).Claims(claims).CompactSerialize()
	require.NoError(t, err)
	return token
}

// call sends a request through the handler stack, with a client address and
// baggage, and records the response. strip names top-level response fields
// that legitimately carry the caller's own data, left out of the sink check.
func (h *harness) call(t *testing.T, method, path, token string, body any, headers map[string]string,
	strip ...string) (int, map[string]any) {
	t.Helper()
	var reader io.Reader
	switch b := body.(type) {
	case nil:
	case []byte:
		reader = bytes.NewReader(b)
	default:
		data, err := json.Marshal(b)
		require.NoError(t, err)
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(h.ctx, method, h.api+path, reader)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-For", canaryClientIP)
	req.Header.Set("Baggage", "lfx.session="+canaryBaggage)
	req.Header.Set("X-Request-ID", canaryRequestID)
	req.Header.Set("User-Agent", canaryUserAgent)
	req.Header.Set("Traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	req.Header.Set("Tracestate", "lfx="+canaryTraceState)
	req.Host = canaryHost
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	var decoded map[string]any
	_ = json.Unmarshal(raw, &decoded)
	recorded := raw
	if decoded != nil && len(strip) > 0 {
		kept := map[string]any{}
		for k, v := range decoded {
			kept[k] = v
		}
		for _, k := range strip {
			delete(kept, k)
		}
		recorded, _ = json.Marshal(kept)
	}
	h.responses = append(h.responses, sentRequest{
		label: fmt.Sprintf("%s %s -> %d", method, path, resp.StatusCode), header: resp.Header.Clone(), body: recorded,
	})
	return resp.StatusCode, decoded
}

func (h *harness) form(t *testing.T, p person) (int, map[string]any) {
	t.Helper()
	return h.call(t, http.MethodGet, "/events/"+h.eventUID+"/registration-form", p.token, nil, nil, "contact")
}

func (h *harness) register(t *testing.T, p person, key string, body any) (int, map[string]any) {
	t.Helper()
	return h.call(t, http.MethodPost, "/events/"+h.eventUID+"/registrations", p.token, body,
		map[string]string{"Idempotency-Key": key})
}

func (h *harness) status(t *testing.T, p person, uid string) map[string]any {
	t.Helper()
	code, res := h.call(t, http.MethodGet, "/registrations/"+uid+"/status", p.token, nil, nil)
	require.Equal(t, http.StatusOK, code, "status of %s", uid)
	return res
}

// answers are the synthetic answers every registrant gives.
func (h *harness) answers() []map[string]any {
	ids := h.cvent.ids
	return []map[string]any{
		{"question_id": ids.qText, "values": []string{canaryFreeText}},
		{"question_id": ids.qAccess, "values": []string{canaryAccessibility}},
		{"question_id": ids.qChoice, "values": []string{"M"}},
	}
}

func (h *harness) submission(answers []map[string]any) map[string]any {
	return map[string]any{
		"registration_type_id": h.cvent.ids.regType,
		"admission_item_id":    h.cvent.ids.item,
		"form_revision":        h.revision,
		"answers":              answers,
		"attribution":          map[string]string{"utm_source": "newsletter", "gclid": canaryGCLID},
	}
}

func (h *harness) indexedFor(uid string) []string {
	h.captureMu.Lock()
	defer h.captureMu.Unlock()
	var out []string
	for _, m := range h.indexed {
		if strings.Contains(m, uid) {
			out = append(out, m)
		}
	}
	return out
}

// counter sums a counter's data points that carry the given attributes.
func (h *harness) counter(name string, want map[string]string) int64 {
	var rm metricdata.ResourceMetrics
	if err := h.reader.Collect(context.Background(), &rm); err != nil {
		return 0
	}
	var total int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			sum, ok := m.Data.(metricdata.Sum[int64])
			if m.Name != name || !ok {
				continue
			}
			for _, dp := range sum.DataPoints {
				match := true
				for k, v := range want {
					if got, ok := dp.Attributes.Value(attribute.Key(k)); !ok || got.String() != v {
						match = false
					}
				}
				if match {
					total += dp.Value
				}
			}
		}
	}
	return total
}

// restrictedEventUID is an event restricted to the canary principal.
const (
	restrictedEventUID   = "privacy-restricted-event"
	restrictedCventEvent = "0f0f0f0f-0f0f-4f0f-8f0f-0f0f0f0f0f0f"
)

// restricted: someone not on a restricted event's list is refused its form
// and a submission, by the production stack, before Cvent is read.
func (h *harness) restricted(t *testing.T) {
	p := h.person(t, "restricted")
	code, body := h.call(t, http.MethodGet, "/events/"+restrictedEventUID+"/registration-form", p.token, nil, nil)
	assert.Equal(t, http.StatusConflict, code)
	assert.Equal(t, "no_eligible_ticket", body["reason"])
	code, body = h.call(t, http.MethodPost, "/events/"+restrictedEventUID+"/registrations", p.token,
		map[string]any{"registration_type_id": h.cvent.ids.regType, "admission_item_id": h.cvent.ids.item,
			"form_revision": "any", "answers": []any{}},
		map[string]string{"Idempotency-Key": "restricted-1"})
	assert.Equal(t, http.StatusConflict, code)
	assert.Equal(t, "no_eligible_ticket", body["reason"])
	h.cvent.mu.Lock()
	defer h.cvent.mu.Unlock()
	for _, r := range h.cvent.requests {
		assert.NotContains(t, r, restrictedCventEvent, "a refused principal spends no Cvent call")
	}
}

// success: form, registration with answers, status, reconciliation to
// confirmed, index publication, the registration read, then cancellation
// and its read-back.
func (h *harness) success(t *testing.T) {
	p := h.person(t, "success")
	code, form := h.form(t, p)
	require.Equal(t, http.StatusOK, code)
	contact, _ := form["contact"].(map[string]any)
	assert.Equal(t, canaryGiven, contact["first_name"], "the form is prefilled from the profile")
	h.revision, _ = form["form_revision"].(string)
	require.NotEmpty(t, h.revision)
	formReads := h.cvent.count("GET /event-questions")
	require.NotZero(t, formReads)

	code, res := h.register(t, p, "success-key-1", h.submission(h.answers()))
	require.Equal(t, http.StatusOK, code, "%v", res)
	assert.Equal(t, formReads, h.cvent.count("GET /event-questions"),
		"the submission reuses the form's read, kept in the state bucket")
	assert.Equal(t, "confirmed", res["status"], "read back and confirmed within the request")
	uid, _ := res["registration_uid"].(string)
	require.NotEmpty(t, uid)
	assert.Equal(t, 1, h.cvent.count("POST /attendees", canaryFreeText, canaryAccessibility),
		"Cvent received the answers")
	assert.Equal(t, 1, h.cvent.count("POST /contacts", p.email, canaryGiven, canaryOrg, canaryAddress1),
		"Cvent received the contact from the profile")

	st := h.status(t, p, uid)
	require.Equal(t, "confirmed", st["status"])
	assert.NotEmpty(t, st["confirmation_number"])

	require.NoError(t, h.cont.IndexPublisher.PublishPending(h.ctx))
	require.Len(t, h.indexedFor(uid), 1, "the confirmed registration is published")

	require.NoError(t, h.cont.EmailSender.SendPending(h.ctx))
	emails := h.emailsTo(p.email)
	require.Len(t, emails, 1, "the confirmation email is sent")
	assert.Equal(t, p.email, emails[0]["to"], "to the address on the Cvent contact")
	assert.Contains(t, emails[0]["text"], st["confirmation_number"])
	require.NoError(t, h.cont.EmailSender.SendPending(h.ctx))
	assert.Len(t, h.emailsTo(p.email), 1, "once")

	code, mine := h.call(t, http.MethodGet, "/events/"+h.eventUID+"/registration", p.token, nil, nil,
		"attendee_name")
	require.Equal(t, http.StatusOK, code, "%v", mine)
	assert.Equal(t, st["confirmation_number"], mine["confirmation_number"])
	assert.Equal(t, canaryGiven+" "+canaryFamily, mine["attendee_name"], "the owner reads their own name")
	assert.Equal(t, uid, mine["registration_uid"], "the read gives the uid to cancel with")
	assert.Equal(t, true, mine["can_cancel"])

	code, res = h.call(t, http.MethodDelete, "/registrations/"+uid, p.token, nil, nil)
	require.Equal(t, http.StatusOK, code, "read back and cancelled within the request: %v", res)
	assert.Equal(t, "cancelled", res["status"])
	assert.Equal(t, 1, h.cvent.count("PUT /attendees/", "Cancelled"), "the cancellation was sent")
	code, res = h.call(t, http.MethodDelete, "/registrations/"+uid, p.token, nil, nil)
	require.Equal(t, http.StatusOK, code, "a repeat answers it cancelled: %v", res)
	assert.Equal(t, 1, h.cvent.count("PUT /attendees/", "Cancelled"), "and sends nothing")
	assert.Equal(t, "cancelled", h.status(t, p, uid)["status"])

	require.NoError(t, h.cont.IndexPublisher.PublishPending(h.ctx))
	published := h.indexedFor(uid)
	require.Len(t, published, 2)
	assert.Contains(t, published[1], `"cancelled"`)
}

// onBehalf: one person registers another by email, and someone with no
// account; the registrar reads the status, without the confirmation number.
func (h *harness) onBehalf(t *testing.T) {
	require.NotEmpty(t, h.revision, "needs the success scenario's form")
	boss, guest := h.person(t, "registrar"), h.person(t, "guest")
	path := "/events/" + h.eventUID + "/registrations/on-behalf"
	body := h.submission(h.answers())
	body["contact"] = map[string]string{"first_name": canaryGiven, "last_name": canaryFamily, "company": canaryOrg}

	body["attendee_email"] = canaryMark + "-nobody@example.test"
	h.addCanary("email with no account", canaryMark+"-nobody@example.test")
	code, res := h.call(t, http.MethodPost, path, boss.token, body, map[string]string{"Idempotency-Key": "behalf-0"})
	require.Equal(t, http.StatusNotFound, code, "%v", res)
	assert.Equal(t, "attendee_not_found", res["code"])

	body["attendee_email"] = guest.email
	code, res = h.call(t, http.MethodPost, path, boss.token, body, map[string]string{"Idempotency-Key": "behalf-1"})
	require.Equal(t, http.StatusOK, code, "%v", res)
	assert.Equal(t, "confirmed", res["status"])
	assert.NotContains(t, res, "confirmation_number")
	uid, _ := res["registration_uid"].(string)
	require.NotEmpty(t, uid)
	assert.NotContains(t, h.status(t, boss, uid), "confirmation_number")
	assert.NotEmpty(t, h.status(t, guest, uid)["confirmation_number"], "the registration is the attendee's")

	require.NoError(t, h.cont.EmailSender.SendPending(h.ctx))
	attendee := h.emailsTo(guest.email)
	require.Len(t, attendee, 1, "the attendee gets the confirmation")
	assert.Contains(t, attendee[0]["subject"], "You've been registered for")
	notice := h.emailsTo(boss.email)
	require.Len(t, notice, 1, "the registrar gets the notice")
	number, _ := h.status(t, guest, uid)["confirmation_number"].(string)
	for _, field := range []string{"subject", "text", "html"} {
		assert.NotContains(t, notice[0][field], number)
		assert.NotContains(t, notice[0][field], guest.email)
	}

	code, res = h.call(t, http.MethodPost, path, boss.token, body, map[string]string{"Idempotency-Key": "behalf-2"})
	require.Equal(t, http.StatusConflict, code, "%v", res)
	assert.Equal(t, "already_registered", res["code"])
}

// edit: a confirmed registration's edit form shows only the reusable
// answer; a malformed edit, and one Cvent refuses repeating what was sent,
// are refused without echoing it; then the sensitive answer is replaced and
// read back.
func (h *harness) edit(t *testing.T) {
	require.NotEmpty(t, h.revision, "needs the success scenario's form")
	ids := h.cvent.ids
	p := h.person(t, "editor")
	code, res := h.register(t, p, "edit-key-1", h.submission(h.answers()))
	require.Equal(t, http.StatusOK, code, "%v", res)
	uid, _ := res["registration_uid"].(string)
	require.NotEmpty(t, uid)
	require.Equal(t, "confirmed", h.status(t, p, uid)["status"])

	code, form := h.call(t, http.MethodGet, "/registrations/"+uid+"/form", p.token, nil, nil)
	require.Equal(t, http.StatusOK, code, "%v", form)
	assert.Equal(t, []any{map[string]any{"question_id": ids.qChoice, "values": []any{"M"}}}, form["answers"])
	assert.ElementsMatch(t, []any{ids.qText, ids.qAccess}, form["hidden_answers"],
		"the free-text and accessibility answers are never read back")
	revision, _ := form["form_revision"].(string)
	require.NotEmpty(t, revision)

	tooMany := make([]string, 101)
	for i := range tooMany {
		tooMany[i] = canaryNotAChoice
	}
	code, res = h.call(t, http.MethodPut, "/registrations/"+uid, p.token, map[string]any{
		"form_revision": revision,
		"answers":       []map[string]any{{"question_id": ids.qChoice, "values": tooMany}},
	}, nil)
	require.Equal(t, http.StatusBadRequest, code, "refused before the method, outside the rate limit: %v", res)
	assert.Equal(t, "invalid_request", res["code"])

	edit := map[string]any{"form_revision": revision, "answers": []map[string]any{
		{"question_id": ids.qAccess, "values": []string{canaryEditAnswer}},
		{"question_id": ids.qChoice, "values": []string{"L"}},
	}}
	hook := h.cvent.hook(true, route(http.MethodPut, "/attendees/"+h.attendeeOf(t, uid)),
		func(w http.ResponseWriter, _ *http.Request, body []byte) {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"message": canaryCventBody + ": invalid answers " + string(body) + " for " + p.email})
		})
	code, res = h.call(t, http.MethodPut, "/registrations/"+uid, p.token, edit, nil)
	require.Equal(t, http.StatusConflict, code, "%v", res)
	assert.Equal(t, "edit_in_cvent", res["code"])
	assert.Equal(t, 1, h.cvent.hits(hook))

	code, res = h.call(t, http.MethodPut, "/registrations/"+uid, p.token, edit, nil)
	require.Equal(t, http.StatusOK, code, "%v", res)
	assert.Equal(t, "confirmed", res["status"])
	assert.Equal(t, 2, h.cvent.count("PUT /attendees/", canaryEditAnswer), "refused once, then sent")
	assert.Zero(t, h.cvent.count("PUT /attendees/", canaryNotAChoice), "the malformed edit was not sent")
	a := h.cvent.attendee(h.attendeeOf(t, uid))
	assert.Equal(t, []string{canaryEditAnswer}, a.Answers[ids.qAccess])
	assert.Equal(t, []string{canaryFreeText}, a.Answers[ids.qText], "the answer left out is kept")
}

// attendeeOf returns the Cvent attendee of a registration.
func (h *harness) attendeeOf(t *testing.T, uid string) string {
	t.Helper()
	a, err := h.cont.Attempts.Get(h.ctx, uid)
	require.NoError(t, err)
	require.NotEmpty(t, a.AttendeeID)
	return a.AttendeeID
}

// failure: Cvent refuses the contact and the attendee, repeating what was
// sent; a 500 with a raw body; a profile read that fails.
func (h *harness) failure(t *testing.T) {
	require.NotEmpty(t, h.revision, "needs the success scenario's form")

	refused := h.person(t, "refusedcontact")
	hook := h.cvent.hook(false, func(r *http.Request, body []byte) bool {
		return r.Method == http.MethodPost && r.URL.Path == "/contacts" && bytes.Contains(body, []byte(refused.email))
	}, func(w http.ResponseWriter, _ *http.Request, body []byte) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"message": canaryCventBody + ": contact " + refused.email + " is invalid: " + string(body)})
	})
	code, res := h.register(t, refused, "refused-contact-1", h.submission(h.answers()))
	require.Equal(t, http.StatusUnprocessableEntity, code, "%v", res)
	assert.Equal(t, "cvent_rejected", res["error_code"])
	assert.Equal(t, 2, h.cvent.hits(hook), "refused with details, then with names only")
	h.cvent.unhook(hook)

	attendee := h.person(t, "refusedattendee")
	hook = h.cvent.hook(true, route(http.MethodPost, "/attendees"),
		func(w http.ResponseWriter, _ *http.Request, body []byte) {
			writeJSON(w, http.StatusMultiStatus, []map[string]any{{"status": http.StatusBadRequest,
				"message": canaryCventBody + ": invalid answers " + echoAnswers(body) + " for " + attendee.email}})
		})
	code, res = h.register(t, attendee, "refused-attendee-1", h.submission(h.answers()))
	require.Equal(t, http.StatusUnprocessableEntity, code, "%v", res)
	assert.Equal(t, "cvent_rejected", res["error_code"])
	assert.Equal(t, 1, h.cvent.hits(hook))

	broken := h.person(t, "servererror")
	hook = h.cvent.hook(true, route(http.MethodPost, "/attendees"),
		func(w http.ResponseWriter, _ *http.Request, body []byte) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, canaryCventBody+" stack trace with "+broken.email+" "+string(body))
		})
	code, res = h.register(t, broken, "server-error-1", h.submission(h.answers()))
	require.Equal(t, http.StatusAccepted, code, "%v", res)
	assert.Equal(t, "outcome_unknown", res["status"])
	assert.Equal(t, 1, h.cvent.hits(hook))

	hook = h.cvent.hook(false, func(r *http.Request, _ []byte) bool {
		return r.Method == http.MethodGet && r.URL.Path == "/contacts" &&
			strings.Contains(r.URL.Query().Get("filter"), broken.principal)
	}, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, canaryCventBody+" contact store failed for "+broken.email)
	})
	code, _ = h.call(t, http.MethodGet, "/events/"+h.eventUID+"/registration", broken.token, nil, nil)
	require.Equal(t, http.StatusServiceUnavailable, code)
	assert.GreaterOrEqual(t, h.cvent.hits(hook), 2, "the read was retried")
	h.cvent.unhook(hook)

	noProfile := h.person(t, "noprofile")
	code, form := h.form(t, noProfile)
	require.Equal(t, http.StatusOK, code)
	assert.NotContains(t, form, "contact", "no prefill without a profile")
	code, res = h.register(t, noProfile, "no-profile-1", h.submission(h.answers()))
	require.Equal(t, http.StatusUnprocessableEntity, code, "%v", res)
	assert.Equal(t, "upstream_unavailable", res["error_code"])
}

// timeout: the attendee create outlasts CVENT_TIMEOUT after Cvent created
// it, so the outcome is unknown; reconciliation finds and confirms it.
func (h *harness) timeout(t *testing.T) {
	require.NotEmpty(t, h.revision, "needs the success scenario's form")
	p := h.person(t, "timeout")
	hook := h.cvent.hook(true, route(http.MethodPost, "/attendees"),
		func(_ http.ResponseWriter, r *http.Request, body []byte) {
			h.cvent.createAttendee(body)
			select {
			case <-r.Context().Done():
			case <-time.After(10 * cventTimeout):
			}
		})
	start := time.Now()
	code, res := h.register(t, p, "timeout-1", h.submission(h.answers()))
	assert.GreaterOrEqual(t, time.Since(start), cventTimeout, "the create timed out")
	// Cvent took the create although its answer was lost: the request finds
	// the attendee on the contact, without sending the create again.
	require.Equal(t, http.StatusOK, code, "%v", res)
	assert.Equal(t, "confirmed", res["status"])
	assert.Equal(t, 1, h.cvent.hits(hook))
	uid, _ := res["registration_uid"].(string)
	require.NotEmpty(t, uid)
	assert.Equal(t, "confirmed", h.status(t, p, uid)["status"])

	// Cvent applies a lost create only after the request ends: the request
	// answers 202, and scheduled reconciliation confirms it.
	late := h.person(t, "timeoutlate")
	var sent []byte
	hook = h.cvent.hook(true, route(http.MethodPost, "/attendees"),
		func(_ http.ResponseWriter, r *http.Request, body []byte) {
			sent = body
			select {
			case <-r.Context().Done():
			case <-time.After(10 * cventTimeout):
			}
		})
	code, res = h.register(t, late, "timeout-2", h.submission(h.answers()))
	require.Equal(t, http.StatusAccepted, code, "%v", res)
	assert.Equal(t, "outcome_unknown", res["status"])
	assert.Equal(t, "create_outcome_unknown", res["error_code"])
	assert.Equal(t, 1, h.cvent.hits(hook))
	uid, _ = res["registration_uid"].(string)
	require.NotEmpty(t, uid)
	require.NotEmpty(t, sent)
	h.cvent.createAttendee(sent)

	h.backdate(t, uid)
	require.NoError(t, h.cont.Registrar.ReconcileUnsettled(h.ctx))
	assert.Equal(t, "confirmed", h.status(t, late, uid)["status"], "reconciliation read the attendee back")
	assert.Equal(t, 1, h.cvent.hits(hook), "the create is never sent again")
}

// backdate moves the attempt's last update an hour back, so the next
// scheduled reconciliation pass is due without waiting for its backoff.
func (h *harness) backdate(t *testing.T, uid string) {
	t.Helper()
	lister, err := h.kv.ListKeys(h.ctx)
	require.NoError(t, err)
	defer func() { _ = lister.Stop() }()
	for key := range lister.Keys() {
		if !strings.HasPrefix(key, "reservations.") {
			continue
		}
		entry, err := h.kv.Get(h.ctx, key)
		require.NoError(t, err)
		var rec map[string]any
		require.NoError(t, json.Unmarshal(entry.Value(), &rec))
		list, _ := rec["attempts"].([]any)
		for _, item := range list {
			a, _ := item.(map[string]any)
			if a["uid"] != uid {
				continue
			}
			a["updated_at"] = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
			data, err := json.Marshal(rec)
			require.NoError(t, err)
			_, err = h.kv.Update(h.ctx, key, data, entry.Revision())
			require.NoError(t, err)
			return
		}
	}
	t.Fatalf("attempt %s not found in the state", uid)
}

// retry: a rate-limited read is retried; a replayed Idempotency-Key does not
// write again; a rate-limited write is submitted again; malformed and invalid
// requests carrying personal values are refused without repeating them.
func (h *harness) retry(t *testing.T) {
	require.NotEmpty(t, h.revision, "needs the success scenario's form")
	p := h.person(t, "retry")
	h.forgetForm(t)
	hook := h.cvent.hook(true, route(http.MethodGet, "/events/"+h.cvent.ids.event),
		func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, "Too Many Requests "+canaryCventBody)
		})
	code, _ := h.form(t, p)
	require.Equal(t, http.StatusOK, code, "the read is retried after a per-second 429")
	assert.Equal(t, 1, h.cvent.hits(hook))

	code, first := h.register(t, p, "retry-key-1", h.submission(h.answers()))
	require.Equal(t, http.StatusOK, code, "%v", first)
	creates := h.cvent.count("POST /attendees")
	code, replay := h.register(t, p, "retry-key-1", h.submission(h.answers()))
	require.Equal(t, http.StatusOK, code, "%v", replay)
	assert.Equal(t, first["registration_uid"], replay["registration_uid"])
	assert.Equal(t, creates, h.cvent.count("POST /attendees"), "a replay writes nothing")

	limited := h.person(t, "ratelimitedwrite")
	hook = h.cvent.hook(true, route(http.MethodPost, "/contacts"),
		func(w http.ResponseWriter, _ *http.Request, body []byte) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, "Too Many Requests "+canaryCventBody+" "+string(body))
		})
	code, res := h.register(t, limited, "limited-1", h.submission(h.answers()))
	require.Equal(t, http.StatusUnprocessableEntity, code, "%v", res)
	assert.Equal(t, "upstream_unavailable", res["error_code"])
	assert.Equal(t, "submit_again", res["next_action"])
	assert.Equal(t, 1, h.cvent.hits(hook))
	code, res = h.register(t, limited, "limited-2", h.submission(h.answers()))
	require.Equal(t, http.StatusOK, code, "submitted again: %v", res)

	invalid := h.person(t, "invalid")
	ids := h.cvent.ids
	sub := func(answers []map[string]any) map[string]any { return h.submission(answers) }
	for name, tc := range map[string]struct {
		body any
		key  string
	}{
		"malformed JSON": {body: []byte(`{"registration_type_id":"` + ids.regType +
			`","answers":[{"question_id":"` + ids.qText + `","values":["` + canaryMalformed + `"]}`)},
		"wrong value type": {body: []byte(`{"registration_type_id":"` + ids.regType + `","admission_item_id":"` +
			ids.item + `","form_revision":"` + h.revision + `","answers":[{"question_id":"` + ids.qText +
			`","values":"` + canaryWrongType + `"}]}`)},
		"attribution too long": {body: func() map[string]any {
			b := sub(h.answers())
			b["attribution"] = map[string]string{"utm_source": canaryMark + strings.Repeat("x", 250)}
			return b
		}()},
		"invalid idempotency key": {body: sub(h.answers()), key: canaryBadKey},
		"question is not an ID": {body: sub(append(h.answers(), map[string]any{
			"question_id": canaryMark + "-question@example.test", "values": []string{canaryFreeText}}))},
		"value too long": {body: sub([]map[string]any{{"question_id": ids.qText,
			"values": []string{canaryLongValue + strings.Repeat(" x", 1100)}}})},
		"not a choice": {body: sub([]map[string]any{
			{"question_id": ids.qText, "values": []string{canaryFreeText}},
			{"question_id": ids.qChoice, "values": []string{canaryNotAChoice}}})},
	} {
		key := tc.key
		if key == "" {
			key = "invalid-" + strings.ReplaceAll(name, " ", "-")
		}
		code, res := h.register(t, invalid, key, tc.body)
		assert.Equal(t, http.StatusBadRequest, code, "%s: %v", name, res)
	}

	tooLong := h.person(t, "invalidcontact")
	b := sub(h.answers())
	b["contact"] = map[string]string{"first_name": canaryMark + strings.Repeat("n", 40), "last_name": canaryFamily}
	code, res = h.register(t, tooLong, "invalid-contact-1", b)
	assert.Equal(t, http.StatusBadRequest, code, "%v", res)

	code, _ = h.call(t, http.MethodGet, "/registrations/not-a-uuid/status", p.token, nil, nil)
	assert.Equal(t, http.StatusBadRequest, code)
	// A query string carrying personal data, on a valid route.
	code, _ = h.call(t, http.MethodGet, "/registrations/6f1c2a1e-7d3b-4c5a-9e8f-0a1b2c3d4e5f/status?email="+
		url.QueryEscape(canaryQuery), p.token, nil, nil)
	assert.Equal(t, http.StatusNotFound, code)
	// A path a caller made up, carrying personal data.
	code, _ = h.call(t, http.MethodGet, "/registrations/"+url.PathEscape(canaryPath)+"/status", p.token, nil, nil)
	assert.Equal(t, http.StatusBadRequest, code)
	// A method a caller made up.
	code, _ = h.call(t, canaryMethod, "/registrations/6f1c2a1e-7d3b-4c5a-9e8f-0a1b2c3d4e5f/status", p.token, nil, nil)
	assert.GreaterOrEqual(t, code, http.StatusBadRequest)

	other, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	forged := h.sign(t, other, map[string]any{"principal": "lfx-forged-user",
		"email": canaryMark + "-forged@example.test"}, time.Now().Add(time.Hour))
	expired := h.sign(t, h.key, map[string]any{"principal": "lfx-expired-user",
		"email": canaryMark + "-expired@example.test"}, time.Now().Add(-time.Hour))
	h.addToken("forged JWT", forged)
	h.addToken("expired JWT", expired)
	// A header crafted so the token library quotes it in its error.
	header, err := json.Marshal(map[string]any{"alg": []string{canaryJWTHeader}, "typ": "JWT"})
	require.NoError(t, err)
	crafted := base64.RawURLEncoding.EncodeToString(header) + "." +
		base64.RawURLEncoding.EncodeToString([]byte(`{"principal":"lfx-crafted-user"}`)) + ".c2ln"
	for _, token := range []string{forged, expired, crafted} {
		code, _ = h.call(t, http.MethodGet, "/events/"+h.eventUID+"/registration-form", token, nil, nil)
		assert.Equal(t, http.StatusUnauthorized, code)
	}
}

// webhookDeadLetter: a webhook whose payload carries invitee details links a
// registration made in Cvent; malformed ones are refused; an item whose work
// keeps failing is given up after its last delivery.
func (h *harness) webhookDeadLetter(t *testing.T) {
	ids := h.cvent.ids
	auth := map[string]string{"Authorization": canaryWebhookToken}
	code, _ := h.call(t, http.MethodGet, "/webhooks/cvent", "", nil, auth)
	require.Equal(t, http.StatusOK, code)
	code, _ = h.call(t, http.MethodGet, "/webhooks/cvent", "", nil, map[string]string{"Authorization": canaryWrongToken})
	require.Equal(t, http.StatusUnauthorized, code)

	contactID, attendeeID := uuid.NewString(), uuid.NewString()
	h.cvent.addContact(&fakeContact{ID: contactID, Email: canaryWebhookPerson, SourceID: "lfx-webhook-user",
		FirstName: canaryInviteeFirst, LastName: canaryInviteeLast})
	h.cvent.addAttendee(&fakeAttendee{ID: attendeeID, EventID: ids.event, ContactID: contactID,
		Status: "Accepted", Confirmation: "WEBHOOK1", ItemID: ids.item})

	deliver := func(eventType, attendee string) int {
		msgID := uuid.NewString()
		body := map[string]any{
			"eventType": eventType, "messageStub": msgID, "messageTime": time.Now().UTC().Format(time.RFC3339),
			"message": []map[string]any{{
				"inviteeStub": attendee, "eventStub": ids.event, "email": canaryInviteeEmail,
				"firstName": canaryInviteeFirst, "lastName": canaryInviteeLast,
				"answers": []map[string]string{{"text": canaryInviteeAnswer}},
			}},
		}
		// Posted to the configured URL itself, as LF's live Cvent account does.
		code, _ := h.call(t, http.MethodPost, "/webhooks/cvent", "", body, auth)
		return code
	}

	// Refused before anything is queued.
	code, _ = h.call(t, http.MethodPost, "/webhooks/cvent/Bad/x", "", []byte(`{"eventType":"`+
		canaryWebhookBadBody+`","email":"`+canaryInviteeEmail+`"`), auth)
	assert.Equal(t, http.StatusBadRequest, code)
	code, _ = h.call(t, http.MethodPost, "/webhooks/cvent/InviteeOrGuestAccepted/x", "", map[string]any{
		"eventType": "InviteeOrGuestAccepted",
		"message":   []map[string]string{{"inviteeStub": canaryInviteeEmail, "email": canaryInviteeEmail}},
	}, auth)
	assert.Equal(t, http.StatusUnprocessableEntity, code)

	webhook.WithRetryDelays(100 * time.Millisecond)(h.cont.WebhookWorker)
	ctx, cancel := context.WithCancel(h.ctx)
	done := make(chan struct{})
	go func() { defer close(done); h.cont.WebhookWorker.Run(ctx) }()
	defer func() { cancel(); <-done }()

	require.Equal(t, http.StatusOK, deliver("InviteeOrGuestAccepted", attendeeID))
	require.Eventually(t, func() bool {
		a, err := h.cont.Attempts.ByAttendee(h.ctx, attendeeID)
		return err == nil && a.State == attempts.StateConfirmed && a.Origin == attempts.OriginCvent
	}, 15*time.Second, 50*time.Millisecond, "the registration made in Cvent is linked")
	linked, err := h.cont.Attempts.ByAttendee(h.ctx, attendeeID)
	require.NoError(t, err)
	require.NoError(t, h.cont.IndexPublisher.PublishPending(h.ctx))
	assert.Len(t, h.indexedFor(linked.UID), 1, "the linked registration is published")

	failing := uuid.NewString()
	hook := h.cvent.hook(false, route(http.MethodGet, "/attendees/"+failing),
		func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, canaryCventBody+" attendee "+canaryInviteeEmail+" "+canaryInviteeFirst)
		})
	require.Equal(t, http.StatusOK, deliver("InviteeOrGuestModified", failing))
	failed := map[string]string{"outcome": "failed", "message_type": "InviteeOrGuestModified"}
	require.Eventually(t, func() bool { return h.counter(webhook.MetricProcessed, failed) == 1 },
		20*time.Second, 100*time.Millisecond, "the item is given up after its last delivery")
	assert.Equal(t, int64(1), h.counter(webhook.MetricProcessed,
		map[string]string{"outcome": "retried", "message_type": "InviteeOrGuestModified"}))
	assert.GreaterOrEqual(t, h.cvent.hits(hook), 2, "each delivery read Cvent")
	require.Eventually(t, func() bool {
		s, err := h.js.Stream(h.ctx, constants.DefaultCventWebhookStream)
		return err == nil && s.CachedInfo().State.Msgs == 0
	}, 5*time.Second, 50*time.Millisecond, "the given-up item left the queue")
	assert.Contains(t, h.logs.String(), "given up")
}

// entry is one item of a sink: a log line, a span, a message.
type entry struct {
	label, content string
}

// checkSinks looks for every canary in every sink.
func (h *harness) checkSinks(t *testing.T) {
	require.NoError(t, h.cont.Registrar.ReconcileAll(h.ctx))
	require.NoError(t, h.cont.Registrar.CheckContactCreates(h.ctx))
	require.NoError(t, h.cont.IndexPublisher.PublishPending(h.ctx))
	require.NoError(t, h.cont.EmailSender.SendPending(h.ctx))
	// Every publication reaches the server, then the capture: draining
	// hands each message already delivered to the callback before it ends.
	require.NoError(t, h.cont.NATS.Conn().Flush())
	require.NoError(t, h.capture.Drain())
	require.Eventually(t, func() bool { return !h.capture.IsValid() }, 10*time.Second, 10*time.Millisecond,
		"the capture drained")

	sinks := map[string][]entry{}
	for i, line := range strings.Split(h.logs.String(), "\n") {
		if line != "" {
			sinks["logs"] = append(sinks["logs"], entry{fmt.Sprintf("line %d", i+1), line})
		}
	}
	sinks["spans"] = h.spanEntries()
	sinks["metrics"] = h.metricEntries(t)
	for _, r := range h.responses {
		var b strings.Builder
		for k, vs := range r.header {
			fmt.Fprintf(&b, "%s: %s\n", k, strings.Join(vs, ","))
		}
		b.Write(r.body)
		sinks["HTTP responses"] = append(sinks["HTTP responses"], entry{r.label, b.String()})
	}
	h.captureMu.Lock()
	for _, m := range h.captured {
		if h.excluded[m.Subject] || m.Subject == confirmation.SendSubject ||
			m.Subject == constants.AuthEmailToUsernameSubject {
			// Checked below, as the email service received them.
			continue
		}
		// The auth service is asked about a person by username, and that
		// alone.
		if m.Subject == constants.AuthUserMetadataSubject || m.Subject == constants.AuthUserEmailsSubject {
			assert.Regexp(t, `^(\{"user":\{"auth_token":")?lfx-[a-z]+-user("\}\})?$`, string(m.Data))
			continue
		}
		sinks["NATS messages"] = append(sinks["NATS messages"], entry{m.Subject, messageText(m.Subject, m.Header, m.Data)})
	}
	indexed := len(h.indexed)
	require.NotEmpty(t, h.lookups)
	for _, asked := range h.lookups {
		assert.True(t, strings.HasPrefix(asked, canaryMark+"-") && strings.HasSuffix(asked, "@example.test"),
			"a lookup carries the email alone: %q", asked)
	}
	sinks["emails"] = h.emailEntries(t)
	h.captureMu.Unlock()
	sinks["KV bucket"] = append(h.kvEntries(t), h.codeEntries(t)...)
	sinks["streams"] = h.streamEntries(t)

	// The sinks hold what the scenarios did, so finding no canary means
	// something.
	for _, name := range []string{"logs", "spans", "metrics", "HTTP responses", "NATS messages", "KV bucket", "streams",
		"emails"} {
		require.NotEmpty(t, sinks[name], "sink %s is empty", name)
	}
	assert.GreaterOrEqual(t, indexed, 3, "index messages were published")
	assert.True(t, containsAny(sinks["NATS messages"], webhook.SubjectPrefix), "webhook work was queued")
	assert.True(t, containsAny(sinks["NATS messages"], "$KV."+constants.DefaultRegistrationStateBucket+".reservations."),
		"attempts were recorded")
	assert.True(t, containsAny(sinks["logs"], "registration confirmed"))
	assert.True(t, containsAny(sinks["logs"], "confirmation email sent"))
	assert.True(t, containsAny(sinks["logs"], "registrar notice sent"))

	names := make([]string, 0, len(sinks))
	for name := range sinks {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		h.checkSink(t, name, sinks[name])
	}
}

// emailsTo returns the email requests to the address.
func (h *harness) emailsTo(address string) []map[string]string {
	h.captureMu.Lock()
	defer h.captureMu.Unlock()
	var out []map[string]string
	for _, e := range h.emails {
		if e["to"] == address {
			out = append(out, e)
		}
	}
	return out
}

// emailEntries returns the email requests without what they are meant to
// carry: the recipient's address, a registrant's or their registrar's, and
// the registrant's first name. Any
// other canary, such as an answer or the profile's address, must not be in
// an email. Called with captureMu held.
func (h *harness) emailEntries(t *testing.T) []entry {
	t.Helper()
	var out []entry
	for i, e := range h.emails {
		to := e["to"]
		require.True(t, strings.HasPrefix(to, canaryMark+"-") && strings.HasSuffix(to, "@example.test"),
			"an email goes to a registrant: %q", to)
		delete(e, "to")
		// A shared code's email is meant to carry the code and the sender's
		// note: the share scenario checks it.
		// So is an event shared without one, checked there too.
		if strings.HasPrefix(e["subject"], "A registration code from ") || strings.HasSuffix(e["subject"], " with you") {
			continue
		}
		data, err := json.Marshal(e)
		require.NoError(t, err)
		content := strings.ReplaceAll(string(data), canaryGiven, "")
		out = append(out, entry{fmt.Sprintf("email %d", i+1), content})
	}
	return out
}

type leak struct {
	sink, canary string
}

func (h *harness) checkSink(t *testing.T, sink string, entries []entry) {
	t.Helper()
	found := map[leak][]string{}
	var order []leak
	for _, e := range entries {
		lower := strings.ToLower(e.content)
		named := false
		for _, c := range h.canaries {
			for _, v := range variants(c.value) {
				i := strings.Index(lower, v)
				if i < 0 {
					continue
				}
				named = true
				k := leak{sink, c.name}
				if found[k] == nil {
					order = append(order, k)
				}
				found[k] = append(found[k], e.label+": "+snippet(e.content, i, len(v)))
				break
			}
		}
		if i := strings.Index(lower, canaryMark); i >= 0 && !named {
			k := leak{sink, "unnamed canary"}
			if found[k] == nil {
				order = append(order, k)
			}
			found[k] = append(found[k], e.label+": "+snippet(e.content, i, len(canaryMark)))
		}
	}
	for _, k := range order {
		t.Errorf("privacy leak: %s in %s, %d time(s); first: %s", k.canary, k.sink, len(found[k]), found[k][0])
	}
}

func variants(v string) []string {
	out := []string{strings.ToLower(v)}
	for _, e := range []string{url.QueryEscape(v), url.PathEscape(v), strings.ReplaceAll(url.QueryEscape(v), "+", "%20")} {
		if e = strings.ToLower(e); e != out[0] {
			out = append(out, e)
		}
	}
	return out
}

func snippet(s string, i, n int) string {
	from, to := max(i-80, 0), min(i+n+80, len(s))
	return "..." + s[from:to] + "..."
}

func containsAny(entries []entry, s string) bool {
	for _, e := range entries {
		if strings.Contains(e.content, s) {
			return true
		}
	}
	return false
}

func messageText(subject string, header nats.Header, data []byte) string {
	var b strings.Builder
	b.WriteString(subject + "\n")
	for k, vs := range header {
		fmt.Fprintf(&b, "%s: %s\n", k, strings.Join(vs, ","))
	}
	b.Write(data)
	return b.String()
}

func (h *harness) spanEntries() []entry {
	var out []entry
	for _, s := range h.spans.GetSpans() {
		var b strings.Builder
		fmt.Fprintf(&b, "%s kind=%s status=%s %q tracestate=%s parent_tracestate=%s", s.Name, s.SpanKind, s.Status.Code,
			s.Status.Description, s.SpanContext.TraceState().String(), s.Parent.TraceState().String())
		writeAttrs(&b, s.Attributes)
		for _, e := range s.Events {
			b.WriteString(" event=" + e.Name)
			writeAttrs(&b, e.Attributes)
		}
		for _, l := range s.Links {
			b.WriteString(" link")
			writeAttrs(&b, l.Attributes)
		}
		out = append(out, entry{"span " + s.Name, b.String()})
	}
	return out
}

func writeAttrs(b *strings.Builder, attrs []attribute.KeyValue) {
	for _, kv := range attrs {
		fmt.Fprintf(b, " %s=%s", kv.Key, kv.Value.String())
	}
}

func (h *harness) metricEntries(t *testing.T) []entry {
	var rm metricdata.ResourceMetrics
	require.NoError(t, h.reader.Collect(context.Background(), &rm))
	var out []entry
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			for _, attrs := range pointAttributes(m.Data) {
				out = append(out, entry{"metric " + m.Name, m.Name + " " + m.Description + " " + attrs})
			}
		}
	}
	return out
}

// pointAttributes returns each data point's attributes and those of its
// exemplars.
func pointAttributes(data metricdata.Aggregation) []string {
	switch d := data.(type) {
	case metricdata.Sum[int64]:
		return points(d.DataPoints)
	case metricdata.Sum[float64]:
		return points(d.DataPoints)
	case metricdata.Gauge[int64]:
		return points(d.DataPoints)
	case metricdata.Gauge[float64]:
		return points(d.DataPoints)
	case metricdata.Histogram[int64]:
		return histogramPoints(d.DataPoints)
	case metricdata.Histogram[float64]:
		return histogramPoints(d.DataPoints)
	}
	return []string{fmt.Sprintf("%+v", data)}
}

func points[N int64 | float64](dps []metricdata.DataPoint[N]) []string {
	out := make([]string, 0, len(dps))
	for _, dp := range dps {
		out = append(out, dp.Attributes.Encoded(attribute.DefaultEncoder())+exemplars(dp.Exemplars))
	}
	return out
}

func histogramPoints[N int64 | float64](dps []metricdata.HistogramDataPoint[N]) []string {
	out := make([]string, 0, len(dps))
	for _, dp := range dps {
		out = append(out, dp.Attributes.Encoded(attribute.DefaultEncoder())+exemplars(dp.Exemplars))
	}
	return out
}

func exemplars[N int64 | float64](ex []metricdata.Exemplar[N]) string {
	var b strings.Builder
	for _, e := range ex {
		writeAttrs(&b, e.FilteredAttributes)
	}
	return b.String()
}

// forgetForm drops the form read kept for reuse, so the next form open
// reads Cvent.
func (h *harness) forgetForm(t *testing.T) {
	t.Helper()
	require.NoError(t, h.kv.Delete(h.ctx, "form-reads."+strings.ToLower(h.cvent.ids.event)))
}

// formReadText is a kept form read decoded, so the sink check sees through
// its compression.
func formReadText(t *testing.T, value []byte) string {
	t.Helper()
	var f struct {
		Data []byte `json:"data"`
	}
	require.NoError(t, json.Unmarshal(value, &f))
	if len(f.Data) == 0 {
		return ""
	}
	zr, err := gzip.NewReader(bytes.NewReader(f.Data))
	require.NoError(t, err)
	plain, err := io.ReadAll(zr)
	require.NoError(t, err)
	return string(plain)
}

func (h *harness) kvEntries(t *testing.T) []entry {
	lister, err := h.kv.ListKeys(h.ctx)
	require.NoError(t, err)
	defer func() { _ = lister.Stop() }()
	var out []entry
	for key := range lister.Keys() {
		e, err := h.kv.Get(h.ctx, key)
		if err != nil {
			continue
		}
		text := key + "\n" + string(e.Value())
		if strings.HasPrefix(key, "form-reads.") {
			text += "\n" + formReadText(t, e.Value())
		}
		out = append(out, entry{"key " + key, text})
	}
	return out
}

func (h *harness) codeEntries(t *testing.T) []entry {
	lister, err := h.codesKV.ListKeys(h.ctx)
	require.NoError(t, err)
	defer func() { _ = lister.Stop() }()
	var out []entry
	for key := range lister.Keys() {
		e, err := h.codesKV.Get(h.ctx, key)
		require.NoError(t, err)
		out = append(out, entry{"key " + key, key + "\n" + string(e.Value())})
	}
	require.NotEmpty(t, out, "company codes were recorded")
	return out
}

// companyCodes drives issuing, listing, revealing, counting and publishing a
// company code, and Cvent refusing and losing a create. The codes are
// canaries: they belong to the responses that answer them, and nowhere else.
func (h *harness) companyCodes(t *testing.T) {
	issuer := h.person(t, "issuer")
	h.addCanary("issuer principal", issuer.principal)
	const company = "0014100000Te2QKAAZ"
	body := map[string]any{"company_uid": company, "company_name": "Synthetic Corp", "event_slug": "summit",
		"event_name": "Synthetic Privacy Summit", "method": "percent", "value": 100, "capacity": 5,
		"expires_on": time.Now().AddDate(0, 1, 0).Format(time.DateOnly)}
	path := "/events/" + h.eventUID + "/company-codes"
	create := func(key string) (int, map[string]any) {
		return h.call(t, http.MethodPost, path, issuer.token, body, map[string]string{"Idempotency-Key": key},
			"code", "issued_by")
	}
	canary := func(code string) {
		require.True(t, strings.HasPrefix(code, "LFX-"), "a code was issued")
		h.addCanary("company code", code)
		h.addCanary("company code (random part)", strings.TrimPrefix(code, "LFX-"))
	}

	// Cvent refuses a create and echoes the code, then loses one.
	for _, answer := range []int{http.StatusBadRequest, http.StatusInternalServerError} {
		hook := h.cvent.hook(true, func(r *http.Request, _ []byte) bool {
			return r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/discounts")
		}, func(w http.ResponseWriter, _ *http.Request, sent []byte) {
			var d struct {
				Code string `json:"code"`
			}
			_ = json.Unmarshal(sent, &d)
			canary(d.Code)
			writeJSON(w, answer, map[string]string{"code": d.Code, "message": d.Code})
		})
		// Another company each: a create of unknown outcome holds its company.
		body["company_uid"] = fmt.Sprintf("0014100000Te%dAAA", answer)
		status, _ := create(fmt.Sprintf("failed-%d", answer))
		assert.NotEqual(t, http.StatusCreated, status)
		assert.Equal(t, 1, h.cvent.hits(hook))
		h.cvent.unhook(hook)
	}

	body["company_uid"] = company
	status, made := create("code-1")
	require.Equal(t, http.StatusCreated, status)
	code, _ := made["code"].(string)
	canary(code)
	uid, _ := made["uid"].(string)
	status, _ = h.call(t, http.MethodGet, path, issuer.token, nil, nil, "codes")
	require.Equal(t, http.StatusOK, status)
	reveal := "/events/" + h.eventUID + "/companies/" + company + "/company-codes/" + uid
	status, got := h.call(t, http.MethodGet, reveal, issuer.token, nil, nil, "code")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, code, got["code"])
	status, _ = h.call(t, http.MethodGet, strings.Replace(reveal, company, "0014100000Te2QLAAZ", 1),
		issuer.token, nil, nil)
	require.Equal(t, http.StatusNotFound, status)

	// Sharing: the recipients, the note and the code are canaries too.
	colleague := h.person(t, "colleague")
	outsider := canaryMark + "-outsider@gmail.com"
	h.addCanary("outsider email", outsider)
	note := canaryMark + "-note for the team"
	h.addCanary("share message", note)
	share := func(key string) (int, map[string]any) {
		return h.call(t, http.MethodPost, reveal+"/shares", issuer.token,
			map[string]any{"emails": []string{colleague.email, outsider}, "message": note},
			map[string]string{"Idempotency-Key": key}, "sent", "refused")
	}
	for range 2 {
		status, result := share("share-1")
		require.Equal(t, http.StatusOK, status, "%v", result)
		require.Equal(t, []any{colleague.email}, result["sent"])
		require.Len(t, result["refused"], 1)
	}
	emails := h.emailsTo(colleague.email)
	require.Len(t, emails, 1, "a replay sends nothing")
	assert.Contains(t, emails[0]["text"], code)
	assert.Contains(t, emails[0]["text"], note)
	for _, history := range []string{reveal + "/shares", path + "/" + uid + "/shares"} {
		status, listed := h.call(t, http.MethodGet, history, issuer.token, nil, nil, "shares")
		require.Equal(t, http.StatusOK, status)
		require.Len(t, listed["shares"], 1)
	}
	status, mine := h.call(t, http.MethodGet, "/me/company-codes", colleague.token, nil, nil, "codes")
	require.Equal(t, http.StatusOK, status)
	require.Len(t, mine["codes"], 1)

	// Adding uses, and sharing the event without a code (#170).
	status, raised := h.call(t, http.MethodPost, path+"/"+uid+"/capacity", issuer.token,
		map[string]any{"capacity": 9}, map[string]string{"Idempotency-Key": "uses-1"}, "code", "issued_by")
	require.Equal(t, http.StatusOK, status, "%v", raised)
	require.Equal(t, float64(9), raised["capacity"])

	eventShares := "/events/" + h.eventUID + "/companies/" + company + "/shares"
	eventNote := canaryMark + "-note without a code"
	h.addCanary("event share message", eventNote)
	status, result := h.call(t, http.MethodPost, eventShares, issuer.token,
		map[string]any{"emails": []string{colleague.email, outsider}, "message": eventNote, "event_slug": "summit"},
		map[string]string{"Idempotency-Key": "event-share-1"}, "sent", "refused")
	require.Equal(t, http.StatusOK, status, "%v", result)
	require.Equal(t, []any{colleague.email}, result["sent"])
	emails = h.emailsTo(colleague.email)
	require.Len(t, emails, 2)
	assert.Contains(t, emails[1]["text"], eventNote)
	assert.NotContains(t, emails[1]["text"], code)
	status, listed := h.call(t, http.MethodGet, eventShares, issuer.token, nil, nil, "shares")
	require.Equal(t, http.StatusOK, status)
	require.Len(t, listed["shares"], 1)
	status, summary := h.call(t, http.MethodGet, "/events/company-shares/"+company, issuer.token, nil, nil, "events")
	require.Equal(t, http.StatusOK, status)
	require.Len(t, summary["events"], 1)

	require.NoError(t, h.cont.CompanyCodes.Count(h.ctx))
	require.NoError(t, h.cont.CodePublisher.PublishPending(h.ctx))
}

func (h *harness) streamEntries(t *testing.T) []entry {
	var out []entry
	names := h.js.StreamNames(h.ctx)
	for name := range names.Name() {
		s, err := h.js.Stream(h.ctx, name)
		require.NoError(t, err)
		info, err := s.Info(h.ctx)
		require.NoError(t, err)
		for seq := info.State.FirstSeq; seq > 0 && seq <= info.State.LastSeq; seq++ {
			m, err := s.GetMsg(h.ctx, seq)
			if err != nil {
				continue
			}
			out = append(out, entry{fmt.Sprintf("%s #%d %s", name, seq, m.Subject),
				messageText(m.Subject, m.Header, m.Data)})
		}
	}
	require.NoError(t, names.Err())
	return out
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// The fake Cvent.

type fakeIDs struct {
	event, regType, path, item, qText, qAccess, qChoice, choiceM, choiceL string
}

type fakeContact struct {
	ID, Email, SourceID, FirstName, LastName string
}

type fakeAttendee struct {
	ID, EventID, ContactID, Status, Confirmation, ReferenceID, ItemID string
	// Answers are keyed by question ID; an expanded read shows them.
	Answers map[string][]string
}

type cventHook struct {
	match   func(r *http.Request, body []byte) bool
	respond func(w http.ResponseWriter, r *http.Request, body []byte)
	once    bool
	hitsN   int
}

type fakeCvent struct {
	ids fakeIDs

	mu        sync.Mutex
	contacts  []*fakeContact
	attendees []*fakeAttendee
	hooks     []*cventHook
	// requests is what Cvent received: method, path, query and body.
	requests []string
	// discounts are the codes created.
	discounts []any
}

func newFakeCvent() *fakeCvent {
	return &fakeCvent{ids: fakeIDs{
		event: uuid.NewString(), regType: uuid.NewString(), path: uuid.NewString(), item: uuid.NewString(),
		qText: uuid.NewString(), qAccess: uuid.NewString(), qChoice: uuid.NewString(),
		choiceM: uuid.NewString(), choiceL: uuid.NewString(),
	}}
}

// hook answers the requests match selects with respond, once or until
// unhooked, ahead of the fake's own behaviour.
func (f *fakeCvent) hook(once bool, match func(*http.Request, []byte) bool,
	respond func(http.ResponseWriter, *http.Request, []byte)) *cventHook {
	f.mu.Lock()
	defer f.mu.Unlock()
	h := &cventHook{match: match, respond: respond, once: once}
	f.hooks = append(f.hooks, h)
	return h
}

func (f *fakeCvent) unhook(h *cventHook) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, c := range f.hooks {
		if c == h {
			f.hooks = append(f.hooks[:i:i], f.hooks[i+1:]...)
			return
		}
	}
}

func (f *fakeCvent) hits(h *cventHook) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return h.hitsN
}

// count returns how many requests Cvent received that start with prefix
// ("METHOD /path") and contain every value.
func (f *fakeCvent) count(prefix string, values ...string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.requests {
		if !strings.HasPrefix(r, prefix) {
			continue
		}
		all := true
		for _, v := range values {
			all = all && strings.Contains(r, v)
		}
		if all {
			n++
		}
	}
	return n
}

func route(method, path string) func(*http.Request, []byte) bool {
	return func(r *http.Request, _ []byte) bool { return r.Method == method && r.URL.Path == path }
}

func (f *fakeCvent) addContact(c *fakeContact) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.contacts = append(f.contacts, c)
}

func (f *fakeCvent) addAttendee(a *fakeAttendee) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attendees = append(f.attendees, a)
}

func (f *fakeCvent) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	query, _ := url.QueryUnescape(r.URL.RawQuery)
	f.mu.Lock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path+"?"+query+" "+string(body))
	var hook *cventHook
	for i, h := range f.hooks {
		if h.match(r, body) {
			hook = h
			h.hitsN++
			if h.once {
				f.hooks = append(f.hooks[:i:i], f.hooks[i+1:]...)
			}
			break
		}
	}
	f.mu.Unlock()
	if hook != nil {
		hook.respond(w, r, body)
		return
	}
	f.serve(w, r, body)
}

func (f *fakeCvent) serve(w http.ResponseWriter, r *http.Request, body []byte) {
	if r.Method == http.MethodPost && r.URL.Path == "/oauth2/token" {
		if id, secret, ok := r.BasicAuth(); !ok || id != cventClientID || secret != canaryClientSecret {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"access_token": canaryAccessToken, "expires_in": 3600})
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+canaryAccessToken {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "unauthorized"})
		return
	}
	ids := f.ids
	if f.serveDiscounts(w, r, body) {
		return
	}
	seg := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	filter := r.URL.Query().Get("filter")
	get := r.Method == http.MethodGet
	switch {
	case get && len(seg) == 2 && seg[0] == "events":
		writeJSON(w, http.StatusOK, map[string]any{
			"id": ids.event, "title": "Synthetic Privacy Summit", "code": "SPS", "status": "Active",
			"start": "2027-03-01T09:00:00Z", "end": "2027-03-03T17:00:00Z", "timezone": "UTC",
			"venues": []map[string]any{{"name": "Synthetic Hall",
				"address": map[string]string{"address1": "1 Venue Way", "city": "Venue City"}}},
		})
	case get && len(seg) == 3 && seg[0] == "events" && seg[2] == "registration-types":
		page(w, []any{
			map[string]any{"id": "00000000-0000-0000-0000-000000000000", "name": "Default"},
			map[string]any{"id": ids.regType, "name": "Attendee", "code": "ATT", "openForRegistration": true,
				"registrationPath": map[string]string{"id": ids.path}},
		})
	case get && r.URL.Path == "/admission-items":
		page(w, []any{map[string]string{"id": ids.item, "name": "General Admission"}})
	case get && len(seg) == 3 && seg[0] == "events" && seg[2] == "fee-items":
		page(w, []any{map[string]any{"id": uuid.NewString(), "name": "Free", "amount": 0, "currency": "USD",
			"active": true, "product": map[string]string{"id": ids.item}}})
	case get && r.URL.Path == "/event-questions":
		page(w, []any{
			map[string]string{"id": ids.qText, "text": "What do you hope to learn?", "type": "OpenEndedTextOneLine"},
			map[string]string{"id": ids.qAccess, "text": "Accessibility or dietary needs", "type": "OpenEndedTextCommentBox"},
			map[string]string{"id": ids.qChoice, "text": "Shirt size", "type": "SingleChoice"},
		})
	case get && len(seg) == 3 && seg[0] == "event-questions" && seg[2] == "choices":
		var choices []any
		if seg[1] == ids.qChoice {
			choices = []any{map[string]string{"id": ids.choiceM, "text": "M"},
				map[string]string{"id": ids.choiceL, "text": "L"}}
		}
		page(w, choices)
	case get && r.URL.Path == "/contacts":
		page(w, f.findContacts(filter))
	case get && len(seg) == 2 && seg[0] == "contacts":
		if c := f.contact(seg[1]); c != nil {
			writeJSON(w, http.StatusOK, contactJSON(c))
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "not found"})
	case r.Method == http.MethodPost && r.URL.Path == "/contacts":
		writeJSON(w, http.StatusOK, []any{map[string]any{"status": http.StatusOK,
			"data": map[string]string{"id": f.createContact(body)}}})
	case r.Method == http.MethodPatch && len(seg) == 2 && seg[0] == "contacts":
		writeJSON(w, http.StatusOK, map[string]string{})
	case r.Method == http.MethodPost && r.URL.Path == "/attendees":
		writeJSON(w, http.StatusOK, []any{map[string]any{"status": http.StatusOK,
			"data": map[string]string{"id": f.createAttendee(body)}}})
	case get && len(seg) == 2 && seg[0] == "attendees":
		if a := f.attendee(seg[1]); a != nil {
			out := f.attendeeJSON(a)
			if r.URL.Query().Get("expand") == "answers.question" {
				answers := []any{}
				for q, v := range a.Answers {
					answers = append(answers, map[string]any{"question": map[string]string{"id": q}, "value": v})
				}
				out["answers"] = answers
			}
			writeJSON(w, http.StatusOK, out)
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "not found"})
	case get && r.URL.Path == "/attendees":
		page(w, f.findAttendees(filterValue(filter, "event.id"), filterValue(filter, "contact.id")))
	case r.Method == http.MethodPut && len(seg) == 2 && seg[0] == "attendees":
		var update struct {
			Status  string       `json:"status"`
			Answers []fakeAnswer `json:"answers"`
		}
		_ = json.Unmarshal(body, &update)
		f.mu.Lock()
		for _, a := range f.attendees {
			if !strings.EqualFold(a.ID, seg[1]) {
				continue
			}
			if update.Status == "Cancelled" {
				a.Status = "Cancelled"
				continue
			}
			// Answers merge, as in Cvent: one left out is kept, one with no
			// value is cleared.
			for _, x := range update.Answers {
				if len(x.Value) == 0 {
					delete(a.Answers, x.Question.ID)
				} else {
					a.Answers[x.Question.ID] = x.Value
				}
			}
		}
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]string{})
	case get && len(seg) == 3 && seg[0] == "events" && seg[2] == "orders":
		attendee := filterValue(filter, "attendee.id")
		page(w, []any{map[string]any{"id": uuid.NewString(), "cancelled": false, "amountOrdered": 0,
			"amountPaid": 0, "amountDue": 0, "attendee": map[string]string{"id": attendee}}})
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "not found"})
	}
}

// serveDiscounts answers the company code calls: the create, the list and the
// order items, one of which carries each code.
func (f *fakeCvent) serveDiscounts(w http.ResponseWriter, r *http.Request, body []byte) bool {
	path := strings.TrimPrefix(r.URL.Path, "/events/"+f.ids.event)
	switch {
	case r.Method == http.MethodPost && path == "/discounts":
		var d struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(body, &d)
		id := uuid.NewString()
		f.mu.Lock()
		f.discounts = append(f.discounts, map[string]any{"id": id, "type": "DISCOUNT_CODE", "code": d.Code, "active": true,
			"capacity": map[string]any{"total": 5, "used": 0}})
		f.mu.Unlock()
		writeJSON(w, http.StatusCreated, map[string]string{"id": id})
	case r.Method == http.MethodGet && path == "/discounts":
		f.mu.Lock()
		defer f.mu.Unlock()
		page(w, f.discounts)
	case r.Method == http.MethodPut && strings.HasPrefix(path, "/discounts/"):
		writeJSON(w, http.StatusOK, map[string]string{})
	case r.Method == http.MethodGet && path == "/orders/items":
		f.mu.Lock()
		defer f.mu.Unlock()
		items := []any{}
		for _, d := range f.discounts {
			items = append(items, map[string]any{"id": uuid.NewString(), "active": true, "discounts": []any{d}})
		}
		page(w, items)
	default:
		return false
	}
	return true
}

var filterPattern = regexp.MustCompile(`([A-Za-z.]+) eq '((?:[^']|'')*)'`)

func filterValue(filter, field string) string {
	for _, m := range filterPattern.FindAllStringSubmatch(filter, -1) {
		if m[1] == field {
			return strings.ReplaceAll(m[2], "''", "'")
		}
	}
	return ""
}

func (f *fakeCvent) findContacts(filter string) []any {
	email, source := filterValue(filter, "email"), filterValue(filter, "sourceId")
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []any{}
	for _, c := range f.contacts {
		if (email != "" && strings.EqualFold(c.Email, email)) || (source != "" && c.SourceID == source) {
			out = append(out, contactJSON(c))
		}
	}
	return out
}

func (f *fakeCvent) contact(id string) *fakeContact {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.contacts {
		if strings.EqualFold(c.ID, id) {
			return c
		}
	}
	return nil
}

func (f *fakeCvent) attendee(id string) *fakeAttendee {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range f.attendees {
		if strings.EqualFold(a.ID, id) {
			cp := *a
			return &cp
		}
	}
	return nil
}

func (f *fakeCvent) findAttendees(eventID, contactID string) []any {
	f.mu.Lock()
	var found []fakeAttendee
	for _, a := range f.attendees {
		if strings.EqualFold(a.EventID, eventID) && strings.EqualFold(a.ContactID, contactID) {
			found = append(found, *a)
		}
	}
	f.mu.Unlock()
	out := []any{}
	for i := range found {
		out = append(out, f.attendeeJSON(&found[i]))
	}
	return out
}

func contactJSON(c *fakeContact) map[string]string {
	return map[string]string{"id": c.ID, "email": c.Email, "sourceId": c.SourceID, "firstName": c.FirstName,
		"lastName": c.LastName, "lastModified": "2026-12-01T00:00:00Z"}
}

func (f *fakeCvent) attendeeJSON(a *fakeAttendee) map[string]any {
	contact := map[string]string{"id": a.ContactID}
	if c := f.contact(a.ContactID); c != nil {
		contact["firstName"], contact["lastName"] = c.FirstName, c.LastName
	}
	return map[string]any{
		"id": a.ID, "confirmationNumber": a.Confirmation, "referenceId": a.ReferenceID, "status": a.Status,
		"event": map[string]string{"id": a.EventID}, "contact": contact,
		"admissionItem":    map[string]string{"id": a.ItemID, "name": "General Admission"},
		"registrationType": map[string]string{"id": f.ids.regType, "name": "Attendee"},
	}
}

func (f *fakeCvent) createContact(body []byte) string {
	var items []struct {
		Email     string `json:"email"`
		SourceID  string `json:"sourceId"`
		FirstName string `json:"firstName"`
		LastName  string `json:"lastName"`
	}
	_ = json.Unmarshal(body, &items)
	c := &fakeContact{ID: uuid.NewString()}
	if len(items) == 1 {
		c.Email, c.SourceID, c.FirstName, c.LastName = items[0].Email, items[0].SourceID, items[0].FirstName,
			items[0].LastName
	}
	f.addContact(c)
	return c.ID
}

type fakeAnswer struct {
	Question struct{ ID string } `json:"question"`
	Value    []string            `json:"value"`
}

// createAttendee records the attendee a create asks for, accepted.
func (f *fakeCvent) createAttendee(body []byte) string {
	var items []struct {
		Event         struct{ ID string } `json:"event"`
		Contact       struct{ ID string } `json:"contact"`
		AdmissionItem struct{ ID string } `json:"admissionItem"`
		ReferenceID   string              `json:"referenceId"`
		Answers       []fakeAnswer        `json:"answers"`
	}
	_ = json.Unmarshal(body, &items)
	a := &fakeAttendee{ID: uuid.NewString(), Status: "Accepted",
		Confirmation: strings.ToUpper(strings.ReplaceAll(uuid.NewString(), "-", "")[:10]),
		Answers:      map[string][]string{}}
	if len(items) == 1 {
		a.EventID, a.ContactID, a.ItemID, a.ReferenceID = items[0].Event.ID, items[0].Contact.ID,
			items[0].AdmissionItem.ID, items[0].ReferenceID
		for _, x := range items[0].Answers {
			a.Answers[x.Question.ID] = x.Value
		}
	}
	f.addAttendee(a)
	return a.ID
}

// echoAnswers repeats the answer values of an attendee create, as a Cvent
// error message might.
func echoAnswers(body []byte) string {
	var items []struct {
		Answers []struct {
			Value []string `json:"value"`
		} `json:"answers"`
	}
	_ = json.Unmarshal(body, &items)
	var values []string
	for _, item := range items {
		for _, a := range item.Answers {
			values = append(values, a.Value...)
		}
	}
	return strings.Join(values, "; ")
}

func page(w http.ResponseWriter, items []any) {
	if items == nil {
		items = []any{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": items, "paging": map[string]string{}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
