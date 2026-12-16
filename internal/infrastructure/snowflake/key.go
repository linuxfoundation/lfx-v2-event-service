// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package snowflake

import (
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"strings"
)

// ParsePrivateKey reads an unencrypted RSA private key in PEM, PKCS #8 or
// PKCS #1, given as is or base64 encoded, as 1Password items often hold it.
// Its errors never quote the key.
func ParsePrivateKey(s string) (*rsa.PrivateKey, error) {
	raw := []byte(strings.TrimSpace(s))
	if !strings.HasPrefix(string(raw), "-----BEGIN") {
		// The decoder skips line breaks, so a wrapped value reads too.
		decoded, err := base64.StdEncoding.DecodeString(string(raw))
		if err != nil {
			return nil, errors.New("not a PEM key, nor a base64 encoded one")
		}
		raw = decoded
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, errors.New("not a PEM key")
	}
	switch block.Type {
	case "PRIVATE KEY":
		key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, errors.New("not a valid PKCS #8 key")
		}
		rsaKey, ok := key.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("not an RSA key")
		}
		return rsaKey, nil
	case "RSA PRIVATE KEY":
		key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
		if err != nil {
			return nil, errors.New("not a valid PKCS #1 key")
		}
		return key, nil
	case "ENCRYPTED PRIVATE KEY":
		return nil, errors.New("an encrypted key; give it unencrypted")
	}
	return nil, errors.New("not a private key")
}
