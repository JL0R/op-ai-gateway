// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The chat document stores tool calling as two additions to the message list
// (spec 17.2, docs/architecture chapter "chat tool calling"):
//
//   - an assistant message may carry `tool_calls` (id, server_slug, tool,
//     arguments) and `pending_approval` (call ids still waiting for the user);
//   - a message with role "tool" holds one call's result: `tool_call_id`,
//     `content` (an array of parts) and `outcome`.
//
// A document without tool calls carries none of these keys and is written byte
// for byte as before.

const (
	// ToolResultLiveMaxChars caps one result in the live round, where the model
	// gets it straight from the executor.
	ToolResultLiveMaxChars = 100_000
	// ToolResultStoredMaxChars caps one result as stored in the chat document.
	ToolResultStoredMaxChars = 20_000
	// ToolResultCompactedChars is what an old stored result shrinks to when the
	// document nears its size cap.
	ToolResultCompactedChars = 2_000
	// ToolResultCompactAt is the share of MaxChatContentBytes above which the
	// oldest stored results are compacted.
	ToolResultCompactAt = 0.8

	// toolImageOmittedNote replaces an image part for a model without image input.
	toolImageOmittedNote = "[image omitted: model has no image input]"
	// toolBinaryResourceNote stands in for an embedded resource that is not text.
	toolBinaryResourceNote = "[binary resource omitted]"
)

// ChatAPIToolCall is one OpenAI-shaped tool call of an assistant message.
type ChatAPIToolCall struct {
	ID       string              `json:"id"`
	Type     string              `json:"type"` // "function"
	Function ChatAPIToolFunction `json:"function"`
}

// ChatAPIToolFunction names the called tool (the aggregate form
// "<server_slug>_<tool>") and carries its arguments as a JSON string.
type ChatAPIToolFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// StoredToolCall is a tool call as stored in the chat document.
type StoredToolCall struct {
	ID         string          `json:"id"`
	ServerSlug string          `json:"server_slug"`
	Tool       string          `json:"tool"`
	Arguments  json.RawMessage `json:"arguments"`
}

// StoredToolResult is a tool result as stored in the chat document. Content is
// an array of parts (text, image_url, or the MCP shapes image and resource,
// which storing normalizes); Outcome is the call record's outcome word.
type StoredToolResult struct {
	ToolCallID string          `json:"tool_call_id"`
	Content    json.RawMessage `json:"content"`
	Outcome    string          `json:"outcome"`
}

// toolFunctionName is the aggregate-endpoint name of a tool, "<slug>_<tool>".
// It mirrors mcpgw.PrefixName, which portal may not import (internal/archtest).
func toolFunctionName(slug, tool string) string { return slug + "_" + tool }

var truncMarkerPattern = regexp.MustCompile(`\n\[truncated: (\d+) characters omitted\]$`)

func truncMarker(omitted int) string {
	return fmt.Sprintf("\n[truncated: %d characters omitted]", omitted)
}

// CutToolText cuts s to limit characters and marks the cut with the number of
// characters omitted. Text that already ends in a cut marker keeps counting:
// cutting it again adds to the earlier count, and text that fits is returned as
// it is, so cutting is idempotent.
func CutToolText(s string, limit int) string {
	body, earlier := s, 0
	if m := truncMarkerPattern.FindStringSubmatchIndex(s); m != nil {
		if n, err := strconv.Atoi(s[m[2]:m[3]]); err == nil {
			body, earlier = s[:m[0]], n
		}
	}
	n := utf8.RuneCountInString(body)
	if n <= limit {
		return s
	}
	runes := []rune(body)
	return string(runes[:limit]) + truncMarker(earlier+n-limit)
}

// toolPart is the decoded form of one result part, enough to normalize it.
type toolPart struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	Data     string `json:"data"`
	MimeType string `json:"mimeType"`
	ImageURL *struct {
		URL string `json:"url"`
	} `json:"image_url"`
	Resource *struct {
		Text *string `json:"text"`
	} `json:"resource"`
}

func textPartJSON(text string) json.RawMessage {
	b, _ := json.Marshal(map[string]string{"type": "text", "text": text})
	return b
}

func imagePartJSON(url string) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"type": "image_url", "image_url": map[string]string{"url": url}})
	return b
}

// normalizedToolParts reads a result's content into text and image_url parts:
// a plain string is one text part, an MCP image part {data,mimeType} becomes an
// image_url part with a data url, a textual embedded resource becomes a text
// part and a binary one a note. Parts of any other shape are kept as they are.
func normalizedToolParts(content json.RawMessage) []json.RawMessage {
	var s string
	if json.Unmarshal(content, &s) == nil {
		return []json.RawMessage{textPartJSON(s)}
	}
	raw, ok := parseJSONArray(content)
	if !ok {
		return nil
	}
	out := make([]json.RawMessage, 0, len(raw))
	for _, p := range raw {
		var part toolPart
		if json.Unmarshal(p, &part) != nil {
			out = append(out, p)
			continue
		}
		switch {
		case part.Type == "image" && part.Data != "":
			out = append(out, imagePartJSON("data:"+part.MimeType+";base64,"+part.Data))
		case part.Type == "resource" && part.Resource != nil:
			if part.Resource.Text != nil {
				out = append(out, textPartJSON(*part.Resource.Text))
			} else {
				out = append(out, textPartJSON(toolBinaryResourceNote))
			}
		default:
			out = append(out, p)
		}
	}
	return out
}

// cutTextParts cuts the text parts of parts to limit characters in total, in
// order. It reports whether anything changed.
func cutTextParts(parts []json.RawMessage, limit int) bool {
	remaining, changed := limit, false
	for i, p := range parts {
		var part toolPart
		if json.Unmarshal(p, &part) != nil || part.Type != "text" {
			continue
		}
		cut := CutToolText(part.Text, remaining)
		remaining -= min(remaining, utf8.RuneCountInString(part.Text))
		if cut != part.Text {
			parts[i], changed = textPartJSON(cut), true
		}
	}
	return changed
}

// storedToolContent is a result's content as it is written to the chat
// document: normalized parts, the text cut to ToolResultStoredMaxChars. Image
// parts still carry their data urls here; the blob extraction at commit moves
// them into chat_blobs.
func storedToolContent(content json.RawMessage) json.RawMessage {
	parts := normalizedToolParts(content)
	if parts == nil {
		parts = []json.RawMessage{}
	}
	cutTextParts(parts, ToolResultStoredMaxChars)
	b, _ := json.Marshal(parts)
	return b
}

// ToolResultForModel is a stored result's content as the model receives it:
// text as text, images as image_url parts when the model takes images (else the
// note "[image omitted: model has no image input]"), textual embedded
// resources as text. The text is capped at ToolResultLiveMaxChars. The result
// is a JSON string when nothing but text remains, otherwise a parts array.
func ToolResultForModel(res StoredToolResult, modelHasVision bool) json.RawMessage {
	parts := normalizedToolParts(res.Content)
	hasImage := false
	for i, p := range parts {
		var part toolPart
		if json.Unmarshal(p, &part) != nil || part.Type != "image_url" {
			continue
		}
		if modelHasVision {
			hasImage = true
		} else {
			parts[i] = textPartJSON(toolImageOmittedNote)
		}
	}
	cutTextParts(parts, ToolResultLiveMaxChars)
	if hasImage {
		b, _ := json.Marshal(parts)
		return b
	}
	var texts []string
	for _, p := range parts {
		var part toolPart
		if json.Unmarshal(p, &part) == nil && part.Type == "text" {
			texts = append(texts, part.Text)
		}
	}
	return json.RawMessage(mustJSONString(strings.Join(texts, "\n")))
}

// compactOldToolResults cuts the stored tool results of messages, oldest first,
// down to ToolResultCompactedChars each, until the messages fit in budget bytes.
// Messages are returned as they came when they already fit; otherwise a copy is
// returned and the input is not modified.
func compactOldToolResults(messages []json.RawMessage, budget int) []json.RawMessage {
	size := 0
	for _, m := range messages {
		size += len(m) + 1
	}
	if size <= budget {
		return messages
	}
	out, copied := messages, false
	for i, m := range messages {
		if size <= budget {
			break
		}
		cut, ok := compactToolMessage(m)
		if !ok {
			continue
		}
		if !copied {
			out, copied = append([]json.RawMessage(nil), messages...), true
		}
		size += len(cut) - len(m)
		out[i] = cut
	}
	return out
}

// compactToolMessage cuts one tool message's text to ToolResultCompactedChars.
// ok is false for any other message and for one that is already small.
func compactToolMessage(raw json.RawMessage) (json.RawMessage, bool) {
	msg, isObj := parseJSONObject(raw)
	if !isObj {
		return raw, false
	}
	isTool := false
	for _, f := range msg {
		var role string
		if f.key == "role" && json.Unmarshal(f.val, &role) == nil && role == "tool" {
			isTool = true
		}
	}
	if !isTool {
		return raw, false
	}
	for i := range msg {
		if msg[i].key != "content" {
			continue
		}
		parts, ok := parseJSONArray(msg[i].val)
		if !ok || !cutTextParts(parts, ToolResultCompactedChars) {
			return raw, false
		}
		val, err := json.Marshal(parts)
		if err != nil {
			return raw, false
		}
		msg[i].val = val
		out, err := msg.marshal()
		return out, err == nil
	}
	return raw, false
}

// storedToolCalls renders a turn's calls for the document, with an empty
// arguments value written as {} (a zero-length RawMessage cannot be marshalled).
func storedToolCalls(calls []StoredToolCall) []StoredToolCall {
	out := make([]StoredToolCall, len(calls))
	for i, c := range calls {
		if len(c.Arguments) == 0 {
			c.Arguments = json.RawMessage("{}")
		}
		out[i] = c
	}
	return out
}

// buildToolMessages renders one {role:"tool"} message per result, in order.
func buildToolMessages(results []StoredToolResult) ([]json.RawMessage, error) {
	out := make([]json.RawMessage, 0, len(results))
	for _, r := range results {
		raw, err := json.Marshal(map[string]any{
			"id":           "msg_tool_" + r.ToolCallID,
			"role":         "tool",
			"tool_call_id": r.ToolCallID,
			"content":      storedToolContent(r.Content),
			"outcome":      r.Outcome,
		})
		if err != nil {
			return nil, err
		}
		out = append(out, raw)
	}
	return out, nil
}

// replayToolCalls turns the stored calls of an assistant message into the
// OpenAI shape, keeping only calls that have a stored result: a call the run
// never answered (interrupted) would make the upstream refuse the request.
func replayToolCalls(calls []StoredToolCall, answered map[string]bool) []ChatAPIToolCall {
	var out []ChatAPIToolCall
	for _, c := range calls {
		if !answered[c.ID] {
			continue
		}
		args := string(c.Arguments)
		if strings.TrimSpace(args) == "" {
			args = "{}"
		}
		out = append(out, ChatAPIToolCall{
			ID:       c.ID,
			Type:     "function",
			Function: ChatAPIToolFunction{Name: toolFunctionName(c.ServerSlug, c.Tool), Arguments: args},
		})
	}
	return out
}
