// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"op-ai-gateway/internal/routing"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// callTracer is fetched once: otel.Tracer takes the global provider's lookup
// lock on every call, and the global delegates to the provider set later.
var callTracer = otel.Tracer("op-ai-gateway")

// spanName is the OTel span of one tools/call.
const spanName = "mcp.tools/call"

// maxClientInfoBytes caps the stored client name and version.
const maxClientInfoBytes = 64

// maxRecordedNameBytes caps a refused call's slug and tool, which come from
// the caller unchecked.
const maxRecordedNameBytes = 128

// toolCall is one tools/call in flight: who, where, and how it ended. It never
// holds arguments or results.
type toolCall struct {
	principal     Principal
	endpoint      string
	serverID      string
	slug          string
	tool          string
	clientName    string
	clientVersion string
	start         time.Time
	outcome       string
	errorCode     string
	span          trace.Span
}

// beginCall starts the call's span (a child of ctx's span, or of parent's when
// ctx carries none, as an SDK handler context may not).
func (g *Gateway) beginCall(ctx, parent context.Context, c *toolCall) context.Context {
	if !trace.SpanContextFromContext(ctx).IsValid() && parent != nil {
		if sc := trace.SpanContextFromContext(parent); sc.IsValid() {
			ctx = trace.ContextWithSpanContext(ctx, sc)
		}
	}
	c.start = g.now()
	ctx, c.span = callTracer.Start(ctx, spanName)
	return ctx
}

// finishCall ends the span, writes the structured log line and stores the
// call record. A store failure is logged and never fails the call.
func (g *Gateway) finishCall(ctx context.Context, c *toolCall) {
	duration := g.now().Sub(c.start)
	if duration < 0 {
		duration = 0
	}
	if c.outcome == "" {
		// No path leaves a call unclassified today; should one appear, the
		// call counts as a failed implementation rather than an empty outcome.
		g.logger().ErrorContext(ctx, "mcp: tool call ended without an outcome", "server_id", c.serverID)
		c.outcome, c.errorCode = OutcomeUpstreamError, codeUpstreamError
	}
	slug := truncateUTF8(c.slug, maxRecordedNameBytes)
	tool := truncateUTF8(c.tool, maxRecordedNameBytes)
	if c.span != nil {
		c.span.SetAttributes(
			attribute.String("mcp.server_slug", slug),
			attribute.String("mcp.tool", tool),
			attribute.String("mcp.outcome", c.outcome),
		)
		c.span.End()
	}
	row := routing.McpToolCall{
		ID:            newCallID(),
		At:            c.start.UTC(),
		ServerID:      c.serverID,
		ServerSlug:    slug,
		Tool:          tool,
		TokenID:       c.principal.Token.ID,
		ProjectID:     c.principal.Token.ProjectID,
		Endpoint:      c.endpoint,
		DurationMs:    duration.Milliseconds(),
		Outcome:       c.outcome,
		ErrorCode:     c.errorCode,
		ClientName:    truncateUTF8(c.clientName, maxClientInfoBytes),
		ClientVersion: truncateUTF8(c.clientVersion, maxClientInfoBytes),
		OAuthClientID: c.principal.OAuthClientID,
		// A run token acts as its parent; the session id attributes the call.
		AgentSessionID: c.principal.Token.AgentSessionID,
	}
	if c.principal.Token.IsService() {
		row.ServiceID = c.principal.Token.ServiceID
	} else {
		row.UserID = c.principal.Token.UserID
	}
	g.logger().InfoContext(ctx, "mcp tool call",
		"principal", c.principal,
		"endpoint", row.Endpoint,
		"server_id", row.ServerID,
		"server_slug", row.ServerSlug,
		"tool", row.Tool,
		"outcome", row.Outcome,
		"error_code", row.ErrorCode,
		"duration_ms", row.DurationMs,
		"client_name", row.ClientName,
	)
	if err := g.o.Calls.InsertMcpToolCall(context.WithoutCancel(ctx), row); err != nil {
		g.logger().WarnContext(ctx, "mcp: storing the call record failed", "error", err, "server_id", row.ServerID, "tool", row.Tool)
	}
}

// newCallID is a random call record id.
func newCallID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return "mcpc_" + hex.EncodeToString(b[:])
}

// truncateUTF8 cuts s to at most limit bytes without splitting a character.
func truncateUTF8(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
