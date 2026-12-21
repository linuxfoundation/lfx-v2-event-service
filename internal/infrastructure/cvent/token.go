// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package cvent

import (
	"context"
	"sync"
	"time"
)

// Token is a Cvent OAuth2 access token.
type Token struct {
	Value     string
	ExpiresAt time.Time
	// Scope is the space-separated scopes Cvent granted, when its token
	// response says.
	Scope string
}

// TokenCache holds the current token. A cache shared by every replica (for
// example in NATS KV) waits on the agreed bucket contract (issue #2);
// MemoryTokenCache serves one process.
type TokenCache interface {
	// Get returns the cached token, or false when there is none.
	Get(ctx context.Context) (Token, bool, error)
	Put(ctx context.Context, token Token) error
	// Invalidate drops the token after Cvent rejected it, but only when it is
	// still the cached value, so a newer token fetched meanwhile survives.
	Invalidate(ctx context.Context, value string) error
}

// MemoryTokenCache is a TokenCache for one process.
type MemoryTokenCache struct {
	mu    sync.Mutex
	token Token
	ok    bool
}

var _ TokenCache = (*MemoryTokenCache)(nil)

// Get returns the cached token.
func (c *MemoryTokenCache) Get(_ context.Context) (Token, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.token, c.ok, nil
}

// Put stores the token.
func (c *MemoryTokenCache) Put(_ context.Context, token Token) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.token, c.ok = token, true
	return nil
}

// Invalidate drops the token if it is still the cached one.
func (c *MemoryTokenCache) Invalidate(_ context.Context, value string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ok && c.token.Value == value {
		c.token, c.ok = Token{}, false
	}
	return nil
}
