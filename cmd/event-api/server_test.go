// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
)

// A response that cannot be written to a client that went away is logged by
// kind: the write error's text names the client's address and port.
func TestResponseFailuresAreLoggedWithoutTheirText(t *testing.T) {
	gone := &net.OpError{Op: "write", Net: "tcp",
		Source: &net.TCPAddr{IP: net.ParseIP("10.0.0.5"), Port: 8080},
		Addr:   &net.TCPAddr{IP: net.ParseIP("203.0.113.77"), Port: 51234}, Err: syscall.EPIPE}
	for err, want := range map[error]string{
		gone: failureClientGone,
		fmt.Errorf("encode: %w", syscall.ECONNRESET): failureClientGone,
		context.Canceled: failureCanceled,
		errors.New("json: unsupported value for 203.0.113.77"): failureEncoding,
	} {
		var logs bytes.Buffer
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))

		errorHandler()(context.Background(), nil, err)

		slog.SetDefault(previous)
		assert.Contains(t, logs.String(), `"failure":"`+want+`"`, "%v", err)
		assert.NotContains(t, logs.String(), "203.0.113.77", "%v", err)
		assert.NotContains(t, logs.String(), "51234", "%v", err)
	}
}
