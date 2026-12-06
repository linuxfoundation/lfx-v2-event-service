// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package nats manages the service's NATS connection.
package nats

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/constants"
)

// drainTimeout bounds how long Close waits for in-flight messages.
const drainTimeout = 10 * time.Second

// Client wraps the NATS connection. KV buckets and streams are bound by the
// features that use them, once their contracts are agreed.
type Client struct {
	conn    *nats.Conn
	closing atomic.Bool
	// closed is closed once the connection reaches the CLOSED state.
	closed chan struct{}
	// lost is closed if the connection closes without Close being called,
	// i.e. reconnection gave up. The connection never recovers from that.
	lost chan struct{}
}

// NewClient connects to NATS.
func NewClient(ctx context.Context, cfg config.NATSConfig) (*Client, error) {
	if cfg.URL == "" {
		return nil, errors.New("NATS URL is required")
	}
	c := &Client{closed: make(chan struct{}), lost: make(chan struct{})}
	var once sync.Once
	conn, err := nats.Connect(cfg.URL,
		nats.Name(constants.ServiceName),
		nats.Timeout(cfg.Timeout),
		nats.MaxReconnects(cfg.MaxReconnect),
		nats.ReconnectWait(cfg.ReconnectWait),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) {
			slog.WarnContext(ctx, "NATS disconnected", "error", err)
		}),
		nats.ReconnectHandler(func(_ *nats.Conn) {
			slog.InfoContext(ctx, "NATS reconnected")
		}),
		nats.ClosedHandler(func(_ *nats.Conn) {
			once.Do(func() {
				if !c.closing.Load() {
					slog.ErrorContext(ctx, "NATS connection closed permanently")
					close(c.lost)
				}
				close(c.closed)
			})
		}),
	)
	if err != nil {
		return nil, err
	}
	c.conn = conn
	slog.InfoContext(ctx, "connected to NATS")
	return c, nil
}

// Conn returns the underlying connection.
func (c *Client) Conn() *nats.Conn {
	return c.conn
}

// Ready reports whether the connection is established and not draining.
func (c *Client) Ready() bool {
	return c != nil && c.conn != nil && c.conn.IsConnected() && !c.conn.IsDraining()
}

// Lost is closed if the connection closes permanently without Close being
// called. The service cannot recover from that and should exit.
func (c *Client) Lost() <-chan struct{} {
	return c.lost
}

// Close drains the connection and waits, up to a timeout, for in-flight
// messages to be delivered. If the connection is down, there is nothing to
// drain and it is closed directly.
func (c *Client) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	c.closing.Store(true)
	if c.conn.IsClosed() {
		return nil
	}
	err := c.conn.Drain()
	if errors.Is(err, nats.ErrConnectionReconnecting) || errors.Is(err, nats.ErrConnectionClosed) {
		c.conn.Close()
		return nil
	}
	if err != nil {
		return err
	}
	select {
	case <-c.closed:
		return nil
	case <-time.After(drainTimeout):
		c.conn.Close()
		return errors.New("timed out draining the NATS connection")
	}
}
