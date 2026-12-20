// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"context"
	"strings"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// startRecordedCall gives c a span from a private provider (never the OTel
// global, which a test cannot reset) and returns the recorder.
func startRecordedCall(c *toolCall) *tracetest.SpanRecorder {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	_, c.span = tp.Tracer("test").Start(context.Background(), spanName)
	return rec
}

func TestSpanAttributesAreTruncatedLikeTheRecord(t *testing.T) {
	e := newTestEnv(t, nil)
	c := &toolCall{
		principal: e.principals["tokA"],
		endpoint:  EndpointAggregate,
		slug:      strings.Repeat("s", 300),
		tool:      strings.Repeat("t", 5000),
		outcome:   OutcomeRefused,
		errorCode: codeUnknownTool,
		start:     e.g.now(),
	}
	rec := startRecordedCall(c)
	e.g.finishCall(context.Background(), c)

	spans := rec.Ended()
	if len(spans) != 1 || spans[0].Name() != spanName {
		t.Fatalf("ended spans %v; want one %s", spans, spanName)
	}
	attrs := map[string]string{}
	for _, kv := range spans[0].Attributes() {
		attrs[string(kv.Key)] = kv.Value.AsString()
	}
	row := e.calls.all()[0]
	if attrs["mcp.server_slug"] != row.ServerSlug || attrs["mcp.tool"] != row.Tool || attrs["mcp.outcome"] != OutcomeRefused {
		t.Fatalf("span slug %d bytes, tool %d bytes, outcome %q; want the record's slug (%d bytes), tool (%d bytes) and refused",
			len(attrs["mcp.server_slug"]), len(attrs["mcp.tool"]), attrs["mcp.outcome"], len(row.ServerSlug), len(row.Tool))
	}
	if len(row.ServerSlug) != maxRecordedNameBytes || len(row.Tool) != maxRecordedNameBytes {
		t.Fatalf("record slug %d / tool %d bytes; want %d each", len(row.ServerSlug), len(row.Tool), maxRecordedNameBytes)
	}
}

func TestUnclassifiedCallIsRecordedAsUpstreamError(t *testing.T) {
	e := newTestEnv(t, nil)
	c := &toolCall{principal: e.principals["tokA"], endpoint: EndpointChat, serverID: "srv_ws", slug: "ws", tool: "x", start: e.g.now()}
	e.g.finishCall(context.Background(), c)
	row := e.calls.all()[0]
	if row.Outcome != OutcomeUpstreamError || row.ErrorCode != codeUpstreamError {
		t.Fatalf("record %+v; want upstream_error for a call without an outcome", row)
	}
	if !strings.Contains(e.logs.String(), "without an outcome") {
		t.Fatalf("log %q; want the unclassified-call error", e.logs.String())
	}
}
