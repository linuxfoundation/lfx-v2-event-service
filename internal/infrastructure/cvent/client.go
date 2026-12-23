// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package cvent is the client for the Cvent REST API. This service is the only
// part of LFX that calls Cvent.
//
// Logs carry only the method, the path template, the status and the reason:
// never tokens, credentials, query values, response bodies, or contact or
// attendee details.
package cvent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/metric"
	"golang.org/x/sync/singleflight"
	"golang.org/x/time/rate"
)

const (
	// tokenExpiryBuffer renews a token this long before Cvent expires it,
	// or halfway through a shorter lifetime.
	tokenExpiryBuffer    = 60 * time.Second
	defaultTokenLifetime = 300 * time.Second

	// readMaxAttempts caps the requests of one read, whatever mix of
	// failures it meets, in line with Cvent's "stop after five attempts".
	readMaxAttempts = 5

	// Cvent's documented backoff for the per-second rate limit: 2s plus
	// 1-1000ms jitter, doubling up to 16s.
	rateLimitBaseDelay = 2 * time.Second
	rateLimitMaxDelay  = 16 * time.Second

	// Reads that fail in transit or with a 5xx are retried briefly, at most
	// this many attempts of the read's budget.
	transientBaseDelay   = 500 * time.Millisecond
	transientMaxAttempts = 3

	// maxPages bounds a paginated read. A longer list fails rather than
	// being returned short.
	maxPages = 100

	// authorizeRounds bounds how often a request replaces a token that
	// expired or was invalidated while it waited on the limiter.
	authorizeRounds = 3

	maxResponseBytes = 8 << 20
	maxDrainBytes    = 64 << 10
)

// dailyQuotaMessage is how Cvent's 429 body says the daily quota is used up,
// as opposed to "Too Many Requests" for the per-second rate.
const dailyQuotaMessage = "limit exceeded"

// Limiter paces outbound calls.
type Limiter interface {
	Wait(ctx context.Context) error
}

// Config configures a Client.
type Config struct {
	// BaseURL is the regional API base of LF's account, including the /ea
	// path, for example https://api-platform.cvent.com/ea. It must be https.
	BaseURL      string
	ClientID     string
	ClientSecret string
	// Timeout bounds each HTTP request, including the token request.
	Timeout time.Duration
	// RequestsPerSecond paces this process. Cvent's limit applies to the
	// whole account; sharing it between replicas and integrations is not
	// decided yet (issue #15).
	RequestsPerSecond float64

	// HTTPClient, Tokens and Limiter override the defaults, for tests.
	HTTPClient *http.Client
	Tokens     TokenCache
	Limiter    Limiter
	// MeterProvider receives the client's metrics; nil uses the global one.
	MeterProvider metric.MeterProvider
	// QuotaGate shares the daily-quota pause between clients and replicas;
	// nil keeps it to this client.
	QuotaGate QuotaGate
}

// Client calls the Cvent REST API.
type Client struct {
	clientID     string
	clientSecret string
	baseURL      string
	tokenURL     string

	http    *http.Client
	tokens  TokenCache
	limiter Limiter
	flight  singleflight.Group
	// rejected holds every unexpired token this process invalidated after a
	// 401, by value with its expiry, so none is used again, even when the
	// cache could not drop it or 401s arrive out of order.
	rejectedMu sync.Mutex
	rejected   map[string]time.Time

	metrics *metrics
	gate    QuotaGate

	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) error
}

var _ API = (*Client)(nil)

// New builds a Client from a validated configuration.
func New(cfg Config) (*Client, error) {
	base := strings.TrimRight(cfg.BaseURL, "/")
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("cvent: base URL must be an https URL without query or fragment")
	}
	if cfg.ClientID == "" || cfg.ClientSecret == "" {
		return nil, errors.New("cvent: client credentials are required")
	}
	if cfg.Timeout <= 0 {
		return nil, errors.New("cvent: timeout must be positive")
	}
	if cfg.RequestsPerSecond <= 0 && cfg.Limiter == nil {
		return nil, errors.New("cvent: requests per second must be positive")
	}

	c := &Client{
		clientID:     cfg.ClientID,
		clientSecret: cfg.ClientSecret,
		baseURL:      base,
		tokenURL:     base + "/oauth2/token",
		tokens:       cfg.Tokens,
		limiter:      cfg.Limiter,
		metrics:      newMetrics(cfg.MeterProvider),
		gate:         cfg.QuotaGate,
		now:          time.Now,
		sleep:        sleepContext,
	}
	// A private copy, so the redirect policy also holds for a supplied client.
	hc := http.Client{Timeout: cfg.Timeout}
	if cfg.HTTPClient != nil {
		hc = *cfg.HTTPClient
		if hc.Timeout <= 0 {
			hc.Timeout = cfg.Timeout
		}
	}
	// Credentials and tokens must never follow a redirect, even to the same host.
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.http = &hc
	if c.tokens == nil {
		c.tokens = &MemoryTokenCache{}
	}
	if c.limiter == nil {
		c.limiter = rate.NewLimiter(rate.Limit(cfg.RequestsPerSecond), 1)
	}
	if c.gate == nil {
		c.gate = &LocalQuotaGate{}
	}
	return c, nil
}

// quotaPaused reports whether the account's daily quota is known to be
// exhausted. No request is sent then: every 429 counts toward the usage.
func (c *Client) quotaPaused() bool {
	return c.now().Before(c.gate.PausedUntil())
}

// quotaExhausted pauses every client sharing the gate until the quota resets.
func (c *Client) quotaExhausted(ctx context.Context, endpoint string) {
	c.metrics.recordRateLimited(ctx, endpoint, limitDaily)
	c.gate.Pause(ctx, QuotaResetAfter(c.now()))
}

// get reads one resource and decodes it into out.
//
// A read is safe to repeat, so it is retried after a network failure or a
// 5xx, after a per-second 429 with Cvent's documented backoff, and once with
// a fresh token after a 401. All of these share one budget of
// readMaxAttempts requests. A 429 for the daily quota is not retried.
func (c *Client) get(ctx context.Context, path string, out any) error {
	log := slog.With("cvent_method", http.MethodGet, "cvent_path", pathTemplate(path))
	attempts, transient, limited := 0, 0, 0
	refreshed := false
	retryTransient := func() bool {
		transient++
		return ctx.Err() == nil && attempts < readMaxAttempts && transient < transientMaxAttempts &&
			c.sleep(ctx, transientDelay(transient)) == nil
	}

	for {
		if c.quotaPaused() {
			return fail(ReasonQuotaExhausted, 0)
		}
		attempts++
		token, err := c.authorize(ctx)
		if err != nil {
			return err
		}

		resp, err := c.send(ctx, http.MethodGet, path, token.Value, nil)
		if err != nil {
			if retryTransient() {
				continue
			}
			log.WarnContext(ctx, "cvent read failed", "reason", ReasonNetwork, "attempts", attempts)
			return fail(ReasonNetwork, 0)
		}

		status := resp.StatusCode
		switch {
		case status >= 200 && status < 300:
			err := decode(resp, out)
			if errors.Is(err, errBodyInterrupted) {
				// The connection dropped mid-body: as safe to retry as a failed send.
				if retryTransient() {
					continue
				}
				log.WarnContext(ctx, "cvent read failed", "reason", ReasonNetwork, "attempts", attempts)
				return fail(ReasonNetwork, status)
			}
			if err != nil {
				log.WarnContext(ctx, "cvent response is not readable", "status", status)
				return fail(ReasonBadResponse, status)
			}
			return nil
		case status == http.StatusUnauthorized:
			drain(resp)
			c.invalidate(ctx, token)
			if !refreshed && attempts < readMaxAttempts {
				refreshed = true
				continue
			}
			log.WarnContext(ctx, "cvent rejected a fresh token", "status", status)
			return fail(ReasonUnauthorized, status)
		case status == http.StatusTooManyRequests:
			if isDailyQuota(resp) {
				c.quotaExhausted(ctx, pathTemplate(path))
				log.ErrorContext(ctx, "cvent daily quota exhausted", "status", status)
				return fail(ReasonQuotaExhausted, status)
			}
			c.metrics.recordRateLimited(ctx, pathTemplate(path), limitPerSecond)
			limited++
			if attempts < readMaxAttempts && c.sleep(ctx, rateLimitDelay(limited)) == nil {
				continue
			}
			log.WarnContext(ctx, "cvent rate limit retries exhausted", "status", status, "attempts", attempts)
			return fail(ReasonRateLimited, status)
		case status >= 500:
			drain(resp)
			if retryTransient() {
				continue
			}
			log.WarnContext(ctx, "cvent server error", "status", status, "attempts", attempts)
			return fail(ReasonServerError, status)
		case status >= 400:
			drain(resp)
			reason := clientErrorReason(status)
			if reason != ReasonNotFound {
				log.WarnContext(ctx, "cvent refused a read", "status", status, "reason", reason)
			}
			return fail(reason, status)
		default:
			// A redirect or other unexpected status: never followed.
			drain(resp)
			log.WarnContext(ctx, "cvent returned an unexpected status", "status", status)
			return fail(ReasonBadResponse, status)
		}
	}
}

// write sends one create or update and decodes a 2xx body into out.
//
// A write is sent once. A request that may have reached Cvent but has no
// readable answer is ReasonOutcomeUnknown: the caller establishes what
// happened by reading Cvent and never replays it. Statuses that mean Cvent
// did not process the request (4xx, including 429) keep their own reasons.
func (c *Client) write(ctx context.Context, method, path string, body any, out any) error {
	log := slog.With("cvent_method", method, "cvent_path", pathTemplate(path))
	// A nil body sends none, as Cvent's link operations take none.
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return fail(ReasonInvalidInput, 0)
		}
	}
	if c.quotaPaused() {
		return fail(ReasonQuotaExhausted, 0)
	}
	token, err := c.authorize(ctx)
	if err != nil {
		return err
	}

	resp, err := c.send(ctx, method, path, token.Value, payload)
	if err != nil {
		log.ErrorContext(ctx, "cvent write outcome unknown", "reason", ReasonOutcomeUnknown)
		return fail(ReasonOutcomeUnknown, 0)
	}

	status := resp.StatusCode
	switch {
	case status >= 200 && status < 300:
		if err := decode(resp, out); err != nil {
			log.ErrorContext(ctx, "cvent write outcome unknown: response not readable", "status", status)
			return fail(ReasonOutcomeUnknown, status)
		}
		return nil
	case status == http.StatusUnauthorized:
		drain(resp)
		c.invalidate(ctx, token)
		log.WarnContext(ctx, "cvent rejected the token", "status", status)
		return fail(ReasonUnauthorized, status)
	case status == http.StatusTooManyRequests:
		if isDailyQuota(resp) {
			c.quotaExhausted(ctx, pathTemplate(path))
			log.ErrorContext(ctx, "cvent daily quota exhausted", "status", status)
			return fail(ReasonQuotaExhausted, status)
		}
		c.metrics.recordRateLimited(ctx, pathTemplate(path), limitPerSecond)
		log.WarnContext(ctx, "cvent rate limited a write", "status", status)
		return fail(ReasonRateLimited, status)
	case status >= 500:
		drain(resp)
		log.ErrorContext(ctx, "cvent write outcome unknown", "status", status, "reason", ReasonOutcomeUnknown)
		return fail(ReasonOutcomeUnknown, status)
	case status >= 400:
		refusal, _ := io.ReadAll(io.LimitReader(resp.Body, maxDrainBytes))
		drain(resp)
		reason := clientErrorReason(status)
		log.WarnContext(ctx, "cvent refused a write", append([]any{"status", status, "reason", reason}, rejectionAttrs(refusal)...)...)
		return fail(reason, status)
	default:
		// A redirect or other unexpected status may follow a committed write,
		// so only a 4xx counts as definitively not processed.
		drain(resp)
		log.ErrorContext(ctx, "cvent write outcome unknown: unexpected status", "status", status)
		return fail(ReasonOutcomeUnknown, status)
	}
}

func (c *Client) send(ctx context.Context, method, path, token string, payload []byte) (*http.Response, error) {
	var reader io.Reader
	if payload != nil {
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return c.do(ctx, req, pathTemplate(path))
}

// do sends a request and records it under endpoint, a template naming no ID.
func (c *Client) do(ctx context.Context, req *http.Request, endpoint string) (*http.Response, error) {
	start := time.Now()
	resp, err := c.http.Do(req)
	status := 0
	if err == nil {
		status = resp.StatusCode
	}
	c.metrics.recordRequest(ctx, req.Method, endpoint, status, time.Since(start))
	return resp, err
}

// authorize waits for this request's turn at the limiter and returns a token
// that is still current once the turn comes.
//
// The token is taken before the wait, so callers that queued behind one
// token fetch each wait their own turn afterwards instead of sending together
// when it lands. A token that expired, or was rejected and invalidated by
// another request, during the wait is replaced, with any new fetch and the
// request each paced again.
func (c *Client) authorize(ctx context.Context) (Token, error) {
	for range authorizeRounds {
		token, err := c.token(ctx)
		if err != nil {
			return Token{}, err
		}
		if err := c.limiter.Wait(ctx); err != nil {
			return Token{}, fail(ReasonNetwork, 0)
		}
		// The quota may have run out while this request waited its turn.
		if c.quotaPaused() {
			return Token{}, fail(ReasonQuotaExhausted, 0)
		}
		if c.current(ctx, token) {
			return token, nil
		}
	}
	slog.WarnContext(ctx, "cvent token kept changing while waiting on the rate limiter")
	return Token{}, fail(ReasonNetwork, 0)
}

// current reports whether the token can still be sent: it is unexpired, this
// process has not invalidated it, and the cache holds no other token. An
// empty or unreadable cache does not retire the token, so a token whose
// caching failed is still used.
func (c *Client) current(ctx context.Context, t Token) bool {
	if !c.usable(t) {
		return false
	}
	cached, ok, err := c.tokens.Get(ctx)
	return err != nil || !ok || cached.Value == t.Value
}

// token returns the cached token, or fetches one. Concurrent callers in this
// process share one fetch, which is not cancelled when one of them gives up.
func (c *Client) token(ctx context.Context) (Token, error) {
	if t, ok := c.cachedToken(ctx); ok {
		return t, nil
	}
	ch := c.flight.DoChan("token", func() (any, error) {
		// A caller that missed the cache just before another fetch finished
		// finds the new token here instead of fetching again.
		if t, ok := c.cachedToken(ctx); ok {
			return t, nil
		}
		// The fetch is shared and may outlive its caller, so it belongs to
		// no operation.
		return c.fetchToken(withoutOperation(context.WithoutCancel(ctx)))
	})
	select {
	case <-ctx.Done():
		return Token{}, fail(ReasonNetwork, 0)
	case r := <-ch:
		if r.Err != nil {
			return Token{}, r.Err
		}
		return r.Val.(Token), nil
	}
}

func (c *Client) cachedToken(ctx context.Context) (Token, bool) {
	t, ok, err := c.tokens.Get(ctx)
	if err != nil || !ok || !c.usable(t) {
		return Token{}, false
	}
	return t, true
}

// usable reports whether the token is unexpired and was not rejected here.
func (c *Client) usable(t Token) bool {
	if !c.fresh(t) {
		return false
	}
	c.rejectedMu.Lock()
	defer c.rejectedMu.Unlock()
	_, rejected := c.rejected[t.Value]
	return !rejected
}

// fresh reports whether the token can still be sent. ExpiresAt already
// includes tokenExpiryBuffer.
func (c *Client) fresh(t Token) bool {
	return t.Value != "" && c.now().Before(t.ExpiresAt)
}

// fetchToken uses OAuth2 client credentials, as proven on the test event.
func (c *Client) fetchToken(ctx context.Context) (Token, error) {
	// Token requests are paced too, so repeated auth failures cannot hammer
	// the token endpoint.
	if err := c.limiter.Wait(ctx); err != nil {
		return Token{}, fail(ReasonNetwork, 0)
	}
	if c.quotaPaused() {
		return Token{}, fail(ReasonQuotaExhausted, 0)
	}
	form := url.Values{"grant_type": {"client_credentials"}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.tokenURL, strings.NewReader(form))
	if err != nil {
		return Token{}, fail(ReasonInvalidInput, 0)
	}
	basic := base64.StdEncoding.EncodeToString([]byte(c.clientID + ":" + c.clientSecret))
	req.Header.Set("Authorization", "Basic "+basic)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := c.do(ctx, req, tokenEndpoint)
	if err != nil {
		slog.WarnContext(ctx, "cvent token request failed", "reason", ReasonNetwork)
		return Token{}, fail(ReasonNetwork, 0)
	}
	status := resp.StatusCode
	if status < 200 || status >= 300 {
		reason := ReasonRejected
		switch {
		case status == http.StatusUnauthorized || status == http.StatusForbidden:
			reason = ReasonUnauthorized
		case status == http.StatusTooManyRequests && isDailyQuota(resp):
			reason = ReasonQuotaExhausted
			c.quotaExhausted(ctx, tokenEndpoint)
		case status == http.StatusTooManyRequests:
			reason = ReasonRateLimited
			c.metrics.recordRateLimited(ctx, tokenEndpoint, limitPerSecond)
		case status >= 500:
			reason = ReasonServerError
		}
		drain(resp)
		slog.WarnContext(ctx, "cvent token request refused", "status", status, "reason", reason)
		return Token{}, fail(reason, status)
	}

	var body struct {
		AccessToken string   `json:"access_token"`
		ExpiresIn   *float64 `json:"expires_in"`
		Scope       string   `json:"scope"`
	}
	if err := decode(resp, &body); err != nil || body.AccessToken == "" {
		// A token that cannot be read is a failure of Cvent's token service,
		// never of the data a caller asked for.
		reason := ReasonServerError
		if errors.Is(err, errBodyInterrupted) {
			reason = ReasonNetwork
		}
		slog.WarnContext(ctx, "cvent token response is not readable", "status", status, "reason", reason)
		return Token{}, fail(reason, status)
	}
	lifetime := defaultTokenLifetime
	if body.ExpiresIn != nil && *body.ExpiresIn > 0 {
		lifetime = time.Duration(*body.ExpiresIn * float64(time.Second))
	}
	// A short-lived token keeps half its lifetime rather than none.
	lifetime -= min(tokenExpiryBuffer, lifetime/2)
	token := Token{Value: body.AccessToken, ExpiresAt: c.now().Add(lifetime), Scope: body.Scope}
	if err := c.tokens.Put(ctx, token); err != nil {
		slog.WarnContext(ctx, "cvent token could not be cached")
	}
	return token, nil
}

func (c *Client) invalidate(ctx context.Context, token Token) {
	c.rejectedMu.Lock()
	now := c.now()
	for v, expires := range c.rejected {
		if !now.Before(expires) {
			delete(c.rejected, v)
		}
	}
	if c.rejected == nil {
		c.rejected = map[string]time.Time{}
	}
	c.rejected[token.Value] = token.ExpiresAt
	c.rejectedMu.Unlock()

	if err := c.tokens.Invalidate(ctx, token.Value); err != nil {
		slog.WarnContext(ctx, "cvent token could not be invalidated")
	}
}

// listPage is Cvent's list response: data plus a token for the next page.
type listPage struct {
	Data   []json.RawMessage `json:"data"`
	Paging *struct {
		NextToken string `json:"nextToken"`
	} `json:"paging"`
}

// list reads every page of a list of at most maxPages.
func (c *Client) list(ctx context.Context, path string, query [][2]string) ([]json.RawMessage, error) {
	return c.listUpTo(ctx, maxPages, path, query)
}

// listUpTo reads every page of a list. Any failed page fails the whole read,
// and a list that does not end within limit pages, or repeats a page token, is
// a bad response: a partial list is never returned as complete.
func (c *Client) listUpTo(ctx context.Context, limit int, path string, query [][2]string) ([]json.RawMessage, error) {
	var items []json.RawMessage
	seen := map[string]bool{}
	next := ""
	for range limit {
		params := query
		if next != "" {
			params = append(append([][2]string{}, query...), [2]string{"token", next})
		}
		target := path
		if len(params) > 0 {
			target += "?" + encodeQuery(params)
		}
		var body json.RawMessage
		if err := c.get(ctx, target, &body); err != nil {
			if next != "" && IsReason(err, ReasonNotFound) {
				// The list existed on the first page, so a missing later page
				// means it is incomplete, not that nothing was found.
				slog.WarnContext(ctx, "cvent list page vanished", "cvent_path", pathTemplate(path))
				return nil, fail(ReasonBadResponse, http.StatusNotFound)
			}
			return nil, err
		}
		var page listPage
		if err := json.Unmarshal(body, &page); err != nil || page.Data == nil {
			slog.WarnContext(ctx, "cvent list page has no data", "cvent_path", pathTemplate(path),
				"shape", jsonShape(body))
			return nil, fail(ReasonBadResponse, 0)
		}
		items = append(items, page.Data...)
		if page.Paging == nil || page.Paging.NextToken == "" {
			return items, nil
		}
		next = page.Paging.NextToken
		if seen[next] {
			slog.WarnContext(ctx, "cvent list repeated a page token", "cvent_path", pathTemplate(path))
			return nil, fail(ReasonBadResponse, 0)
		}
		seen[next] = true
	}
	slog.WarnContext(ctx, "cvent list exceeded the page bound", "cvent_path", pathTemplate(path), "pages", limit)
	return nil, fail(ReasonBadResponse, 0)
}

// itemResult is one item of a multi-status (207) write response. Data holds
// the created entity, or the rejection when the item failed.
type itemResult struct {
	Status int             `json:"status"`
	Data   json.RawMessage `json:"data"`
}

// created returns the id of the entity an item created, if it holds one. ok
// is false when data is neither absent, null nor an object with a string id:
// such an item is not read, whatever its status.
func (r itemResult) created() (id string, ok bool) {
	if len(r.Data) == 0 {
		return "", true
	}
	var created *struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(r.Data, &created) != nil {
		return "", false
	}
	if created == nil {
		return "", true
	}
	return created.ID, true
}

// createOne posts a one-item array and returns the created id. Cvent answers
// with a list of per-item results, so an HTTP 2xx or 207 is not success: the
// item's own status decides. Item messages are never logged, because Cvent
// may repeat submitted values in them: a rejection logs only what
// rejectionAttrs allows.
func (c *Client) createOne(ctx context.Context, path string, item any) (string, error) {
	// Each item is kept raw too: a rejection is read from the whole item,
	// whose own message may name the field.
	var results []json.RawMessage
	if err := c.write(ctx, http.MethodPost, path, []any{item}, &results); err != nil {
		return "", err
	}
	log := slog.With("cvent_path", pathTemplate(path))
	if len(results) != 1 {
		log.ErrorContext(ctx, "cvent write outcome unknown: unexpected item count", "items", len(results))
		return "", fail(ReasonOutcomeUnknown, 0)
	}
	var r itemResult
	if json.Unmarshal(results[0], &r) != nil {
		log.ErrorContext(ctx, "cvent write outcome unknown: item not readable")
		return "", fail(ReasonOutcomeUnknown, 0)
	}
	id, ok := r.created()
	if !ok {
		log.ErrorContext(ctx, "cvent write outcome unknown: item not readable", "item_status", r.Status)
		return "", fail(ReasonOutcomeUnknown, r.Status)
	}
	switch {
	case r.Status >= 200 && r.Status < 300 && IsID(id):
		return id, nil
	case r.Status >= 400 && r.Status < 500:
		log.WarnContext(ctx, "cvent write item rejected", append([]any{"item_status", r.Status}, rejectionAttrs(results[0])...)...)
		return "", fail(ReasonItemRejected, r.Status)
	default:
		// A 2xx item without a usable id, a 5xx item or an unknown status
		// may still have been created.
		log.ErrorContext(ctx, "cvent write outcome unknown", "item_status", r.Status)
		return "", fail(ReasonOutcomeUnknown, r.Status)
	}
}

func clientErrorReason(status int) Reason {
	switch status {
	case http.StatusUnauthorized:
		return ReasonUnauthorized
	case http.StatusForbidden:
		return ReasonForbidden
	case http.StatusNotFound:
		return ReasonNotFound
	default:
		return ReasonRejected
	}
}

// isDailyQuota reads a 429 body to tell the daily quota from the per-second
// rate, then discards it. The body is never logged or returned.
func isDailyQuota(resp *http.Response) bool {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxDrainBytes))
	drain(resp)
	return strings.Contains(strings.ToLower(string(body)), dailyQuotaMessage)
}

// errBodyInterrupted means the body could not be read to its end, as opposed
// to a complete body that is not valid JSON.
var errBodyInterrupted = errors.New("response body interrupted")

// decode reads the whole body, then decodes it into out.
func decode(resp *http.Response, out any) error {
	defer drain(resp)
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return errBodyInterrupted
	}
	if len(body) > maxResponseBytes {
		return errors.New("response body too large")
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode: %w", err)
	}
	return nil
}

func rateLimitDelay(attempt int) time.Duration {
	d := min(rateLimitBaseDelay<<(attempt-1), rateLimitMaxDelay)
	return d + time.Duration(1+rand.Int64N(1000))*time.Millisecond
}

func transientDelay(attempt int) time.Duration {
	return transientBaseDelay<<(attempt-1) + time.Duration(rand.Int64N(250))*time.Millisecond
}

// drain discards what is left of a response body without keeping it.
func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
	_ = resp.Body.Close()
}

func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
