// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package nats manages the service's NATS connection.
package nats

import (
	"context"
	"errors"
	"log/slog"

	"github.com/nats-io/nats.go"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/constants"
)

// Client wraps the NATS connection. KV buckets and streams are bound by the
// features that use them, once their contracts are agreed.
type Client struct {
	conn *nats.Conn
}

// NewClient connects to NATS.
func NewClient(ctx context.Context, cfg config.NATSConfig) (*Client, error) {
	if cfg.URL == "" {
		return nil, errors.New("NATS URL is required")
	}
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
			slog.InfoContext(ctx, "NATS connection closed")
		}),
	)
	if err != nil {
		return nil, err
	}
	slog.InfoContext(ctx, "connected to NATS")
	return &Client{conn: conn}, nil
}

// Conn returns the underlying connection.
func (c *Client) Conn() *nats.Conn {
	return c.conn
}

// Ready reports whether the connection is established and not draining.
func (c *Client) Ready() bool {
	return c != nil && c.conn != nil && c.conn.IsConnected() && !c.conn.IsDraining()
}

// Close drains the connection so in-flight messages are delivered. If the
// connection is down, there is nothing to drain and it is closed directly.
func (c *Client) Close() error {
	if c == nil || c.conn == nil || c.conn.IsClosed() {
		return nil
	}
	err := c.conn.Drain()
	if errors.Is(err, nats.ErrConnectionReconnecting) || errors.Is(err, nats.ErrConnectionClosed) {
		c.conn.Close()
		return nil
	}
	return err
}
