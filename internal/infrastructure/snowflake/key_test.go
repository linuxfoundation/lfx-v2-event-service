// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package snowflake

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func pemOf(typ string, der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}))
}

func TestAnRSAKeyIsReadInEachForm(t *testing.T) {
	key := testKey(t)
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	p8 := pemOf("PRIVATE KEY", pkcs8)
	p1 := pemOf("RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(key))
	for name, in := range map[string]string{
		"PKCS #8":                     p8,
		"PKCS #1":                     p1,
		"base64 encoded":              base64.StdEncoding.EncodeToString([]byte(p8)),
		"base64 encoded, wrapped":     wrap(base64.StdEncoding.EncodeToString([]byte(p8))),
		"with surrounding whitespace": "\n  " + p8 + "\n",
		"on one line, with \\n":       strings.ReplaceAll(p8, "\n", `\n`),
		"base64 DER, PKCS #8":         base64.StdEncoding.EncodeToString(pkcs8),
		"base64 DER, PKCS #1":         base64.StdEncoding.EncodeToString(x509.MarshalPKCS1PrivateKey(key)),
		"base64 DER, wrapped":         wrap(base64.StdEncoding.EncodeToString(pkcs8)),
	} {
		got, err := ParsePrivateKey(in)
		require.NoError(t, err, name)
		assert.True(t, key.Equal(got), name)
	}
}

func wrap(s string) string {
	var b strings.Builder
	for len(s) > 64 {
		b.WriteString(s[:64] + "\n")
		s = s[64:]
	}
	return b.String() + s
}

func TestAKeyThatIsNotAnUnencryptedRSAKeyIsRefusedWithoutQuotingIt(t *testing.T) {
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	ecDER, err := x509.MarshalPKCS8PrivateKey(ec)
	require.NoError(t, err)
	for name, in := range map[string]string{
		"not base64":     "not a key!",
		"base64 of junk": base64.StdEncoding.EncodeToString([]byte("junk")),
		"a bad PKCS #8":  pemOf("PRIVATE KEY", []byte("junk")),
		"a bad PKCS #1":  pemOf("RSA PRIVATE KEY", []byte("junk")),
		"an EC key":      pemOf("PRIVATE KEY", ecDER),
		"base64 EC DER":  base64.StdEncoding.EncodeToString(ecDER),
		"encrypted":      pemOf("ENCRYPTED PRIVATE KEY", []byte("junk")),
		"a public key":   pemOf("PUBLIC KEY", []byte("junk")),
	} {
		_, err := ParsePrivateKey(in)
		require.Error(t, err, name)
		assert.NotContains(t, err.Error(), "junk", name)
		assert.NotContains(t, err.Error(), "BEGIN", name)
	}
}
