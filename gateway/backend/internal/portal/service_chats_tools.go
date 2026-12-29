// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The chat document stores tool calling as two additions to the message list
// (docs/architecture/cross-cutting/mcp-gateway.md, "Tool calling in the portal
// chat: the document format"):
//
//   - an assistant message may carry `tool_calls` (id, server_slug, tool,
//     arguments) and `pending_approval` (call ids still waiting for the user);
//   - a message with role "tool" holds one call's result: `tool_call_id`,
//     `content` (an array of text and image_url parts) and `outcome`.
//
// Every tool round is kept in order: assistant{content, tool_calls}, its tool
// messages, the next assistant message, and so on, the final answer last. A
// document without tool calls carries none of these keys and is written byte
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

	// toolImageOmittedNote replaces an image for a model without image input.
	toolImageOmittedNote = "[image omitted: model has no image input]"
	// ToolFileTooLargeNote replaces a file over the per-blob cap, in a chat
	// run's tool message and in an agent session's tool result.
	ToolFileTooLargeNote = "[file omitted: too large]"
	// toolImageSeeNextNote is the tool message text of a result that only has
	// images, which follow in a synthetic user message (see ToolImageParts).
	toolImageSeeNextNote = "[image returned: see the next message]"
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

// ToolRound is one round of a tool-calling answer: the assistant message that
// asked for calls (its own text, the calls), the results that came back, and the
// call ids still waiting for the user's approval. AssistantTurn.Rounds lists the
// rounds in order; the turn's own fields are the final answer after the last
// round.
type ToolRound struct {
	Content         string
	Reasoning       string
	ToolCalls       []StoredToolCall
	ToolResults     []StoredToolResult
	PendingApproval []string
}

// toolContentPart is one normalized part of a result: text, or (ImageURL set)
// an image, or (File set) a file.
type toolContentPart struct {
	Text     string
	ImageURL string
	File     *toolFilePart
}

// toolFilePart is a file a tool returned: its url (a data url until the
// checkpoint stores it, then a chat blob url), its name and media type, and its
// size in bytes. It is the {"type":"file","file":{...}} part of the document.
type toolFilePart struct {
	URL      string `json:"url"`
	Name     string `json:"name"`
	MimeType string `json:"mime_type"`
	Size     int64  `json:"size"`
}

// isMedia reports whether the part is an image or a file, not text.
func (p toolContentPart) isMedia() bool { return p.ImageURL != "" || p.File != nil }

// FileRefLine is the line that stands for a stored file in a tool message: its
// blob id, name, media type and size, the form a later tool call can name the
// file by. A quote, control character or invalid UTF-8 in the name is replaced, so the name
// cannot break out of its quotes.
func FileRefLine(id, name, mimeType string, size int64) string {
	clean := strings.Map(func(r rune) rune {
		if r == '"' || r < 0x20 || r == 0x7f || r == utf8.RuneError {
			return '_'
		}
		return r
	}, name)
	return fmt.Sprintf("[file %s \"%s\" %s %d bytes]", id, clean, mimeType, size)
}

// ImageRefLine is the line that stands for a stored tool image next to the
// picture itself: its blob id, the form a later tool call can take it by
// (edit_image's image, files write's source). An image part keeps no name,
// type or size, so the line, unlike FileRefLine, carries none; the picture
// shows the rest. A chat run adds it to the tool message of every stored
// image, an agent session gets it after the image block it keeps.
func ImageRefLine(id string) string { return "[image " + id + "]" }

// rawToolPart is the decoded form of one result part, enough to normalize it.
type rawToolPart struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	Data     string `json:"data"`
	MimeType string `json:"mimeType"`
	ImageURL *struct {
		URL string `json:"url"`
	} `json:"image_url"`
	File     *toolFilePart `json:"file"`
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

// normalizedToolParts reads a result's content into text, image and file parts:
// a plain string is one text part, an MCP image part {data,mimeType} becomes an
// image with a data url, a textual embedded resource becomes text, and a file
// part {type:"file"} stays a file. A part of any other shape (a binary
// embedded resource included: the gateway turns those into file parts before
// they are stored) is dropped, so nothing but text, image_url and file ever
// reaches the document or the blob extraction.
func normalizedToolParts(content json.RawMessage) []toolContentPart {
	var s string
	if json.Unmarshal(content, &s) == nil {
		return []toolContentPart{{Text: s}}
	}
	raw, ok := parseJSONArray(content)
	if !ok {
		return nil
	}
	out := make([]toolContentPart, 0, len(raw))
	for _, p := range raw {
		var part rawToolPart
		if json.Unmarshal(p, &part) != nil {
			continue
		}
		switch {
		case part.Type == "text":
			out = append(out, toolContentPart{Text: part.Text})
		case part.Type == "image_url" && part.ImageURL != nil:
			out = append(out, toolContentPart{ImageURL: part.ImageURL.URL})
		case part.Type == "image" && part.Data != "":
			out = append(out, toolContentPart{ImageURL: "data:" + part.MimeType + ";base64," + part.Data})
		case part.Type == "resource" && part.Resource != nil:
			if part.Resource.Text != nil {
				out = append(out, toolContentPart{Text: *part.Resource.Text})
			} else {
				out = append(out, toolContentPart{Text: "[empty file omitted]"})
			}
		case part.Type == "file" && part.File != nil && part.File.URL != "":
			f := *part.File
			out = append(out, toolContentPart{File: &f})
		}
	}
	return out
}

func toolPartsJSON(parts []toolContentPart) json.RawMessage {
	raw := make([]json.RawMessage, 0, len(parts))
	for _, p := range parts {
		switch {
		case p.ImageURL != "":
			raw = append(raw, imagePartJSON(p.ImageURL))
		case p.File != nil:
			b, _ := json.Marshal(map[string]any{"type": "file", "file": p.File})
			raw = append(raw, b)
		default:
			raw = append(raw, textPartJSON(p.Text))
		}
	}
	b, _ := json.Marshal(raw)
	return b
}

// cutTextParts cuts the text of parts to limit characters in total, in order.
// The part that crosses the limit carries the cut marker and the text parts
// after it are dropped. It reports whether anything changed.
func cutTextParts(parts []toolContentPart, limit int) ([]toolContentPart, bool) {
	remaining, changed, exhausted := limit, false, false
	out := make([]toolContentPart, 0, len(parts))
	for _, p := range parts {
		if p.isMedia() {
			out = append(out, p)
			continue
		}
		if exhausted {
			changed = true
			continue
		}
		cut := CutToolText(p.Text, remaining)
		remaining -= min(remaining, utf8.RuneCountInString(p.Text))
		if cut != p.Text {
			changed, exhausted = true, true
		}
		out = append(out, toolContentPart{Text: cut})
	}
	return out, changed
}

// vetToolMedia replaces every image or file the chat blob store would refuse
// with a text note, so a result can never fail a checkpoint or the final
// commit: a data url must be an allow-listed image type (any well-formed type
// for a file) in standard padded base64 within the per-blob cap; a stored blob
// reference must belong to this chat; any other url is not kept.
func (s *Service) vetToolMedia(ctx context.Context, chatID string, parts []toolContentPart) []toolContentPart {
	for i, p := range parts {
		switch {
		case p.ImageURL != "":
			if note := s.toolMediaRefusal(ctx, chatID, p.ImageURL, imagePartKind, "image"); note != "" {
				parts[i] = toolContentPart{Text: note}
			}
		case p.File != nil:
			if note := s.toolMediaRefusal(ctx, chatID, p.File.URL, filePartKind, "file"); note != "" {
				parts[i] = toolContentPart{Text: note}
			}
		}
	}
	return parts
}

// toolMediaRefusal is the text note that replaces an image or file the store
// cannot hold, or "" when it can. noun is "image" or "file".
func (s *Service) toolMediaRefusal(ctx context.Context, chatID, url string, kind blobPartKind, noun string) string {
	switch {
	case isDataURL(url):
		_, _, err := s.decodeInlineBlob(url, kind)
		switch {
		case err == nil:
			return ""
		case errors.Is(err, ErrChatBlobTooLarge):
			return "[" + noun + " omitted: too large]"
		default:
			return "[" + noun + " omitted: unsupported " + noun + " type]"
		}
	case strings.HasPrefix(url, chatBlobURLPrefix):
		owner, err := s.chats.ChatBlobOwner(ctx, strings.TrimPrefix(url, chatBlobURLPrefix))
		if err != nil || owner != chatID {
			return "[" + noun + " omitted: unavailable]"
		}
		return ""
	}
	return "[" + noun + " omitted: unsupported " + noun + " location]"
}

// storedToolContent is a result's content as it is written to the chat
// document: normalized parts, the text cut to ToolResultStoredMaxChars and
// every image the store cannot hold replaced by a note. Accepted images still
// carry their data urls here; the blob extraction at commit moves them into
// chat_blobs.
func (s *Service) storedToolContent(ctx context.Context, chatID string, content json.RawMessage) json.RawMessage {
	parts, _ := cutTextParts(s.vetToolMedia(ctx, chatID, normalizedToolParts(content)), ToolResultStoredMaxChars)
	return toolPartsJSON(parts)
}

// ToolResultForModel is the text of a tool message for the model. A tool
// message carries text only (Chat Completions accepts nothing else in that
// role): text as text, capped at ToolResultLiveMaxChars, textual embedded
// resources as text, a stored file as its FileRefLine whatever the model, and
// a stored image as its ImageRefLine whatever the model, followed for a model
// without image input by "[image omitted: model has no image input]". A model
// with image input gets the images in a synthetic user message after the
// round's tool messages (ToolImageParts, ToolImagesMessage); a result with
// nothing but images then also reads "[image returned: see the next message]".
func ToolResultForModel(res StoredToolResult, modelHasVision bool) json.RawMessage {
	var texts []string
	images, other := 0, 0
	for _, p := range normalizedToolParts(res.Content) {
		switch {
		case p.File != nil:
			// A file never goes to the model as media: it gets the reference a
			// tool can take it by. A file not yet stored has no id to give.
			if id, ok := strings.CutPrefix(p.File.URL, chatBlobURLPrefix); ok {
				texts = append(texts, FileRefLine(id, p.File.Name, p.File.MimeType, p.File.Size))
			} else {
				texts = append(texts, "[file omitted: unavailable]")
			}
			other++
		case p.ImageURL == "":
			texts = append(texts, p.Text)
			other++
		default:
			// A stored image gets the reference a tool can take it by; one not
			// yet stored has no id to give.
			if id, ok := strings.CutPrefix(p.ImageURL, chatBlobURLPrefix); ok {
				texts = append(texts, ImageRefLine(id))
			}
			if modelHasVision {
				images++
			} else {
				texts = append(texts, toolImageOmittedNote)
				other++
			}
		}
	}
	if other == 0 && images > 0 {
		texts = append(texts, toolImageSeeNextNote)
	}
	text, _ := cutTextParts([]toolContentPart{{Text: strings.Join(texts, "\n")}}, ToolResultLiveMaxChars)
	return json.RawMessage(mustJSONString(text[0].Text))
}

// ToolImageParts are the parts a result's images contribute to the synthetic
// user message that follows a round's tool messages for a model with image
// input: the text "[images returned by <name>]" and the image_url parts. It is
// nil when the result has no image. name is the aggregate tool name.
func ToolImageParts(name string, res StoredToolResult) []json.RawMessage {
	var images []json.RawMessage
	for _, p := range normalizedToolParts(res.Content) {
		if p.ImageURL != "" {
			images = append(images, imagePartJSON(p.ImageURL))
		}
	}
	if len(images) == 0 {
		return nil
	}
	return append([]json.RawMessage{textPartJSON("[images returned by " + name + "]")}, images...)
}

// ToolImagesMessage is the synthetic user message carrying the image parts of
// one round (the concatenated ToolImageParts of its results).
func ToolImagesMessage(parts []json.RawMessage) ChatAPIMessage {
	b, _ := json.Marshal(parts)
	return ChatAPIMessage{Role: "user", Content: b}
}

// compactOldToolResults cuts the stored tool results of messages, oldest first,
// down to ToolResultCompactedChars each, until the messages fit in budget bytes;
// when that is not enough it cuts them further, oldest first, to the cut marker
// alone. Messages are returned as they came when they already fit; otherwise a
// copy is returned and the input is not modified.
func compactOldToolResults(messages []json.RawMessage, budget int) []json.RawMessage {
	size := 0
	for _, m := range messages {
		size += len(m) + 1
	}
	if size <= budget {
		return messages
	}
	out, copied := messages, false
	for _, limit := range []int{ToolResultCompactedChars, 0} {
		for i := range messages {
			if size <= budget {
				return out
			}
			cut, ok := compactToolMessage(out[i], limit)
			if !ok {
				continue
			}
			if !copied {
				out, copied = append([]json.RawMessage(nil), messages...), true
			}
			size += len(cut) - len(out[i])
			out[i] = cut
		}
	}
	return out
}

// compactToolMessage cuts one tool message's text to limit characters. ok is
// false for any other message and for one that is already that small.
func compactToolMessage(raw json.RawMessage, limit int) (json.RawMessage, bool) {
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
		parts, changed := cutTextParts(normalizedToolParts(msg[i].val), limit)
		if !changed {
			return raw, false
		}
		msg[i].val = toolPartsJSON(parts)
		out, err := msg.marshal()
		return out, err == nil
	}
	return raw, false
}

// storedToolCalls renders a round's calls for the document, with an empty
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

// buildRoundMessages renders one round: the assistant message that made the
// calls, then one tool message per result, in order. id is the assistant
// message's id and status its status.
func (s *Service) buildRoundMessages(ctx context.Context, chatID, id, status string, r ToolRound) ([]json.RawMessage, error) {
	msg := map[string]any{
		"id":      id,
		"role":    "assistant",
		"status":  status,
		"content": r.Content,
	}
	if r.Reasoning != "" {
		msg["reasoning"] = r.Reasoning
	}
	if len(r.ToolCalls) > 0 {
		msg["tool_calls"] = storedToolCalls(r.ToolCalls)
	}
	if len(r.PendingApproval) > 0 {
		msg["pending_approval"] = r.PendingApproval
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	out := []json.RawMessage{raw}
	for _, res := range r.ToolResults {
		tm, err := json.Marshal(map[string]any{
			"id":           "msg_tool_" + res.ToolCallID,
			"role":         "tool",
			"tool_call_id": res.ToolCallID,
			"content":      s.storedToolContent(ctx, chatID, res.Content),
			"outcome":      res.Outcome,
		})
		if err != nil {
			return nil, err
		}
		out = append(out, tm)
	}
	return out, nil
}

// replayToolCalls turns the stored calls of an assistant message into the
// OpenAI shape, keeping only calls that have a stored result: a call the run
// never answered (interrupted, or still awaiting approval) would make the
// upstream refuse the request.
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

// toolCallKeyRenames maps the UI spelling of the tool keys to the document's.
var toolCallKeyRenames = map[string]string{
	"toolCalls":       "tool_calls",
	"pendingApproval": "pending_approval",
	"toolCallId":      "tool_call_id",
}

// canonicalToolKeys returns a stored message with any camelCase tool key
// (what the UI message type calls them) renamed to the document's snake_case,
// so a client that ships UI messages cannot leave a document replay would read
// as having no tool calls. A message without such keys comes back as it was.
func canonicalToolKeys(raw json.RawMessage) json.RawMessage {
	msg, ok := parseJSONObject(raw)
	if !ok {
		return raw
	}
	out := make(jsonObject, 0, len(msg))
	changed := false
	for _, f := range msg {
		to, isCamel := toolCallKeyRenames[f.key]
		if !isCamel {
			out = append(out, f)
			continue
		}
		changed = true
		if slices.ContainsFunc(msg, func(o jsonField) bool { return o.key == to }) {
			continue // a snake_case twin is present and wins
		}
		if to == "tool_calls" {
			f.val = canonicalCallKeys(f.val)
		}
		f.key = to
		out = append(out, f)
	}
	if !changed {
		return raw
	}
	b, err := out.marshal()
	if err != nil {
		return raw
	}
	return b
}

// canonicalCallKeys renames serverSlug to server_slug in each call of a
// tool_calls array.
func canonicalCallKeys(raw json.RawMessage) json.RawMessage {
	calls, ok := parseJSONArray(raw)
	if !ok {
		return raw
	}
	for i, c := range calls {
		obj, isObj := parseJSONObject(c)
		if !isObj {
			continue
		}
		for j, f := range obj {
			if f.key == "serverSlug" {
				obj[j].key = "server_slug"
			}
		}
		if out, err := obj.marshal(); err == nil {
			calls[i] = out
		}
	}
	out, err := json.Marshal(calls)
	if err != nil {
		return raw
	}
	return out
}

// StoredBlobRounds swaps, in place, the inline image and file urls of the rounds' tool
// results for the gateway urls a write stored them under (urls, from
// CheckpointToolAssistant). The loop keeps the reference from then on, so a
// later write finds the blob already stored instead of storing the bytes again.
// A url the map does not name is left as it is.
func StoredBlobRounds(rounds []ToolRound, urls map[string]string) {
	if len(urls) == 0 {
		return
	}
	swap := func(_ blobPartKind, url string) (string, json.RawMessage, error) {
		if ref, ok := urls[url]; ok {
			return ref, nil, nil
		}
		return url, nil, nil
	}
	for i := range rounds {
		for j := range rounds[i].ToolResults {
			res := &rounds[i].ToolResults[j]
			if out, changed, err := rewriteBlobParts(res.Content, imagePartKind|filePartKind, swap); err == nil && changed {
				res.Content = out
			}
		}
	}
}
