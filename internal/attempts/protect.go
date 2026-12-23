// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package attempts

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
)

// keyLength is the length of the state key and of the keys derived from it.
const keyLength = 32

// errSealed means a protected value could not be opened: it was changed, or
// it was sealed with another key.
var errSealed = errors.New("protected value cannot be opened")

// protector keeps identity out of KV keys and values. Keys use a keyed hash,
// so they cannot be computed or reversed without the key; the principal and
// confirmation number are encrypted, bound to the record they belong to.
type protector struct {
	hashKey []byte
	aead    cipher.AEAD
}

func newProtector(key []byte) (*protector, error) {
	return newDomainProtector(key, "lfx-event-registrations")
}

func newDomainProtector(key []byte, domain string) (*protector, error) {
	if len(key) != keyLength {
		return nil, fmt.Errorf("registration state key must be %d bytes", keyLength)
	}
	// Separate keys for hashing and encryption, derived from the one secret.
	hashKey, err := hkdf.Key(sha256.New, key, nil, domain+"/hash/v1", keyLength)
	if err != nil {
		return nil, err
	}
	encKey, err := hkdf.Key(sha256.New, key, nil, domain+"/encrypt/v1", keyLength)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(encKey)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &protector{hashKey: hashKey, aead: aead}, nil
}

// hash returns a hex keyed hash of the parts. Each part is length-prefixed,
// so different splits of the same bytes never hash alike.
func (p *protector) hash(domain string, parts ...string) string {
	mac := hmac.New(sha256.New, p.hashKey)
	for _, part := range append([]string{domain}, parts...) {
		_, _ = fmt.Fprintf(mac, "%d:%s", len(part), part)
	}
	return hex.EncodeToString(mac.Sum(nil))
}

// seal encrypts plaintext for the record named by aad. An empty plaintext
// stays empty, so absent values remain distinguishable.
func (p *protector) seal(plaintext, aad string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	nonce := make([]byte, p.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := p.aead.Seal(nonce, nonce, []byte(plaintext), []byte(aad))
	return base64.RawStdEncoding.EncodeToString(sealed), nil
}

// open decrypts a value sealed for the record named by aad.
func (p *protector) open(sealed, aad string) (string, error) {
	if sealed == "" {
		return "", nil
	}
	raw, err := base64.RawStdEncoding.DecodeString(sealed)
	if err != nil || len(raw) < p.aead.NonceSize() {
		return "", errSealed
	}
	nonce, ciphertext := raw[:p.aead.NonceSize()], raw[p.aead.NonceSize():]
	plaintext, err := p.aead.Open(nil, nonce, ciphertext, []byte(aad))
	if err != nil {
		return "", errSealed
	}
	return string(plaintext), nil
}

// Sealer protects the values another store of this service keeps, with keys
// derived from the state key for that store's own domain, so a value sealed
// there cannot be opened as a registration's, or the other way round.
type Sealer struct{ p *protector }

// NewSealer derives a sealer for domain from the state key.
func NewSealer(key []byte, domain string) (*Sealer, error) {
	p, err := newDomainProtector(key, domain)
	if err != nil {
		return nil, err
	}
	return &Sealer{p: p}, nil
}

// Hash returns a hex keyed hash of the parts.
func (s *Sealer) Hash(parts ...string) string { return s.p.hash("sealer", parts...) }

// Seal encrypts plaintext for the record named by aad.
func (s *Sealer) Seal(plaintext, aad string) (string, error) { return s.p.seal(plaintext, aad) }

// Open decrypts a value sealed for the record named by aad.
func (s *Sealer) Open(sealed, aad string) (string, error) { return s.p.open(sealed, aad) }
