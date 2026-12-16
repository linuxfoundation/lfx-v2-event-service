// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package config

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func snowflakeEnv(t *testing.T) (map[string]string, *rsa.PrivateKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return map[string]string{
		"SNOWFLAKE_ACCOUNT":     "JNMHVWD-XPB85243",
		"SNOWFLAKE_USER":        "LFX_EVENT_SERVICE_USER",
		"SNOWFLAKE_ROLE":        "LFX_EVENT_SERVICE_USER",
		"SNOWFLAKE_WAREHOUSE":   "LFX_EVENT_SERVICE_WH",
		"SNOWFLAKE_PRIVATE_KEY": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
	}, key
}

func TestSnowflakeIsOffWhileUnset(t *testing.T) {
	cfg, err := loadFromEnv(getenv(nil))
	require.NoError(t, err)
	assert.False(t, cfg.Snowflake.Enabled())
}

func TestSnowflakeIsReadWithAllItsSettings(t *testing.T) {
	env, key := snowflakeEnv(t)
	cfg, err := loadFromEnv(getenv(env))
	require.NoError(t, err)
	assert.True(t, cfg.Snowflake.Enabled())
	assert.Equal(t, "JNMHVWD-XPB85243", cfg.Snowflake.Account)
	assert.Equal(t, "LFX_EVENT_SERVICE_USER", cfg.Snowflake.User)
	assert.Equal(t, "LFX_EVENT_SERVICE_USER", cfg.Snowflake.Role)
	assert.Equal(t, "LFX_EVENT_SERVICE_WH", cfg.Snowflake.Warehouse)
	assert.True(t, key.Equal(cfg.Snowflake.PrivateKey))

	env["SNOWFLAKE_PRIVATE_KEY"] = base64.StdEncoding.EncodeToString([]byte(env["SNOWFLAKE_PRIVATE_KEY"]))
	cfg, err = loadFromEnv(getenv(env))
	require.NoError(t, err, "as 1Password items often hold it, base64 encoded")
	assert.True(t, key.Equal(cfg.Snowflake.PrivateKey))
}

func TestSnowflakeSettingsMustAllBeSetOrNone(t *testing.T) {
	for _, name := range []string{"SNOWFLAKE_ACCOUNT", "SNOWFLAKE_USER", "SNOWFLAKE_ROLE", "SNOWFLAKE_WAREHOUSE",
		"SNOWFLAKE_PRIVATE_KEY"} {
		env, _ := snowflakeEnv(t)
		env[name] = "  "
		_, err := loadFromEnv(getenv(env))
		require.Error(t, err, name)
		assert.ErrorContains(t, err, name+": set all of", name)
	}
}

func TestASnowflakeSettingThatIsNotAnIdentifierIsRefused(t *testing.T) {
	for _, name := range []string{"SNOWFLAKE_ACCOUNT", "SNOWFLAKE_USER", "SNOWFLAKE_ROLE", "SNOWFLAKE_WAREHOUSE"} {
		env, _ := snowflakeEnv(t)
		env[name] = "a b"
		_, err := loadFromEnv(getenv(env))
		assert.ErrorContains(t, err, name+" must be a Snowflake identifier", name)
	}
}

func TestABadSnowflakeKeyIsRefusedWithoutQuotingIt(t *testing.T) {
	env, _ := snowflakeEnv(t)
	env["SNOWFLAKE_PRIVATE_KEY"] = "s3cr3t-not-a-key"
	_, err := loadFromEnv(getenv(env))
	require.ErrorContains(t, err, "SNOWFLAKE_PRIVATE_KEY:")
	assert.NotContains(t, err.Error(), "s3cr3t")
}

func TestTheSnowflakeKeyIsNeverLogged(t *testing.T) {
	env, _ := snowflakeEnv(t)
	cfg, err := loadFromEnv(getenv(env))
	require.NoError(t, err)
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("config", "snowflake", cfg.Snowflake)
	assert.Contains(t, buf.String(), `"private_key_set":true`)
	assert.Contains(t, buf.String(), `"account":"JNMHVWD-XPB85243"`)
	assert.Contains(t, buf.String(), `"enabled":true`)
	for _, part := range []string{"PRIVATE KEY", "MII", "\"N\"", "\"D\""} {
		assert.NotContains(t, buf.String(), part)
	}
}
