// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"op-ai-gateway/internal/acphub"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/routing"
)

// approveAgentToolCall is the /mcp core's approval hook (spec 5.1). The core calls it for
// a tools/call under a run token to a server whose approval is required, or for a call
// that saves into the file area under the files rules while a files write needs approval
// (mcpgw.SaveToApproval). A saving call (mcpgw.SavesFile) is asked under its own
// allow_always key, so allowing the tool's plain calls always never lets a save run
// unasked. It asks the session hub, which raises a gateway permission request in the session and waits for the
// answer. The request is bound to the run token's own session (the principal's
// AgentSessionID), never to anything the caller names. It fails closed: anything but an
// explicit allow ends the call.
func (s *Server) approveAgentToolCall(ctx context.Context, p mcpgw.Principal, srv routing.McpServer, tool string, args json.RawMessage) string {
	if s.AgentHub == nil {
		slog.ErrorContext(ctx, "mcp: no agent hub to ask for an approval", "session_id", p.Token.AgentSessionID)
		return mcpgw.ApprovalDenied
	}
	d, err := s.AgentHub.RequestGatewayPermission(ctx, p.Token.AgentSessionID, acphub.GatewayPermission{
		ServerSlug: srv.Slug, Tool: tool, Arguments: args, Saves: mcpgw.SavesFile(srv, args),
	})
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, acphub.ErrSessionEnded), errors.Is(err, acphub.ErrSessionNotFound):
		return mcpgw.ApprovalCanceled
	case err != nil:
		slog.ErrorContext(ctx, "mcp: asking for an approval failed", "session_id", p.Token.AgentSessionID, "error", err)
		return mcpgw.ApprovalDenied
	}
	switch d {
	case acphub.DecisionAllow:
		return ""
	case acphub.DecisionCanceled:
		return mcpgw.ApprovalCanceled
	case acphub.DecisionTimedOut:
		return mcpgw.ApprovalTimeout
	}
	return mcpgw.ApprovalDenied
}
