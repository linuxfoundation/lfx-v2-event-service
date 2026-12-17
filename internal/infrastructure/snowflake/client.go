// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package snowflake reads Snowflake through its SQL API, authenticated with a
// key pair. It runs read-only statements and returns their rows as strings.
package snowflake

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	// tokenLifetime is how long a key-pair JWT is valid; Snowflake accepts
	// at most an hour.
	tokenLifetime = 59 * time.Minute
	// tokenRenewal is how long before it expires a JWT is replaced.
	tokenRenewal = 5 * time.Minute
	// maxResponseBytes bounds one response body.
	maxResponseBytes = 32 << 20
	// pollInterval is how often a statement still running is checked.
	pollInterval = 500 * time.Millisecond
	userAgent    = "lfx-v2-event-service"
)

// Config configures the client. None of it but PrivateKey is secret.
type Config struct {
	// Account is the account identifier, such as ORG-ACCOUNT.
	Account   string
	User      string
	Role      string
	Warehouse string
	// PrivateKey is the user's key pair; Snowflake holds its public key.
	PrivateKey *rsa.PrivateKey
	// Timeout bounds one statement, its polling and its partitions.
	Timeout time.Duration
	// BaseURL overrides https://<account>.snowflakecomputing.com, for tests.
	BaseURL string
	// HTTPClient overrides the default client, for tests.
	HTTPClient *http.Client
}

// Client runs statements through Snowflake's SQL API.
type Client struct {
	cfg     Config
	baseURL string
	http    *http.Client
	issuer  string
	subject string
	now     func() time.Time

	mu      sync.Mutex
	token   string
	expires time.Time
}

// New returns a client for cfg.
func New(cfg Config) (*Client, error) {
	if cfg.Account == "" || cfg.User == "" || cfg.PrivateKey == nil {
		return nil, errors.New("snowflake: account, user and private key are required")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = time.Minute
	}
	der, err := x509.MarshalPKIXPublicKey(&cfg.PrivateKey.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("snowflake: public key: %w", err)
	}
	sum := sha256.Sum256(der)
	// The JWT names the account without its region or cloud, upper case.
	account := strings.ToUpper(cfg.Account)
	if i := strings.IndexByte(account, '.'); i >= 0 {
		account = account[:i]
	}
	subject := account + "." + strings.ToUpper(cfg.User)
	base := cfg.BaseURL
	if base == "" {
		base = "https://" + strings.ToLower(cfg.Account) + ".snowflakecomputing.com"
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: cfg.Timeout}
	}
	return &Client{cfg: cfg, baseURL: strings.TrimRight(base, "/"), http: httpClient,
		issuer:  subject + ".SHA256:" + base64.StdEncoding.EncodeToString(sum[:]),
		subject: subject, now: time.Now}, nil
}

// Error is Snowflake's refusal of a request or a statement. Its message can
// quote the statement, never the key.
type Error struct {
	Status   int
	Code     string
	SQLState string
	Message  string
}

func (e *Error) Error() string {
	return fmt.Sprintf("snowflake: status %d, code %s, sql state %s: %s", e.Status, e.Code, e.SQLState, e.Message)
}

// Query runs statement and returns its rows, every partition of them, each
// value as Snowflake's string form: nil for SQL NULL.
func (c *Client) Query(ctx context.Context, statement string) ([][]*string, error) {
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	body, err := json.Marshal(map[string]any{
		"statement": statement,
		"timeout":   int(c.cfg.Timeout / time.Second),
		"warehouse": c.cfg.Warehouse,
		"role":      c.cfg.Role,
	})
	if err != nil {
		return nil, err
	}
	q := url.Values{"requestId": {uuid.NewString()}}
	res, status, err := c.do(ctx, http.MethodPost, "/api/v2/statements?"+q.Encode(), body)
	if err != nil {
		return nil, err
	}
	// 202: the statement is still running; its status URL answers 200 once
	// it is done.
	for status == http.StatusAccepted {
		if res.StatementHandle == "" {
			return nil, errors.New("snowflake: statement accepted without a handle")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(pollInterval):
		}
		if res, status, err = c.do(ctx, http.MethodGet, statementPath(res.StatementHandle, -1), nil); err != nil {
			return nil, err
		}
	}
	rows := res.Data
	if res.Meta == nil {
		return nil, errors.New("snowflake: result without metadata")
	}
	for i := 1; i < len(res.Meta.PartitionInfo); i++ {
		part, _, err := c.do(ctx, http.MethodGet, statementPath(res.StatementHandle, i), nil)
		if err != nil {
			return nil, err
		}
		rows = append(rows, part.Data...)
	}
	if res.Meta.NumRows != len(rows) {
		return nil, fmt.Errorf("snowflake: %d rows read of %d", len(rows), res.Meta.NumRows)
	}
	return rows, nil
}

func statementPath(handle string, partition int) string {
	p := "/api/v2/statements/" + url.PathEscape(handle)
	if partition >= 0 {
		p += "?partition=" + fmt.Sprint(partition)
	}
	return p
}

type result struct {
	Meta            *resultMeta `json:"resultSetMetaData"`
	Data            [][]*string `json:"data"`
	StatementHandle string      `json:"statementHandle"`
	Code            string      `json:"code"`
	SQLState        string      `json:"sqlState"`
	Message         string      `json:"message"`
}

type resultMeta struct {
	NumRows       int        `json:"numRows"`
	PartitionInfo []struct{} `json:"partitionInfo"`
}

// do sends one request and decodes its result. Any status but 200 and 202
// is an *Error.
func (c *Client) do(ctx context.Context, method, path string, body []byte) (*result, int, error) {
	token, err := c.jwt()
	if err != nil {
		return nil, 0, err
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Snowflake-Authorization-Token-Type", "KEYPAIR_JWT")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("snowflake: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("snowflake: reading the response: %w", err)
	}
	if len(raw) > maxResponseBytes {
		return nil, resp.StatusCode, errors.New("snowflake: response too large")
	}
	var res result
	decodeErr := json.Unmarshal(raw, &res)
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		e := &Error{Status: resp.StatusCode, Code: res.Code, SQLState: res.SQLState, Message: res.Message}
		if decodeErr != nil || e.Message == "" {
			e.Message = http.StatusText(resp.StatusCode)
		}
		return nil, resp.StatusCode, e
	}
	if decodeErr != nil {
		return nil, resp.StatusCode, fmt.Errorf("snowflake: decoding the response: %w", decodeErr)
	}
	return &res, resp.StatusCode, nil
}

// jwt returns a key-pair JWT, renewed shortly before it expires.
func (c *Client) jwt() (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if c.token != "" && now.Add(tokenRenewal).Before(c.expires) {
		return c.token, nil
	}
	expires := now.Add(tokenLifetime)
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	claims, _ := json.Marshal(map[string]any{
		"iss": c.issuer, "sub": c.subject, "iat": now.Unix(), "exp": expires.Unix(),
	})
	enc := base64.RawURLEncoding
	signing := enc.EncodeToString(header) + "." + enc.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, c.cfg.PrivateKey, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("snowflake: signing the token: %w", err)
	}
	c.token, c.expires = signing+"."+enc.EncodeToString(sig), expires
	return c.token, nil
}
