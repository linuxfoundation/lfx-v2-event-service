// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package log

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/baggage"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestRecordsTakeNeitherBaggageNorGoIntoSpans(t *testing.T) {
	var out bytes.Buffer
	logger := slog.New(NewHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug}))
	spans := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	member, err := baggage.NewMember("user_email", "canary@example.com")
	require.NoError(t, err)
	bag, err := baggage.New(member)
	require.NoError(t, err)
	ctx, span := tp.Tracer("test").Start(baggage.ContextWithBaggage(context.Background(), bag), "request")

	logger.ErrorContext(ctx, "registration failed", "registration_uid", "uid-1")
	span.End()

	assert.Contains(t, out.String(), span.SpanContext().TraceID().String(), "logs keep the trace ID")
	assert.NotContains(t, out.String(), "canary@example.com", "a caller's baggage is not logged")
	require.Len(t, spans.Ended(), 1)
	assert.Empty(t, spans.Ended()[0].Events(), "log records are not copied into spans")
}
