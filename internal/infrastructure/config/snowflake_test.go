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
	"strings"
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
		cfg, err := loadFromEnv(getenv(env))
		require.NoError(t, err, "the map is optional: a bad setting turns it off, never stops the service")
		assert.False(t, cfg.Snowflake.Enabled(), name)
		assert.ErrorContains(t, cfg.SnowflakeProblem, name+": set all of", name)
	}
}

func TestASnowflakeSettingThatIsNotAnIdentifierIsRefused(t *testing.T) {
	for _, name := range []string{"SNOWFLAKE_ACCOUNT", "SNOWFLAKE_USER", "SNOWFLAKE_ROLE", "SNOWFLAKE_WAREHOUSE"} {
		env, _ := snowflakeEnv(t)
		env[name] = "a b"
		cfg, err := loadFromEnv(getenv(env))
		require.NoError(t, err, name)
		assert.False(t, cfg.Snowflake.Enabled(), name)
		assert.ErrorContains(t, cfg.SnowflakeProblem, name+" must be a Snowflake identifier", name)
	}
}

func TestABadSnowflakeKeyIsRefusedWithoutQuotingIt(t *testing.T) {
	env, _ := snowflakeEnv(t)
	env["SNOWFLAKE_PRIVATE_KEY"] = "s3cr3t-not-a-key"
	cfg, err := loadFromEnv(getenv(env))
	require.NoError(t, err)
	assert.False(t, cfg.Snowflake.Enabled())
	require.ErrorContains(t, cfg.SnowflakeProblem, "SNOWFLAKE_PRIVATE_KEY:")
	assert.NotContains(t, cfg.SnowflakeProblem.Error(), "s3cr3t")
}

func TestValidSnowflakeSettingsHaveNoProblem(t *testing.T) {
	env, _ := snowflakeEnv(t)
	cfg, err := loadFromEnv(getenv(env))
	require.NoError(t, err)
	assert.NoError(t, cfg.SnowflakeProblem)
	cfg, err = loadFromEnv(getenv(nil))
	require.NoError(t, err)
	assert.NoError(t, cfg.SnowflakeProblem, "unset is not a problem")
}

func TestTheSnowflakeAccountMayBeGivenAsItsURLOrHost(t *testing.T) {
	for _, account := range []string{
		"JNMHVWD-XPB85243", "https://JNMHVWD-XPB85243.snowflakecomputing.com/",
		"jnmhvwd-xpb85243.SnowflakeComputing.com", "http://JNMHVWD-XPB85243.snowflakecomputing.com",
	} {
		env, _ := snowflakeEnv(t)
		env["SNOWFLAKE_ACCOUNT"] = account
		cfg, err := loadFromEnv(getenv(env))
		require.NoError(t, err, account)
		require.NoError(t, cfg.SnowflakeProblem, account)
		assert.Equal(t, "JNMHVWD-XPB85243", strings.ToUpper(cfg.Snowflake.Account), account)
	}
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
