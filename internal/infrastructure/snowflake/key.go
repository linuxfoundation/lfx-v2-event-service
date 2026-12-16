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

// ParsePrivateKey reads an unencrypted RSA private key, PKCS #8 or PKCS #1:
// in PEM, as is, on one line with a literal \n for each line break, or base64
// encoded,
// as 1Password items often hold it; or the base64 DER of the key, a PEM key's
// body without its armour.
// Its errors never quote the key.
func ParsePrivateKey(s string) (*rsa.PrivateKey, error) {
	// A PEM key kept on one line, as some secret fields hold it, has its
	// line breaks written as \n.
	text := strings.ReplaceAll(strings.TrimSpace(s), `\n`, "\n")
	raw := []byte(text)
	if !strings.HasPrefix(text, "-----BEGIN") {
		// The decoder skips line breaks, so a wrapped value reads too.
		decoded, err := base64.StdEncoding.DecodeString(text)
		if err != nil {
			return nil, errors.New("not a PEM key, nor a base64 encoded one")
		}
		if !strings.HasPrefix(strings.TrimSpace(string(decoded)), "-----BEGIN") {
			// The body of a PEM key without its armour: the key itself.
			return parseDER(decoded)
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

// parseDER reads a key's DER bytes, PKCS #8 or PKCS #1.
func parseDER(der []byte) (*rsa.PrivateKey, error) {
	if key, err := x509.ParsePKCS8PrivateKey(der); err == nil {
		rsaKey, ok := key.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("not an RSA key")
		}
		return rsaKey, nil
	}
	if key, err := x509.ParsePKCS1PrivateKey(der); err == nil {
		return key, nil
	}
	return nil, errors.New("not a PEM key, nor a base64 encoded key")
}
