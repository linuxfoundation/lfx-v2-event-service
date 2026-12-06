// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package nats

import (
	"context"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
)

func runServer(t *testing.T) *server.Server {
	t.Helper()
	srv, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true})
	require.NoError(t, err)
	go srv.Start()
	require.True(t, srv.ReadyForConnections(5*time.Second), "NATS test server did not start")
	t.Cleanup(srv.Shutdown)
	return srv
}

func testConfig(url string, maxReconnect int) config.NATSConfig {
	return config.NATSConfig{URL: url, Timeout: time.Second, MaxReconnect: maxReconnect, ReconnectWait: 10 * time.Millisecond}
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func TestReadinessFollowsTheConnection(t *testing.T) {
	srv := runServer(t)
	client, err := NewClient(context.Background(), testConfig(srv.ClientURL(), -1))
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	assert.True(t, client.Ready())

	srv.Shutdown()
	assert.Eventually(t, func() bool { return !client.Ready() }, 5*time.Second, 10*time.Millisecond,
		"readiness must fail once NATS is gone")
	assert.False(t, isClosed(client.Lost()), "an unlimited reconnect policy keeps trying")
}

func TestLostWhenReconnectionGivesUp(t *testing.T) {
	srv := runServer(t)
	client, err := NewClient(context.Background(), testConfig(srv.ClientURL(), 0))
	require.NoError(t, err)

	srv.Shutdown()
	select {
	case <-client.Lost():
	case <-time.After(5 * time.Second):
		t.Fatal("Lost was not signalled after reconnection gave up")
	}
	assert.NoError(t, client.Close())
}

func TestCloseWaitsForDrainAndIsNotLost(t *testing.T) {
	srv := runServer(t)
	client, err := NewClient(context.Background(), testConfig(srv.ClientURL(), -1))
	require.NoError(t, err)

	require.NoError(t, client.Close())
	assert.True(t, client.Conn().IsClosed(), "Close returns once the drain has finished")
	assert.False(t, isClosed(client.Lost()), "closing on purpose is not a lost connection")
}

func TestCloseWhileReconnecting(t *testing.T) {
	srv := runServer(t)
	client, err := NewClient(context.Background(), testConfig(srv.ClientURL(), -1))
	require.NoError(t, err)

	srv.Shutdown()
	assert.Eventually(t, func() bool { return !client.Ready() }, 5*time.Second, 10*time.Millisecond)
	assert.NoError(t, client.Close())
	assert.True(t, client.Conn().IsClosed())
}

func TestNewClientFailsWithoutServer(t *testing.T) {
	_, err := NewClient(context.Background(), testConfig("nats://127.0.0.1:1", 0))
	assert.Error(t, err)
}

func TestNilClientIsNotReady(t *testing.T) {
	var client *Client
	assert.False(t, client.Ready())
	assert.NoError(t, client.Close())
}
