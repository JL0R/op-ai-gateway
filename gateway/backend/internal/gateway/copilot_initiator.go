// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/routing"
	"strings"
)

// The two X-Initiator values a GitHub Copilot request carries. "agent" marks a
// request that continues an agent loop (the client feeds tool results back),
// "user" one a person started. REVERSE-ENGINEERED / VERIFY-LIVE.
const (
	copilotInitiatorUser  = "user"
	copilotInitiatorAgent = "agent"
)

type copilotInitiatorKey struct{}

// withCopilotInitiator returns ctx carrying the request's X-Initiator value, read
// by subscriptionAuthCtx when it builds a Copilot target's headers.
func withCopilotInitiator(ctx context.Context, v string) context.Context {
	return context.WithValue(ctx, copilotInitiatorKey{}, v)
}

// copilotInitiatorFromContext is the X-Initiator ctx carries: "agent" only when
// withCopilotInitiator put exactly that there, "user" otherwise.
func copilotInitiatorFromContext(ctx context.Context) string {
	if v, _ := ctx.Value(copilotInitiatorKey{}).(string); v == copilotInitiatorAgent {
		return copilotInitiatorAgent
	}
	return copilotInitiatorUser
}

// copilotInitiatorCtx is ctx with the X-Initiator of the neutral request req when
// target is a GitHub Copilot target, and ctx unchanged for every other target
// (so no other dispatch pays for the walk). The translate paths call it right
// before upstreamAuthCtx.
func copilotInitiatorCtx(ctx context.Context, target routing.Target, req inference.Request) context.Context {
	if target.Vendor != routing.VendorGitHubCopilot {
		return ctx
	}
	return withCopilotInitiator(ctx, copilotInitiatorFromRequest(req))
}

// copilotInitiatorFromRequest is the X-Initiator of a neutral (translated)
// request: "agent" iff the client's last turn feeds tool results back, else
// "user". The inbound dialect (req.APIFlavor) decides what the last turn is:
//
//   - Messages and Responses: everything after the last assistant message. A
//     Messages user turn holding tool_result blocks next to injected context
//     (<system-reminder>) parses into tool messages followed by a user message,
//     and Codex appends context messages after its function_call_output items;
//     both stay one turn, so a tool message anywhere after the last assistant
//     message makes it "agent".
//   - Chat Completions: the last user or tool message, whichever comes last.
//
// Declared tools alone never make a request "agent".
func copilotInitiatorFromRequest(req inference.Request) string {
	chat := req.APIFlavor != inference.APIFlavorAnthropicMessages && req.APIFlavor != inference.APIFlavorOpenAIResponses
	for i := len(req.Messages) - 1; i >= 0; i-- {
		msg := req.Messages[i]
		switch {
		case neutralToolResult(msg):
			return copilotInitiatorAgent
		case msg.Role == inference.RoleAssistant && !chat:
			return copilotInitiatorUser
		case msg.Role == inference.RoleUser && chat:
			return copilotInitiatorUser
		}
	}
	return copilotInitiatorUser
}

// neutralToolResult reports whether msg is a tool result: a tool-role message or
// one holding a tool_result part.
func neutralToolResult(msg inference.Message) bool {
	if msg.Role == inference.RoleTool {
		return true
	}
	for _, part := range msg.Content {
		if part.Type == inference.ContentToolResult {
			return true
		}
	}
	return false
}

// copilotInitiatorFromBody is the X-Initiator of a client body relayed by
// passthrough, read in the body's own dialect (fineFlavor) under the same rule
// copilotInitiatorFromRequest applies to a neutral request:
//
//   - Messages: "agent" iff the last user message has a tool_result block.
//   - Responses: "agent" iff a *_call_output item (function_call_output,
//     custom_tool_call_output, ...) follows the last assistant-side item (an
//     assistant message, a *_call or a reasoning item); user and system context
//     messages between it and the end do not count.
//   - Chat Completions: "agent" iff a tool message follows the last user message.
//
// A body that does not parse, or whose conversation is not the expected shape,
// is "user".
func copilotInitiatorFromBody(fineFlavor string, body []byte) string {
	switch fineFlavor {
	case inference.APIFlavorAnthropicMessages:
		return messagesBodyInitiator(body)
	case inference.APIFlavorOpenAIResponses:
		return responsesBodyInitiator(body)
	default:
		return chatBodyInitiator(body)
	}
}

func messagesBodyInitiator(body []byte) string {
	var req struct {
		Messages []json.RawMessage `json:"messages"`
	}
	if json.Unmarshal(body, &req) != nil {
		return copilotInitiatorUser
	}
	for i := len(req.Messages) - 1; i >= 0; i-- {
		var msg struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(req.Messages[i], &msg) != nil || msg.Role != "user" {
			continue
		}
		var blocks []struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(msg.Content, &blocks) != nil {
			return copilotInitiatorUser // a string content: plain text
		}
		for _, b := range blocks {
			if b.Type == "tool_result" {
				return copilotInitiatorAgent
			}
		}
		return copilotInitiatorUser
	}
	return copilotInitiatorUser
}

func responsesBodyInitiator(body []byte) string {
	var req struct {
		Input json.RawMessage `json:"input"`
	}
	if json.Unmarshal(body, &req) != nil {
		return copilotInitiatorUser
	}
	var items []json.RawMessage
	if json.Unmarshal(req.Input, &items) != nil {
		return copilotInitiatorUser // a string input, or none
	}
	for i := len(items) - 1; i >= 0; i-- {
		var item struct {
			Type string `json:"type"`
			Role string `json:"role"`
		}
		if json.Unmarshal(items[i], &item) != nil {
			continue
		}
		switch {
		case strings.HasSuffix(item.Type, "_call_output"):
			return copilotInitiatorAgent
		case strings.HasSuffix(item.Type, "_call"), item.Type == "reasoning", item.Role == "assistant":
			return copilotInitiatorUser
		}
	}
	return copilotInitiatorUser
}

func chatBodyInitiator(body []byte) string {
	var req struct {
		Messages []json.RawMessage `json:"messages"`
	}
	if json.Unmarshal(body, &req) != nil {
		return copilotInitiatorUser
	}
	for i := len(req.Messages) - 1; i >= 0; i-- {
		var msg struct {
			Role string `json:"role"`
		}
		if json.Unmarshal(req.Messages[i], &msg) != nil {
			continue
		}
		switch msg.Role {
		case "tool", "function":
			return copilotInitiatorAgent
		case "user":
			return copilotInitiatorUser
		}
	}
	return copilotInitiatorUser
}

// newCopilotRequestID is a random (version 4) UUID, the per-request X-Request-Id
// a Copilot request carries.
func newCopilotRequestID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never fails (Go 1.24+)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}
