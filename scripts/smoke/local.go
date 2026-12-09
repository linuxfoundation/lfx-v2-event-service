// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	jose "gopkg.in/go-jose/go-jose.v2"
	"gopkg.in/go-jose/go-jose.v2/jwt"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/confirmation"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/webhook"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/constants"
)

// The sandbox test event's free ticket ("Lewis Test Conf 2027 B").
const (
	sandboxEventTitle    = "Lewis Test Conf 2027 B"
	sandboxRegType       = "1217bc8a-2b79-4d8d-a51c-8fbef7db168d"
	sandboxAdmissionItem = "3c33a544-a30d-43d6-95ee-889f0712b83c"
)

// stack is the service started locally with its fakes.
type stack struct {
	base, eventUID, token, webhookToken, logPath string
	cmd                                          *exec.Cmd
	exited                                       chan struct{}
	ns                                           *server.Server
	nc                                           *nats.Conn
	jwks                                         *httptest.Server
	dir                                          string
	once                                         sync.Once

	mu      sync.Mutex
	emails  []map[string]string
	indexed int
}

func startLocal(binary, varsPath string) (*stack, error) {
	vars, err := readVars(varsPath)
	if err != nil {
		return nil, err
	}
	for _, k := range []string{"CVENT_HOST", "CVENT_CLIENT_ID", "CVENT_CLIENT_SECRET", "CVENT_EVENT_ID"} {
		if vars[k] == "" {
			return nil, fmt.Errorf("%s missing from %s", k, varsPath)
		}
	}
	dir, err := os.MkdirTemp("", "event-smoke-")
	if err != nil {
		return nil, err
	}
	st := &stack{dir: dir, eventUID: uuid.NewString(), logPath: filepath.Join(dir, "service.log")}
	ok := false
	defer func() {
		if !ok {
			st.stop()
		}
	}()

	// NATS, provisioned as the chart does.
	st.ns, err = server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true,
		JetStream: true, StoreDir: filepath.Join(dir, "nats")})
	if err != nil {
		return nil, err
	}
	go st.ns.Start()
	if !st.ns.ReadyForConnections(10 * time.Second) {
		return nil, errors.New("nats did not start")
	}
	st.nc, err = nats.Connect(st.ns.ClientURL())
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
	js, err := jetstream.New(st.nc)
	if err != nil {
		return nil, err
	}
	if _, err := js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: constants.DefaultRegistrationStateBucket,
		History: 1, Storage: jetstream.FileStorage}); err != nil {
		return nil, err
	}
	if _, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: constants.DefaultCventWebhookStream,
		Subjects: []string{webhook.SubjectPrefix + ".>"}, Retention: jetstream.WorkQueuePolicy,
		Discard: jetstream.DiscardNew, Storage: jetstream.FileStorage, MaxMsgSize: 4096, Duplicates: time.Hour}); err != nil {
		return nil, err
	}
	if err := st.respond(); err != nil {
		return nil, err
	}

	// JWKS, and a token for a fake person.
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	set := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "smoke", Algorithm: string(jose.PS256), Use: "sig"}}}
	st.jwks = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(set)
	}))
	suffix := hex.EncodeToString([]byte(uuid.NewString()[:4]))
	st.token, err = sign(key, map[string]any{"principal": "smoke-" + suffix, "email": "smoke+" + suffix + "@example.com"})
	if err != nil {
		return nil, err
	}
	st.webhookToken = vars["WEBHOOK_TOKEN"]
	if st.webhookToken == "" {
		st.webhookToken = "smoke-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	}

	stateKey := make([]byte, 32)
	_, _ = rand.Read(stateKey)
	eventConfig, _ := json.Marshal(map[string]any{st.eventUID: map[string]any{
		"enabled": true, "cvent_event_id": vars["CVENT_EVENT_ID"],
		"tickets": []map[string]string{{"registration_type_id": sandboxRegType,
			"admission_item_id": sandboxAdmissionItem, "eligibility": "public"}},
		"questions": map[string]any{},
	}})
	port, err := freePort()
	if err != nil {
		return nil, err
	}
	env := map[string]string{
		constants.EnvPort:                         fmt.Sprint(port),
		constants.EnvHost:                         "127.0.0.1",
		constants.EnvJWKSURL:                      st.jwks.URL,
		constants.EnvNATSURL:                      st.ns.ClientURL(),
		constants.EnvCventBaseURL:                 cventBase(vars["CVENT_HOST"]),
		constants.EnvCventClientID:                vars["CVENT_CLIENT_ID"],
		constants.EnvCventClientSecret:            vars["CVENT_CLIENT_SECRET"],
		constants.EnvCventRequestsPerSecond:       "2",
		constants.EnvRegistrationEnabled:          "true",
		constants.EnvEventRegistrationConfig:      string(eventConfig),
		constants.EnvRegistrationStateKey:         base64.StdEncoding.EncodeToString(stateKey),
		constants.EnvCventWebhookToken:            st.webhookToken,
		constants.EnvIndexPublishingEnabled:       "true",
		constants.EnvRegistrationCancelEnabled:    "true",
		constants.EnvRegistrationEditEnabled:      "true",
		constants.EnvConfirmationEmailEnabled:     "true",
		constants.EnvConfirmationEmailMyEventsURL: "https://app.example.org/my-events",
		"OTEL_TRACES_EXPORTER":                    "none",
		"OTEL_METRICS_EXPORTER":                   "none",
		"OTEL_LOGS_EXPORTER":                      "none",
	}
	logFile, err := os.Create(st.logPath)
	if err != nil {
		return nil, err
	}
	st.cmd = exec.Command(binary)
	st.cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	for k, v := range env {
		st.cmd.Env = append(st.cmd.Env, k+"="+v)
	}
	st.cmd.Stdout, st.cmd.Stderr = logFile, logFile
	if err := st.cmd.Start(); err != nil {
		return nil, err
	}
	st.exited = make(chan struct{})
	go func() {
		_ = st.cmd.Wait()
		_ = logFile.Close()
		close(st.exited)
	}()
	st.base = fmt.Sprintf("http://127.0.0.1:%d", port)
	if err := waitReady(st.base, st.exited); err != nil {
		return nil, fmt.Errorf("%w (see %s)", err, st.logPath)
	}
	ok = true
	return st, nil
}

// respond answers as the auth service, the email service and the indexer.
func (st *stack) respond() error {
	profile := map[string]any{"success": true, "data": map[string]string{
		"given_name": "Smoke", "family_name": "Tester", "organization": "Example Org", "job_title": "Tester",
		"address": "1 Example Street", "city": "Springfield", "state_province": "CA", "postal_code": "90000", "country": "US",
	}}
	if _, err := st.nc.Subscribe(constants.AuthUserMetadataSubject, func(m *nats.Msg) {
		data, _ := json.Marshal(profile)
		_ = m.Respond(data)
	}); err != nil {
		return err
	}
	if _, err := st.nc.Subscribe(confirmation.SendSubject, func(m *nats.Msg) {
		var req map[string]string
		_ = json.Unmarshal(m.Data, &req)
		st.mu.Lock()
		st.emails = append(st.emails, req)
		st.mu.Unlock()
		_ = m.Respond([]byte(`{"email_id":"smoke-` + uuid.NewString() + `"}`))
	}); err != nil {
		return err
	}
	if _, err := st.nc.Subscribe("lfx.indexer.index.>", func(m *nats.Msg) {
		st.mu.Lock()
		st.indexed++
		st.mu.Unlock()
		_ = m.Respond([]byte("OK"))
	}); err != nil {
		return err
	}
	return st.nc.Flush()
}

// checkSideEffects reports what the fakes received: the confirmation email,
// to the fake person only, and index publications.
func (st *stack) checkSideEffects(r *runner) {
	deadline := time.Now().Add(90 * time.Second)
	for {
		st.mu.Lock()
		emails, indexed := len(st.emails), st.indexed
		var to string
		if emails > 0 {
			to = st.emails[0]["to"]
		}
		st.mu.Unlock()
		if (emails > 0 && indexed > 0) || time.Now().After(deadline) {
			r.add("(email service)", "one confirmation email to the fake person",
				emails == 1 && strings.HasSuffix(to, "@example.com"), fmt.Sprintf("%d emails", emails))
			r.add("(indexer)", "registration published", indexed > 0, fmt.Sprintf("%d index requests", indexed))
			return
		}
		time.Sleep(3 * time.Second)
	}
}

func (st *stack) stop() {
	st.once.Do(func() {
		if st.cmd != nil && st.cmd.Process != nil {
			_ = st.cmd.Process.Signal(os.Interrupt)
			select {
			case <-st.exited:
			case <-time.After(15 * time.Second):
				_ = st.cmd.Process.Kill()
			}
		}
		if st.jwks != nil {
			st.jwks.Close()
		}
		if st.nc != nil {
			st.nc.Close()
		}
		if st.ns != nil {
			st.ns.Shutdown()
		}
	})
}

func sign(key *rsa.PrivateKey, claims map[string]any) (string, error) {
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.PS256, Key: jose.JSONWebKey{Key: key, KeyID: "smoke"}},
		(&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		return "", err
	}
	return jwt.Signed(signer).Claims(jwt.Claims{
		Issuer: constants.DefaultIssuer, Audience: jwt.Audience{constants.DefaultAudience},
		IssuedAt: jwt.NewNumericDate(time.Now().Add(-time.Minute)), Expiry: jwt.NewNumericDate(time.Now().Add(2 * time.Hour)),
	}).Claims(claims).CompactSerialize()
}

// readVars reads KEY=value lines. Values are never printed.
func readVars(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	vars := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		k, v, found := strings.Cut(line, "=")
		if !found || strings.HasPrefix(line, "#") {
			continue
		}
		vars[strings.TrimSpace(strings.TrimPrefix(k, "export "))] = strings.Trim(strings.TrimSpace(v), `"'`)
	}
	return vars, sc.Err()
}

// cventBase makes the host an https base ending in /ea.
func cventBase(host string) string {
	host = strings.TrimRight(host, "/")
	if !strings.HasPrefix(host, "http") {
		host = "https://" + host
	}
	if u, err := url.Parse(host); err == nil && !strings.HasSuffix(strings.TrimRight(u.Path, "/"), "/ea") {
		host += "/ea"
	}
	return host
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func waitReady(base string, exited <-chan struct{}) error {
	for range 60 {
		select {
		case <-exited:
			return errors.New("the service exited at startup")
		default:
		}
		if res, err := http.Get(base + "/readyz"); err == nil {
			_ = res.Body.Close()
			if res.StatusCode == http.StatusOK {
				return nil
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	return errors.New("the service was not ready within 30s")
}
