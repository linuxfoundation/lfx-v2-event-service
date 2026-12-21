// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package snowflake

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	testKeyOnce sync.Once
	testKeyVal  *rsa.PrivateKey
)

func testKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	testKeyOnce.Do(func() {
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			panic(err)
		}
		testKeyVal = k
	})
	return testKeyVal
}

// verifyJWT checks the request's key-pair JWT against key and returns its
// claims.
func verifyJWT(t *testing.T, r *http.Request, key *rsa.PrivateKey) map[string]any {
	t.Helper()
	assert.Equal(t, "KEYPAIR_JWT", r.Header.Get("X-Snowflake-Authorization-Token-Type"))
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	require.True(t, ok)
	parts := strings.Split(token, ".")
	require.Len(t, parts, 3)
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	require.NoError(t, err)
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	require.NoError(t, rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], sig), "signed with the key")
	var header map[string]string
	raw, _ := base64.RawURLEncoding.DecodeString(parts[0])
	require.NoError(t, json.Unmarshal(raw, &header))
	assert.Equal(t, "RS256", header["alg"])
	var claims map[string]any
	raw, _ = base64.RawURLEncoding.DecodeString(parts[1])
	require.NoError(t, json.Unmarshal(raw, &claims))
	return claims
}

func newTestClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := New(Config{Account: "jnmhvwd-xpb85243", User: "lfx_event_service_user", Role: "R", Warehouse: "WH",
		PrivateKey: testKey(t), Timeout: 5 * time.Second, BaseURL: srv.URL})
	require.NoError(t, err)
	return c
}

func str(s string) *string { return &s }

func TestAStatementIsSentWithAKeyPairJWT(t *testing.T) {
	key := testKey(t)
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	require.NoError(t, err)
	sum := sha256.Sum256(der)
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v2/statements", r.URL.Path)
		assert.NotEmpty(t, r.URL.Query().Get("requestId"))
		claims := verifyJWT(t, r, key)
		assert.Equal(t, "JNMHVWD-XPB85243.LFX_EVENT_SERVICE_USER.SHA256:"+base64.StdEncoding.EncodeToString(sum[:]),
			claims["iss"], "the account and user, upper case, and the public key's fingerprint")
		assert.Equal(t, "JNMHVWD-XPB85243.LFX_EVENT_SERVICE_USER", claims["sub"])
		iat, exp := claims["iat"].(float64), claims["exp"].(float64)
		assert.LessOrEqual(t, exp-iat, float64(time.Hour/time.Second), "Snowflake accepts at most an hour")
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, "SELECT 1", body["statement"])
		assert.Equal(t, "WH", body["warehouse"])
		assert.Equal(t, "R", body["role"])
		assert.EqualValues(t, 5, body["timeout"])
		_, _ = io.WriteString(w, `{"resultSetMetaData":{"numRows":2,"partitionInfo":[{}]},
			"data":[["a",null],["b","c"]],"statementHandle":"h1"}`)
	})
	rows, err := c.Query(t.Context(), "SELECT 1")
	require.NoError(t, err)
	assert.Equal(t, [][]*string{{str("a"), nil}, {str("b"), str("c")}}, rows, "NULL is nil")
}

func TestTheAccountsRegionIsLeftOutOfTheJWT(t *testing.T) {
	c, err := New(Config{Account: "xy12345.us-east-2.aws", User: "u", PrivateKey: testKey(t)})
	require.NoError(t, err)
	assert.Equal(t, "XY12345.U", c.subject)
	assert.Equal(t, "https://xy12345.us-east-2.aws.snowflakecomputing.com", c.baseURL)
}

func TestAStatementStillRunningIsPolledUntilItIsDone(t *testing.T) {
	var polls atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		verifyJWT(t, r, testKey(t))
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"statementHandle":"h/1","message":"running"}`)
			return
		}
		assert.Equal(t, "/api/v2/statements/h%2F1", r.URL.EscapedPath(), "the handle, escaped")
		assert.Empty(t, r.URL.Query().Get("partition"))
		if polls.Add(1) < 2 {
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"statementHandle":"h/1"}`)
			return
		}
		_, _ = io.WriteString(w, `{"resultSetMetaData":{"numRows":1,"partitionInfo":[{}]},"data":[["x"]],"statementHandle":"h/1"}`)
	})
	rows, err := c.Query(t.Context(), "SELECT 1")
	require.NoError(t, err)
	assert.Equal(t, [][]*string{{str("x")}}, rows)
	assert.EqualValues(t, 2, polls.Load())
}

func TestEveryPartitionIsRead(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		verifyJWT(t, r, testKey(t))
		switch r.URL.Query().Get("partition") {
		case "":
			_, _ = io.WriteString(w, `{"resultSetMetaData":{"numRows":3,"partitionInfo":[{},{},{}]},
				"data":[["1"]],"statementHandle":"h"}`)
		case "1":
			_, _ = io.WriteString(w, `{"data":[["2"]]}`)
		case "2":
			_, _ = io.WriteString(w, `{"data":[["3"]]}`)
		}
	})
	rows, err := c.Query(t.Context(), "SELECT 1")
	require.NoError(t, err)
	assert.Equal(t, [][]*string{{str("1")}, {str("2")}, {str("3")}}, rows)
}

func TestAResultMissingRowsIsAnError(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"resultSetMetaData":{"numRows":3,"partitionInfo":[{}]},"data":[["1"]],"statementHandle":"h"}`)
	})
	_, err := c.Query(t.Context(), "SELECT 1")
	assert.ErrorContains(t, err, "1 rows read of 3")
}

func TestAResultWithoutMetadataIsAnError(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"data":[],"statementHandle":"h"}`)
	})
	_, err := c.Query(t.Context(), "SELECT 1")
	assert.ErrorContains(t, err, "without metadata")
}

func TestARefusalIsAnErrorThatNeverQuotesTheKey(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"code":"390144","message":"JWT token is invalid.","sqlState":"08001"}`)
	})
	_, err := c.Query(t.Context(), "SELECT 1")
	var e *Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, &Error{Status: 401, Code: "390144", SQLState: "08001", Message: "JWT token is invalid."}, e)
	pem, _ := x509.MarshalPKCS8PrivateKey(testKey(t))
	assert.NotContains(t, err.Error(), base64.StdEncoding.EncodeToString(pem)[:40])
}

func TestARefusalWithoutABodyIsNamedByItsStatus(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	})
	_, err := c.Query(t.Context(), "SELECT 1")
	var e *Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, "Bad Gateway", e.Message)
}

func TestARefusalWithoutAMessageIsNamedByItsStatus(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"code":"000001"}`)
	})
	_, err := c.Query(t.Context(), "SELECT 1")
	var e *Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, &Error{Status: 503, Code: "000001", Message: "Service Unavailable"}, e)
}

func TestAResponseTooLargeIsRefused(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":"` + strings.Repeat("x", maxResponseBytes) + `"}`))
	})
	_, err := c.Query(t.Context(), "SELECT 1")
	assert.ErrorContains(t, err, "too large")
}

func TestAnAcceptedStatementWithoutAHandleIsAnError(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{}`)
	})
	_, err := c.Query(t.Context(), "SELECT 1")
	assert.ErrorContains(t, err, "without a handle")
}

func TestTheJWTIsReusedUntilShortlyBeforeItExpires(t *testing.T) {
	c, err := New(Config{Account: "a", User: "u", PrivateKey: testKey(t)})
	require.NoError(t, err)
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return now }
	first, err := c.jwt()
	require.NoError(t, err)
	now = now.Add(tokenLifetime - tokenRenewal - time.Second)
	again, err := c.jwt()
	require.NoError(t, err)
	assert.Equal(t, first, again, "still valid for more than the renewal margin")
	now = now.Add(2 * time.Second)
	renewed, err := c.jwt()
	require.NoError(t, err)
	assert.NotEqual(t, first, renewed, "renewed within the margin")
}

func TestNewNeedsAnAccountAUserAndAKey(t *testing.T) {
	for name, cfg := range map[string]Config{
		"no account": {User: "u", PrivateKey: testKey(t)},
		"no user":    {Account: "a", PrivateKey: testKey(t)},
		"no key":     {Account: "a", User: "u"},
	} {
		_, err := New(cfg)
		assert.Error(t, err, name)
	}
}

func TestAFailedConnectionIsAnError(t *testing.T) {
	c, err := New(Config{Account: "a", User: "u", PrivateKey: testKey(t), BaseURL: "http://127.0.0.1:1",
		Timeout: time.Second})
	require.NoError(t, err)
	_, err = c.Query(t.Context(), "SELECT 1")
	require.Error(t, err)
	var e *Error
	assert.False(t, errors.As(err, &e), "not a refusal")
}
