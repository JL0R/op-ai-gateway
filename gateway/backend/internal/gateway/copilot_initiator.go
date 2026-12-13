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

// The X-Initiator rule. A request is "agent" only when the client's last turn
// feeds tool results back and nothing in it was typed by a person: the turn may
// carry injected context beside the results (Claude Code's <system-reminder>
// blocks, Codex's <environment_context> messages), but any other user text --
// a prompt typed after an interrupt, say -- makes it "user". When in doubt the
// answer is "user": the header must never make a request look cheaper than it is.
//
// Both readings -- of a client body relayed by passthrough, and of the neutral
// request the translate path sends -- reduce the conversation to a sequence of
// turnKinds and share one decision, initiatorOf, so the two paths agree.

// turnKind is what one conversation item means for the X-Initiator rule.
type turnKind int

const (
	// turnSkip is an item that does not count: a system or developer message,
	// an empty or unparseable item.
	turnSkip turnKind = iota
	// turnAssistant is the assistant's side: a message, a tool call, reasoning.
	turnAssistant
	// turnTool is a tool result, alone or beside injected context only.
	turnTool
	// turnContext is a user message holding injected context only.
	turnContext
	// turnHuman is a user message holding anything a person may have written:
	// free text, an image, a file.
	turnHuman
)

// initiatorOf decides the X-Initiator of a conversation. It walks back from the
// end: a typed user message decides "user", a tool result "agent", and injected
// context is passed over. An assistant item AFTER the last user-side item (a
// prefill) is passed over too; one BEFORE it ends the turn, and a turn of
// injected context alone is "user".
func initiatorOf(kinds []turnKind) string {
	seenUserSide := false
	for i := len(kinds) - 1; i >= 0; i-- {
		switch kinds[i] {
		case turnTool:
			return copilotInitiatorAgent
		case turnHuman:
			return copilotInitiatorUser
		case turnContext:
			seenUserSide = true
		case turnAssistant:
			if seenUserSide {
				return copilotInitiatorUser
			}
		}
	}
	return copilotInitiatorUser
}

// userTurnKind classifies a user message from its text parts, how many tool
// results it holds, and whether it holds anything else a person may have added
// (an image, a file). Any such part, or any text that is not injected context,
// makes it turnHuman; tool results beside injected context only make it
// turnTool; injected context alone turnContext; nothing at all turnSkip.
func userTurnKind(texts []string, toolResults int, other bool) turnKind {
	if other {
		return turnHuman
	}
	for _, text := range texts {
		if !isInjectedContext(text) {
			return turnHuman
		}
	}
	switch {
	case toolResults > 0:
		return turnTool
	case len(texts) > 0:
		return turnContext
	default:
		return turnSkip
	}
}

// isInjectedContext reports whether text is context a client injects rather
// than words a person typed: one or more tag-wrapped blocks such as
// <system-reminder>...</system-reminder>, <environment_context>...</environment_context>
// or <turn_aborted>...</turn_aborted>, separated by whitespace only, with no
// text outside them. Each block must close with its own tag; blocks are not
// parsed further (an inner tag is part of the block's content).
func isInjectedContext(text string) bool {
	rest := strings.TrimSpace(text)
	if rest == "" {
		return false
	}
	for rest != "" {
		if !strings.HasPrefix(rest, "<") {
			return false
		}
		end := strings.IndexByte(rest, '>')
		if end < 0 {
			return false
		}
		name := rest[1:end]
		if i := strings.IndexAny(name, " \t\r\n"); i >= 0 {
			name = name[:i]
		}
		if !isTagName(name) {
			return false
		}
		closing := "</" + name + ">"
		at := strings.Index(rest[end+1:], closing)
		if at < 0 {
			return false
		}
		rest = strings.TrimSpace(rest[end+1+at+len(closing):])
	}
	return true
}

// isTagName reports whether s is a plausible tag name: a letter first, then
// letters, digits, '_' or '-'.
func isTagName(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		letter := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		if !letter && (i == 0 || (r < '0' || r > '9') && r != '_' && r != '-') {
			return false
		}
	}
	return true
}

// copilotInitiatorFromRequest is the X-Initiator of a neutral (translated)
// request. A tool-role message is a tool result (compat turns a Messages
// tool_result block, a Responses *_call_output item and a chat tool message
// into one); a user message is classified by userTurnKind.
func copilotInitiatorFromRequest(req inference.Request) string {
	kinds := make([]turnKind, 0, len(req.Messages))
	for _, msg := range req.Messages {
		kinds = append(kinds, neutralTurnKind(msg))
	}
	return initiatorOf(kinds)
}

func neutralTurnKind(msg inference.Message) turnKind {
	switch msg.Role {
	case inference.RoleTool:
		return turnTool
	case inference.RoleAssistant:
		return turnAssistant
	case inference.RoleUser:
		var texts []string
		toolResults, other := 0, false
		for _, part := range msg.Content {
			switch part.Type {
			case inference.ContentText:
				texts = append(texts, part.Text)
			case inference.ContentToolResult:
				toolResults++
			default:
				other = true
			}
		}
		return userTurnKind(texts, toolResults, other)
	default:
		return turnSkip
	}
}

// copilotInitiatorFromBody is the X-Initiator of a client body relayed by
// passthrough, read in the body's own dialect (fineFlavor) and decided by the
// same rule as copilotInitiatorFromRequest. A body that does not parse, or
// whose conversation is not the expected shape, is "user".
func copilotInitiatorFromBody(fineFlavor string, body []byte) string {
	var kinds []turnKind
	switch fineFlavor {
	case inference.APIFlavorAnthropicMessages:
		kinds = messagesBodyTurns(body)
	case inference.APIFlavorOpenAIResponses:
		kinds = responsesBodyTurns(body)
	default:
		// Passthrough relays only the two dialects above today (chat completions
		// is always translated); a chat-completions body is read in its own
		// dialect should one ever be relayed.
		kinds = chatBodyTurns(body)
	}
	return initiatorOf(kinds)
}

// messagesBodyTurns reads a Messages body: an assistant message is the
// assistant's side; a user message's text blocks (or string content), its
// tool_result blocks and its image/document blocks feed userTurnKind.
func messagesBodyTurns(body []byte) []turnKind {
	var req struct {
		Messages []json.RawMessage `json:"messages"`
	}
	if json.Unmarshal(body, &req) != nil {
		return nil
	}
	kinds := make([]turnKind, 0, len(req.Messages))
	for _, raw := range req.Messages {
		var msg struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(raw, &msg) != nil {
			kinds = append(kinds, turnSkip)
			continue
		}
		switch msg.Role {
		case "assistant":
			kinds = append(kinds, turnAssistant)
		case "user":
			texts, toolResults, other := messagesUserContent(msg.Content)
			kinds = append(kinds, userTurnKind(texts, toolResults, other))
		default:
			kinds = append(kinds, turnSkip)
		}
	}
	return kinds
}

func messagesUserContent(content json.RawMessage) (texts []string, toolResults int, other bool) {
	var s string
	if json.Unmarshal(content, &s) == nil {
		return []string{s}, 0, false
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &blocks) != nil {
		return nil, 0, true // unreadable: count it as a person's
	}
	for _, b := range blocks {
		switch b.Type {
		case "text":
			texts = append(texts, b.Text)
		case "tool_result":
			toolResults++
		case "image", "document":
			other = true
		}
	}
	return texts, toolResults, other
}

// responsesBodyTurns reads a Responses body: a *_call_output item is a tool
// result; a *_call or reasoning item, or an assistant message, the assistant's
// side; a user message (or a bare top-level text block) is classified by its
// text and input_image/input_file parts. A string input is a typed prompt.
func responsesBodyTurns(body []byte) []turnKind {
	var req struct {
		Input json.RawMessage `json:"input"`
	}
	if json.Unmarshal(body, &req) != nil {
		return nil
	}
	var input string
	if json.Unmarshal(req.Input, &input) == nil {
		return []turnKind{userTurnKind([]string{input}, 0, false)}
	}
	var items []json.RawMessage
	if json.Unmarshal(req.Input, &items) != nil {
		return nil
	}
	kinds := make([]turnKind, 0, len(items))
	for _, raw := range items {
		var item struct {
			Type    string          `json:"type"`
			Role    string          `json:"role"`
			Text    string          `json:"text"`
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(raw, &item) != nil {
			kinds = append(kinds, turnSkip)
			continue
		}
		switch {
		case strings.HasSuffix(item.Type, "_call_output"):
			kinds = append(kinds, turnTool)
		case strings.HasSuffix(item.Type, "_call"), item.Type == "reasoning", item.Role == "assistant":
			kinds = append(kinds, turnAssistant)
		case item.Type == "input_text", item.Type == "text", item.Type == "output_text":
			kinds = append(kinds, userTurnKind([]string{item.Text}, 0, false))
		case item.Role == "user":
			texts, other := responsesUserContent(item.Content)
			kinds = append(kinds, userTurnKind(texts, 0, other))
		default:
			kinds = append(kinds, turnSkip)
		}
	}
	return kinds
}

func responsesUserContent(content json.RawMessage) (texts []string, other bool) {
	var s string
	if json.Unmarshal(content, &s) == nil {
		return []string{s}, false
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &parts) != nil {
		return nil, true // unreadable: count it as a person's
	}
	for _, p := range parts {
		switch p.Type {
		case "input_text", "text", "output_text":
			texts = append(texts, p.Text)
		case "":
		default:
			other = true // input_image, input_file, input_audio, ...
		}
	}
	return texts, other
}

// chatBodyTurns reads a chat-completions body: a tool (or legacy function)
// message is a tool result, an assistant message the assistant's side, a user
// message is classified by its text and other content parts.
func chatBodyTurns(body []byte) []turnKind {
	var req struct {
		Messages []json.RawMessage `json:"messages"`
	}
	if json.Unmarshal(body, &req) != nil {
		return nil
	}
	kinds := make([]turnKind, 0, len(req.Messages))
	for _, raw := range req.Messages {
		var msg struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(raw, &msg) != nil {
			kinds = append(kinds, turnSkip)
			continue
		}
		switch msg.Role {
		case "tool", "function":
			kinds = append(kinds, turnTool)
		case "assistant":
			kinds = append(kinds, turnAssistant)
		case "user":
			texts, other := responsesUserContent(msg.Content)
			kinds = append(kinds, userTurnKind(texts, 0, other))
		default:
			kinds = append(kinds, turnSkip)
		}
	}
	return kinds
}

// newCopilotRequestID is a random (version 4) UUID, the X-Request-Id a Copilot
// dispatch carries (copilotAuthCtx mints one per dispatch context).
func newCopilotRequestID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never fails (Go 1.24+)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}
