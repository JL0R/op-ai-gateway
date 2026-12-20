// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"op-ai-gateway/internal/compat"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"sync/atomic"
)

// switchTargetClass groups the targets by what they can read of a replayed
// reasoning/thinking item that another target produced.
type switchTargetClass int

const (
	// switchClassNone: no passthrough rules apply (e.g. Gemini, translate-only).
	switchClassNone switchTargetClass = iota
	switchClassOpenAIVendor
	switchClassAnthropicVendor
	// switchClassLocal: every non-vendor provider (on-prem inference servers).
	switchClassLocal
)

// String names the class for log lines.
func (c switchTargetClass) String() string {
	switch c {
	case switchClassOpenAIVendor:
		return "openai_vendor"
	case switchClassAnthropicVendor:
		return "anthropic_vendor"
	case switchClassLocal:
		return "local"
	default:
		return "none"
	}
}

// switchTargetClassOf maps a target's provider kind to its switchTargetClass.
func switchTargetClassOf(t routing.Target) switchTargetClass {
	switch t.Provider {
	case routing.ProviderVendorOpenAI, routing.ProviderVendorOpenAISubscription:
		return switchClassOpenAIVendor
	case routing.ProviderVendorAnthropic:
		return switchClassAnthropicVendor
	case routing.ProviderVendorGemini:
		return switchClassNone
	default:
		return switchClassLocal
	}
}

// sanitizeSwitchHistory removes the reasoning/thinking items the target
// provably cannot read from the replayed history of a native passthrough body
// (step 1 of the provider-switch design): dropped counts removed items/blocks,
// stripped counts items that only lost a field, converted counts items rewritten
// into another item type (local class only). A body that needs no change is
// returned as the SAME slice; raw is never written to. Edited bodies keep every
// untouched value as json.RawMessage, so numbers and unknown fields survive.
func sanitizeSwitchHistory(raw []byte, flavor string, class switchTargetClass) (out []byte, dropped, stripped, converted int) {
	return sanitizeSwitchHistoryFor(raw, flavor, class, hostedHistory{})
}

// hostedHistory is what a native passthrough body's replayed history becomes
// while the gateway runs the client's hosted web search on the target (MCP
// Gateway §13, hosted_search_native.go). The zero value is inactive and changes
// nothing, so a request without the search is edited exactly as before.
type hostedHistory struct {
	active bool
	// replay maps the id of an earlier Messages server_tool_use block to the
	// result text the model gets for it: the hits unsealed for the token's
	// principal. An absent id (a result of another principal, a forged or
	// tampered one, or no result block) gets an empty result.
	replay map[string]string
}

// sanitizeSwitchHistoryFor is sanitizeSwitchHistory with the hosted web search
// edits of hh: while it is active, a Responses web_search_call item becomes the
// assistant note the translate path gives the model ("searched for: <query>",
// compat.WebSearchCallNote) instead of being dropped, and earlier Messages
// server_tool_use / web_search_tool_result blocks become a web_search tool_use
// and its tool_result (convertReplayedSearches). Both count as converted.
func sanitizeSwitchHistoryFor(raw []byte, flavor string, class switchTargetClass, hh hostedHistory) (out []byte, dropped, stripped, converted int) {
	responsesEdit := func(items []json.RawMessage) ([]json.RawMessage, int, int, int, bool) {
		return sanitizeResponsesItems(items, class, hh)
	}
	switch {
	case flavor == inference.APIFlavorOpenAIResponses && class == switchClassOpenAIVendor:
		return gatedRewrite(raw, openAIVendorResponsesNeedsEdit(raw), "input", responsesEdit)
	case flavor == inference.APIFlavorOpenAIResponses && class == switchClassLocal:
		return gatedRewrite(raw, localResponsesNeedsEdit(raw), "input", responsesEdit)
	case flavor == inference.APIFlavorAnthropicMessages && class == switchClassAnthropicVendor:
		// Ungated gap, accepted: a thinking block with no signature key at all.
		return gatedRewrite(raw, hasKeyWithValue(raw, `"signature"`, `""`, `null`), "messages", noConversions(sanitizeAnthropicThinking))
	case flavor == inference.APIFlavorAnthropicMessages && hh.active:
		return gatedRewrite(raw, hasReplayedSearchBlocks(raw), "messages", func(msgs []json.RawMessage) ([]json.RawMessage, int, int, int, bool) {
			return convertReplayedSearches(msgs, hh.replay)
		})
	}
	return raw, 0, 0, 0
}

// gatedRewrite is rewriteHistory behind a byte gate: a body the gate let pass
// (needed false) is returned as it is, unparsed.
func gatedRewrite(raw []byte, needed bool, key string, edit func([]json.RawMessage) ([]json.RawMessage, int, int, int, bool)) ([]byte, int, int, int) {
	if !needed {
		return raw, 0, 0, 0
	}
	return rewriteHistory(raw, key, edit)
}

// openAIVendorResponsesNeedsEdit is the byte gate of a Responses body for an
// OpenAI vendor target. Ungated gap, accepted: a reasoning item that lacks
// encrypted_content entirely and has no reasoning_text is not found by it.
func openAIVendorResponsesNeedsEdit(raw []byte) bool {
	return bytes.Contains(raw, []byte(`"reasoning_text"`)) ||
		hasKeyWithValue(raw, `"encrypted_content"`, `""`, `null`)
}

// localResponsesNeedsEdit is the byte gate of a Responses body for a local
// target. Only a non-empty encrypted_content blob is a trigger: llama.cpp
// emits "encrypted_content":"" (vLLM likely null) on its own reasoning items,
// so an unswitched local session must not be parsed. The bare word
// "reasoning" is no trigger either (every Codex body carries it). The other
// trigger is an item type only OpenAI understands (a Codex session that ran on
// an OpenAI model before switching here); matching the quoted value after a
// "type" key keeps top-level tool types (custom, namespace, web_search) from
// tripping the gate.
func localResponsesNeedsEdit(raw []byte) bool {
	return hasNonEmptyStringValue(raw, `"encrypted_content"`) ||
		hasKeyWithValue(raw, `"type"`, `"additional_tools"`, `"custom_tool_call"`,
			`"custom_tool_call_output"`, `"web_search_call"`, `"item_reference"`, `"compaction"`)
}

// hasReplayedSearchBlocks is the byte gate of a Messages body whose earlier
// hosted searches are replayed.
func hasReplayedSearchBlocks(raw []byte) bool {
	return bytes.Contains(raw, []byte(`"server_tool_use"`)) || bytes.Contains(raw, []byte(`"web_search_tool_result"`))
}

// switchHistoryParses counts body parses, so a test can prove the byte gate
// keeps requests that need nothing from being parsed at all.
var switchHistoryParses atomic.Int64

// jsonWhitespace is the insignificant whitespace JSON allows between tokens.
const jsonWhitespace = " \t\r\n"

// anyValueAfterKey reports whether raw contains key, then optional whitespace,
// ':', optional whitespace and a value for which match returns true; match
// sees the bytes from the value's first byte to the end of raw.
func anyValueAfterKey(raw []byte, key string, match func(value []byte) bool) bool {
	k := []byte(key)
	for off := 0; ; {
		i := bytes.Index(raw[off:], k)
		if i < 0 {
			return false
		}
		off += i + len(k)
		rest := bytes.TrimLeft(raw[off:], jsonWhitespace)
		if len(rest) == 0 || rest[0] != ':' {
			continue
		}
		if match(bytes.TrimLeft(rest[1:], jsonWhitespace)) {
			return true
		}
	}
}

// hasKeyWithValue reports whether raw contains key, then optional whitespace,
// ':', optional whitespace and one of the literal values.
func hasKeyWithValue(raw []byte, key string, values ...string) bool {
	return anyValueAfterKey(raw, key, func(rest []byte) bool {
		for _, v := range values {
			if bytes.HasPrefix(rest, []byte(v)) {
				return true
			}
		}
		return false
	})
}

// hasNonEmptyStringValue reports whether raw contains key, then optional
// whitespace, ':', optional whitespace and a JSON string that is not empty
// (a '"' followed by a character other than '"').
func hasNonEmptyStringValue(raw []byte, key string) bool {
	return anyValueAfterKey(raw, key, func(rest []byte) bool {
		return len(rest) >= 2 && rest[0] == '"' && rest[1] != '"'
	})
}

// noConversions adapts an edit that only drops and strips to the edit shape
// rewriteHistory takes, which also reports conversions.
func noConversions(edit func([]json.RawMessage) ([]json.RawMessage, int, int, bool)) func([]json.RawMessage) ([]json.RawMessage, int, int, int, bool) {
	return func(items []json.RawMessage) ([]json.RawMessage, int, int, int, bool) {
		out, dropped, stripped, changed := edit(items)
		return out, dropped, stripped, 0, changed
	}
}

// rewriteHistory decodes the top level of raw, applies edit to the array under
// key and re-marshals only when edit reports a change. Anything that does not
// parse as expected leaves the body alone.
func rewriteHistory(raw []byte, key string, edit func([]json.RawMessage) ([]json.RawMessage, int, int, int, bool)) ([]byte, int, int, int) {
	switchHistoryParses.Add(1)
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return raw, 0, 0, 0
	}
	var items []json.RawMessage
	if err := json.Unmarshal(top[key], &items); err != nil {
		return raw, 0, 0, 0
	}
	newItems, dropped, stripped, converted, changed := edit(items)
	if !changed {
		return raw, 0, 0, 0
	}
	arr, err := marshalNoEscape(newItems)
	if err != nil {
		return raw, 0, 0, 0
	}
	top[key] = arr
	out, err := marshalNoEscape(top)
	if err != nil {
		return raw, 0, 0, 0
	}
	return out, dropped, stripped, converted
}

// marshalNoEscape marshals v without HTML escaping and without the trailing
// newline Encoder adds.
func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func isNonEmptyJSONString(r json.RawMessage) bool {
	var s string
	return json.Unmarshal(r, &s) == nil && s != "" && len(r) > 0 && r[0] == '"'
}

func isNonEmptyJSONArray(r json.RawMessage) bool {
	var a []json.RawMessage
	return json.Unmarshal(r, &a) == nil && len(a) > 0
}

// hasReadableReasoningText reports whether any entry of the content or summary
// arrays carries a non-empty "text" string.
func hasReadableReasoningText(item map[string]json.RawMessage) bool {
	for _, k := range []string{"content", "summary"} {
		var parts []map[string]json.RawMessage
		if json.Unmarshal(item[k], &parts) != nil {
			continue
		}
		for _, p := range parts {
			var t string
			if json.Unmarshal(p["text"], &t) == nil && t != "" {
				return true
			}
		}
	}
	return false
}

// reasoningEdit decides what one reasoning item becomes for class: dropped
// whole, or stripped of the named field (strip == "" keeps it unchanged).
func reasoningEdit(m map[string]json.RawMessage, class switchTargetClass) (drop bool, strip string) {
	if class == switchClassOpenAIVendor {
		if !isNonEmptyJSONString(m["encrypted_content"]) {
			return true, ""
		}
		if isNonEmptyJSONArray(m["content"]) {
			return false, "content"
		}
		return false, ""
	}
	if !hasReadableReasoningText(m) {
		return true, ""
	}
	if isNonEmptyJSONString(m["encrypted_content"]) {
		return false, "encrypted_content"
	}
	return false, ""
}

// codexOnlyItemEdit says what a local target does with a top-level item type
// only OpenAI understands (local servers reject the whole request on them).
// ok is false for any other type.
func codexOnlyItemEdit(typ string) (drop bool, convertTo string, ok bool) {
	switch typ {
	case `"additional_tools"`, `"web_search_call"`, `"item_reference"`, `"compaction"`:
		return true, "", true
	case `"custom_tool_call"`:
		return false, "function_call", true
	case `"custom_tool_call_output"`:
		return false, "function_call_output", true
	}
	return false, "", false
}

// webSearchCallNoteItem is the assistant message a replayed web_search_call
// item becomes while the hosted search runs: its compat.WebSearchCallNote as
// output text. ok is false for an item with neither a query nor a URL.
func webSearchCallNoteItem(it json.RawMessage) (json.RawMessage, bool) {
	var item map[string]any
	if json.Unmarshal(it, &item) != nil {
		return nil, false
	}
	note, ok := compat.WebSearchCallNote(item)
	if !ok {
		return nil, false
	}
	nb, err := marshalNoEscape(map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": note}}})
	return nb, err == nil
}

// convertReplayedSearches turns the earlier hosted searches of a Messages
// history into what the local model reads while the hosted search runs, as the
// translate path does (compat.ParseAnthropicMessagesReplaying): in an assistant
// turn, a server_tool_use block named web_search becomes a web_search tool_use
// block with its query, and its web_search_tool_result block ends the turn
// there: a user turn with the tool_result (replay[id], empty when absent)
// follows, and the turn's remaining blocks continue in a new assistant turn. A
// call without a result block still gets an empty result after its turn; a
// result block without its call, and a server_tool_use of another tool, are
// dropped. A result turn that meets the following user turn is merged into it
// (tool_result first), so the roles keep alternating. Nothing to convert
// returns msgs unchanged.
func convertReplayedSearches(msgs []json.RawMessage, replay map[string]string) ([]json.RawMessage, int, int, int, bool) {
	out := make([]json.RawMessage, 0, len(msgs))
	generated := make([]bool, 0, len(msgs))
	var dropped, converted int
	for _, msg := range msgs {
		parts, gen, d, c, ok := splitReplayedSearchTurn(msg, replay)
		if !ok {
			out = append(out, msg)
			generated = append(generated, false)
			continue
		}
		dropped += d
		converted += c
		out = append(out, parts...)
		generated = append(generated, gen...)
	}
	if dropped+converted == 0 {
		return msgs, 0, 0, 0, false
	}
	return mergeResultTurns(out, generated), dropped, 0, converted, true
}

// splitReplayedSearchTurn converts one assistant turn for
// convertReplayedSearches: parts are the turns it becomes, gen marks the
// generated tool_result turns among them. ok is false for any other message,
// and for an assistant turn without a hosted search block.
func splitReplayedSearchTurn(msg json.RawMessage, replay map[string]string) (parts []json.RawMessage, gen []bool, dropped, converted int, ok bool) {
	var m map[string]json.RawMessage
	if json.Unmarshal(msg, &m) != nil || string(m["role"]) != `"assistant"` {
		return nil, nil, 0, 0, false
	}
	var blocks []json.RawMessage
	if json.Unmarshal(m["content"], &blocks) != nil {
		return nil, nil, 0, 0, false
	}
	sp := &searchTurnSplitter{turn: m, replay: replay}
	for _, b := range blocks {
		if !sp.add(b) {
			return nil, nil, 0, 0, false
		}
	}
	if !sp.found || !sp.flush() {
		return nil, nil, 0, 0, false
	}
	for _, id := range sp.pending {
		if !sp.result(id) {
			return nil, nil, 0, 0, false
		}
	}
	return sp.parts, sp.gen, sp.dropped, sp.converted, true
}

// searchTurnSplitter is splitReplayedSearchTurn's state: the assistant turn
// being split, the blocks of the part being built (cur), the converted calls
// still waiting for their result (pending), and the parts made so far. Every
// method returns false when re-marshalling failed, which abandons the split.
type searchTurnSplitter struct {
	turn   map[string]json.RawMessage
	replay map[string]string

	cur                []json.RawMessage
	pending            []string
	found              bool
	parts              []json.RawMessage
	gen                []bool
	dropped, converted int
}

// replayedSearchTurnBlock is the part of a content block
// splitReplayedSearchTurn reads.
type replayedSearchTurnBlock struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	ToolUseID string          `json:"tool_use_id"`
	Input     json.RawMessage `json:"input"`
}

func (sp *searchTurnSplitter) add(b json.RawMessage) bool {
	var blk replayedSearchTurnBlock
	if json.Unmarshal(b, &blk) != nil {
		sp.cur = append(sp.cur, b)
		return true
	}
	switch blk.Type {
	case "server_tool_use":
		sp.found = true
		return sp.addCall(blk)
	case "web_search_tool_result":
		sp.found = true
		return sp.addResult(blk)
	default:
		sp.cur = append(sp.cur, b)
		return true
	}
}

// addCall converts a server_tool_use block named web_search into a tool_use
// block; one of another tool is dropped.
func (sp *searchTurnSplitter) addCall(blk replayedSearchTurnBlock) bool {
	if blk.Name != hostedToolSearch || blk.ID == "" {
		sp.dropped++
		return true
	}
	var in struct {
		Query string `json:"query"`
	}
	_ = json.Unmarshal(blk.Input, &in)
	use, err := marshalNoEscape(map[string]any{"type": "tool_use", "id": blk.ID, "name": hostedToolSearch, "input": map[string]string{"query": in.Query}})
	if err != nil {
		return false
	}
	sp.cur = append(sp.cur, use)
	sp.pending = append(sp.pending, blk.ID)
	sp.converted++
	return true
}

// addResult ends the part at a converted call's result block and adds the
// generated tool_result turn; a result block without its call is dropped.
func (sp *searchTurnSplitter) addResult(blk replayedSearchTurnBlock) bool {
	if !slices.Contains(sp.pending, blk.ToolUseID) {
		sp.dropped++
		return true
	}
	if !sp.flush() || !sp.result(blk.ToolUseID) {
		return false
	}
	sp.pending = slices.DeleteFunc(sp.pending, func(p string) bool { return p == blk.ToolUseID })
	return true
}

// flush closes the part being built as an assistant turn (the original turn's
// fields, the part's blocks as content).
func (sp *searchTurnSplitter) flush() bool {
	if len(sp.cur) == 0 {
		return true
	}
	nc, err := marshalNoEscape(sp.cur)
	if err != nil {
		return false
	}
	turn := make(map[string]json.RawMessage, len(sp.turn))
	for k, v := range sp.turn {
		turn[k] = v
	}
	turn["content"] = nc
	nb, err := marshalNoEscape(turn)
	if err != nil {
		return false
	}
	sp.parts, sp.gen, sp.cur = append(sp.parts, nb), append(sp.gen, false), nil
	return true
}

// result adds the generated user turn with call id's tool_result.
func (sp *searchTurnSplitter) result(id string) bool {
	nb, err := marshalNoEscape(map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": id, "content": sp.replay[id]}}})
	if err != nil {
		return false
	}
	sp.parts, sp.gen = append(sp.parts, nb), append(sp.gen, true)
	return true
}

// mergeResultTurns merges each generated tool_result turn with the user turns
// that directly follow it (another generated result of the same assistant
// turn, then the client's own next user turn; the results first), so a
// converted history keeps strict role alternation. Turns that were already
// adjacent users are left alone.
func mergeResultTurns(msgs []json.RawMessage, generated []bool) []json.RawMessage {
	out := make([]json.RawMessage, 0, len(msgs))
	lastGenerated := false
	for i, msg := range msgs {
		if lastGenerated && len(out) > 0 {
			var m map[string]json.RawMessage
			if json.Unmarshal(msg, &m) == nil && string(m["role"]) == `"user"` {
				if merged, ok := mergeUserTurns(out[len(out)-1], m); ok {
					out[len(out)-1] = merged
					lastGenerated = generated[i]
					continue
				}
			}
		}
		out = append(out, msg)
		lastGenerated = generated[i]
	}
	return out
}

// convertCustomToolItem rewrites a custom_tool_call into a function_call (the
// freeform input string moves into arguments as {"input": <input>}, because
// chat templates parse arguments as an object) or a custom_tool_call_output
// into a function_call_output (only the type changes). Every other field stays
// as json.RawMessage. ok is false when the item cannot be re-marshalled.
func convertCustomToolItem(m map[string]json.RawMessage, convertTo string) (json.RawMessage, bool) {
	m["type"] = json.RawMessage(`"` + convertTo + `"`)
	if convertTo == "function_call" {
		// A missing or null input becomes "", as on the translate path
		// (compat.customToolCallArguments).
		input, present := m["input"]
		if !present || len(input) == 0 || string(input) == "null" {
			input = json.RawMessage(`""`)
		}
		args, err := marshalNoEscape(map[string]json.RawMessage{"input": input})
		if err != nil {
			return nil, false
		}
		argStr, err := marshalNoEscape(string(args))
		if err != nil {
			return nil, false
		}
		delete(m, "input")
		m["arguments"] = argStr
	}
	nb, err := marshalNoEscape(m)
	return nb, err == nil
}

// itemEditKind is what sanitizeResponsesItems does with one input item.
type itemEditKind int

const (
	itemKeep itemEditKind = iota
	itemDrop
	itemStrip
	itemConvert
)

// editResponsesItem decides and applies the edit for one top-level input item:
// the replacement bytes (it itself when kept or when re-marshalling fails, which
// then counts as kept) and what happened to it.
func editResponsesItem(it json.RawMessage, class switchTargetClass, hh hostedHistory) (json.RawMessage, itemEditKind) {
	var m map[string]json.RawMessage
	if json.Unmarshal(it, &m) != nil {
		return it, itemKeep
	}
	typ := string(m["type"])
	if class == switchClassLocal {
		if nb, kind, handled := editLocalOnlyItem(it, m, typ, hh); handled {
			return nb, kind
		}
	}
	if typ != `"reasoning"` {
		return it, itemKeep
	}
	return editReasoningItem(it, m, class)
}

// editLocalOnlyItem is editResponsesItem's local-class edit of the item types
// a local target does not understand; handled is false for any other type.
func editLocalOnlyItem(it json.RawMessage, m map[string]json.RawMessage, typ string, hh hostedHistory) (nb json.RawMessage, kind itemEditKind, handled bool) {
	if typ == `"web_search_call"` && hh.active {
		// The hosted search runs: the earlier search becomes the note the
		// translate path gives the model (MCP Gateway §11.4); without a query or URL
		// it is dropped as before.
		if nb, ok := webSearchCallNoteItem(it); ok {
			return nb, itemConvert, true
		}
		return nil, itemDrop, true
	}
	drop, convertTo, ok := codexOnlyItemEdit(typ)
	if !ok {
		return nil, itemKeep, false
	}
	if drop {
		return nil, itemDrop, true
	}
	if nb, ok := convertCustomToolItem(m, convertTo); ok {
		return nb, itemConvert, true
	}
	return it, itemKeep, true
}

// editReasoningItem is editResponsesItem's edit of a reasoning item (see
// reasoningEdit).
func editReasoningItem(it json.RawMessage, m map[string]json.RawMessage, class switchTargetClass) (json.RawMessage, itemEditKind) {
	drop, strip := reasoningEdit(m, class)
	if drop {
		return nil, itemDrop
	}
	if strip == "" {
		return it, itemKeep
	}
	delete(m, strip)
	if nb, err := marshalNoEscape(m); err == nil {
		return nb, itemStrip
	}
	return it, itemKeep
}

// sanitizeResponsesItems edits the top-level input items for class. Reasoning
// items follow reasoningEdit. For the local class the Codex-only item types are
// also dropped (additional_tools, web_search_call, item_reference, compaction)
// or converted (custom_tool_call, custom_tool_call_output); see codexOnlyItemEdit.
// While hh is active a web_search_call becomes its note instead
// (webSearchCallNoteItem).
func sanitizeResponsesItems(items []json.RawMessage, class switchTargetClass, hh hostedHistory) ([]json.RawMessage, int, int, int, bool) {
	var dropped, stripped, converted int
	out := make([]json.RawMessage, 0, len(items))
	for _, it := range items {
		nb, kind := editResponsesItem(it, class, hh)
		switch kind {
		case itemDrop:
			dropped++
			continue
		case itemStrip:
			stripped++
		case itemConvert:
			converted++
		}
		out = append(out, nb)
	}
	return out, dropped, stripped, converted, dropped+stripped+converted > 0
}

// sanitizeAnthropicThinking removes unsigned thinking blocks from assistant
// turns, then removes turns left empty and merges the user turns that meet.
func sanitizeAnthropicThinking(msgs []json.RawMessage) ([]json.RawMessage, int, int, bool) {
	return filterAssistantBlocks(msgs, func(b map[string]json.RawMessage) bool {
		return string(b["type"]) == `"thinking"` && !isNonEmptyJSONString(b["signature"])
	})
}

// filterAssistantBlocks removes from every assistant turn the content blocks
// for which drop returns true, then removes turns left empty and merges the user
// turns that meet. Nothing removed returns msgs unchanged.
func filterAssistantBlocks(msgs []json.RawMessage, drop func(map[string]json.RawMessage) bool) ([]json.RawMessage, int, int, bool) {
	removed := 0
	out := make([]json.RawMessage, 0, len(msgs))
	for _, msg := range msgs {
		nb, n := filterAssistantTurn(msg, drop)
		removed += n
		out = append(out, nb)
	}
	if removed == 0 {
		return msgs, 0, 0, false
	}
	return dropEmptyAssistantTurnsAndMergeUsers(out), removed, 0, true
}

// filterAssistantTurn applies drop to the content blocks of one assistant
// message; any other or unparseable message comes back unchanged with n == 0.
func filterAssistantTurn(msg json.RawMessage, drop func(map[string]json.RawMessage) bool) (json.RawMessage, int) {
	var m map[string]json.RawMessage
	if json.Unmarshal(msg, &m) != nil || string(m["role"]) != `"assistant"` {
		return msg, 0
	}
	var blocks []json.RawMessage
	if json.Unmarshal(m["content"], &blocks) != nil {
		return msg, 0
	}
	kept := make([]json.RawMessage, 0, len(blocks))
	for _, b := range blocks {
		var bm map[string]json.RawMessage
		if json.Unmarshal(b, &bm) == nil && drop(bm) {
			continue
		}
		kept = append(kept, b)
	}
	n := len(blocks) - len(kept)
	if n == 0 {
		return msg, 0
	}
	nc, err := marshalNoEscape(kept)
	if err != nil {
		return msg, 0
	}
	m["content"] = nc
	nb, err := marshalNoEscape(m)
	if err != nil {
		return msg, 0
	}
	return nb, n
}

// dropEmptyAssistantTurnsAndMergeUsers removes every assistant message whose
// content is an empty array and merges each user message that thereby meets a
// preceding user message into it (content arrays concatenated in order; a string
// content becomes one text block), so strict role alternation survives. Message
// pairs that were already adjacent users are left alone. Unparseable messages
// are kept as they are.
func dropEmptyAssistantTurnsAndMergeUsers(msgs []json.RawMessage) []json.RawMessage {
	out := make([]json.RawMessage, 0, len(msgs))
	removedSincePrev := false
	for _, msg := range msgs {
		var m map[string]json.RawMessage
		if json.Unmarshal(msg, &m) != nil {
			out = append(out, msg)
			removedSincePrev = false
			continue
		}
		role := string(m["role"])
		if role == `"assistant"` {
			var blocks []json.RawMessage
			if json.Unmarshal(m["content"], &blocks) == nil && len(blocks) == 0 {
				removedSincePrev = true
				continue
			}
		}
		if role == `"user"` && removedSincePrev && len(out) > 0 {
			if merged, ok := mergeUserTurns(out[len(out)-1], m); ok {
				out[len(out)-1] = merged
				removedSincePrev = false
				continue
			}
		}
		out = append(out, msg)
		removedSincePrev = false
	}
	return out
}

// mergeUserTurns appends next's content blocks to prev when prev is a user
// message; ok is false when prev is not (or either fails to parse).
func mergeUserTurns(prev json.RawMessage, next map[string]json.RawMessage) (json.RawMessage, bool) {
	var pm map[string]json.RawMessage
	if json.Unmarshal(prev, &pm) != nil || string(pm["role"]) != `"user"` {
		return nil, false
	}
	a, ok1 := contentBlocks(pm["content"])
	b, ok2 := contentBlocks(next["content"])
	if !ok1 || !ok2 {
		return nil, false
	}
	nc, err := marshalNoEscape(append(a, b...))
	if err != nil {
		return nil, false
	}
	pm["content"] = nc
	nb, err := marshalNoEscape(pm)
	if err != nil {
		return nil, false
	}
	return nb, true
}

func contentBlocks(c json.RawMessage) ([]json.RawMessage, bool) {
	var blocks []json.RawMessage
	if json.Unmarshal(c, &blocks) == nil {
		return blocks, true
	}
	var s string
	if json.Unmarshal(c, &s) != nil {
		return nil, false
	}
	tb, err := marshalNoEscape(map[string]string{"type": "text", "text": s})
	if err != nil {
		return nil, false
	}
	return []json.RawMessage{tb}, true
}

// blobHash identifies an opaque reasoning blob (encrypted_content, signature,
// redacted data) by the SHA-256 of its string value; the blob itself is never
// kept or logged.
type blobHash [32]byte

func hashBlob(raw json.RawMessage) (blobHash, bool) {
	var s string
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &s) != nil || s == "" {
		return blobHash{}, false
	}
	return sha256.Sum256([]byte(s)), true
}

// blobOf returns the opaque blob of a history item or content block, or false
// when the item carries none.
func blobOf(flavor string, m map[string]json.RawMessage) (blobHash, bool) {
	typ := string(m["type"])
	switch {
	case flavor == inference.APIFlavorOpenAIResponses && typ == `"reasoning"`:
		return hashBlob(m["encrypted_content"])
	case flavor == inference.APIFlavorAnthropicMessages && typ == `"thinking"`:
		return hashBlob(m["signature"])
	case flavor == inference.APIFlavorAnthropicMessages && typ == `"redacted_thinking"`:
		return hashBlob(m["data"])
	}
	return blobHash{}, false
}

func historyKey(flavor string) string {
	if flavor == inference.APIFlavorOpenAIResponses {
		return "input"
	}
	return "messages"
}

// opaqueBlobHashes returns the hashes of every opaque reasoning blob in the
// replayed history of raw (responses: encrypted_content of reasoning items;
// messages: signature of thinking and data of redacted_thinking blocks in
// assistant turns). An unparseable body or an unknown flavor yields nil.
func opaqueBlobHashes(raw []byte, flavor string) []blobHash {
	if flavor != inference.APIFlavorOpenAIResponses && flavor != inference.APIFlavorAnthropicMessages {
		return nil
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(raw, &top) != nil {
		return nil
	}
	var items []json.RawMessage
	if json.Unmarshal(top[historyKey(flavor)], &items) != nil {
		return nil
	}
	var out []blobHash
	for _, it := range items {
		var m map[string]json.RawMessage
		if json.Unmarshal(it, &m) == nil {
			out = append(out, itemBlobHashes(flavor, m)...)
		}
	}
	return out
}

// itemBlobHashes returns the blob hashes one history entry carries: its own
// blob for a responses item, the blobs of its content blocks for an assistant
// message.
func itemBlobHashes(flavor string, m map[string]json.RawMessage) []blobHash {
	if flavor == inference.APIFlavorOpenAIResponses {
		if h, ok := blobOf(flavor, m); ok {
			return []blobHash{h}
		}
		return nil
	}
	if string(m["role"]) != `"assistant"` {
		return nil
	}
	var blocks []map[string]json.RawMessage
	if json.Unmarshal(m["content"], &blocks) != nil {
		return nil
	}
	var out []blobHash
	for _, b := range blocks {
		if h, ok := blobOf(flavor, b); ok {
			out = append(out, h)
		}
	}
	return out
}

// blobInSet reports whether the item or block m carries a blob whose hash is
// in drop.
func blobInSet(flavor string, m map[string]json.RawMessage, drop map[blobHash]struct{}) bool {
	h, ok := blobOf(flavor, m)
	if !ok {
		return false
	}
	_, hit := drop[h]
	return hit
}

// removeBlobs removes the reasoning items/blocks whose blob hash is in drop and
// applies the empty-assistant-turn merge for the messages flavor. Nothing
// matching returns the SAME slice; raw is never written to.
func removeBlobs(raw []byte, flavor string, drop map[blobHash]struct{}) (out []byte, removed int) {
	if len(drop) == 0 {
		return raw, 0
	}
	switch flavor {
	case inference.APIFlavorOpenAIResponses:
		out, removed, _, _ = rewriteHistory(raw, "input", noConversions(func(items []json.RawMessage) ([]json.RawMessage, int, int, bool) {
			return removeResponsesBlobs(items, drop)
		}))
	case inference.APIFlavorAnthropicMessages:
		out, removed, _, _ = rewriteHistory(raw, "messages", noConversions(func(msgs []json.RawMessage) ([]json.RawMessage, int, int, bool) {
			return filterAssistantBlocks(msgs, func(b map[string]json.RawMessage) bool {
				return blobInSet(inference.APIFlavorAnthropicMessages, b, drop)
			})
		}))
	default:
		return raw, 0
	}
	return out, removed
}

func removeResponsesBlobs(items []json.RawMessage, drop map[blobHash]struct{}) ([]json.RawMessage, int, int, bool) {
	kept := make([]json.RawMessage, 0, len(items))
	for _, it := range items {
		var m map[string]json.RawMessage
		if json.Unmarshal(it, &m) == nil && blobInSet(inference.APIFlavorOpenAIResponses, m, drop) {
			continue
		}
		kept = append(kept, it)
	}
	n := len(items) - len(kept)
	return kept, n, 0, n > 0
}

// isForeignReasoningRefusal reports whether an upstream answer is the 400 a
// target gives for a reasoning blob it cannot verify: OpenAI error code
// invalid_encrypted_content, or Anthropic's "Invalid `signature` in `thinking`
// block" message. Only a 400 with a parseable JSON error object matches.
func isForeignReasoningRefusal(status int, body []byte) bool {
	if status != http.StatusBadRequest {
		return false
	}
	var env struct {
		Error struct {
			Code    any    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &env) != nil {
		return false
	}
	if code, ok := env.Error.Code.(string); ok && code == "invalid_encrypted_content" {
		return true
	}
	return strings.Contains(env.Error.Message, "Invalid `signature` in `thinking` block")
}

// foreignReasoningRefusalPeekBytes bounds the peek at an upstream error: the two
// recognised refusals are small JSON envelopes, and a longer body is not one of
// them (its truncated head does not parse, so it is never mistaken for one).
const foreignReasoningRefusalPeekBytes = 8 << 10

// peekForeignReasoningRefusal reports whether resp is a target's refusal of a
// replayed reasoning blob (isForeignReasoningRefusal). Like peekStreamingRefusal
// it is a peek: the head it reads is put back, so an answer that is not the
// refusal reaches the client whole. Only a 400 is read at all.
func peekForeignReasoningRefusal(resp *provider.ProxyResponse) bool {
	if resp.StatusCode != http.StatusBadRequest {
		return false
	}
	head, err := io.ReadAll(io.LimitReader(resp.Body, foreignReasoningRefusalPeekBytes))
	resp.Body = replayedBody{Reader: io.MultiReader(bytes.NewReader(head), resp.Body), Closer: resp.Body}
	return err == nil && isForeignReasoningRefusal(resp.StatusCode, head)
}

// isSwitchHistoryFlavor reports whether flavor is one of the two native
// passthrough flavors whose replayed history the switch sanitizing reads.
func isSwitchHistoryFlavor(flavor string) bool {
	return flavor == inference.APIFlavorOpenAIResponses || flavor == inference.APIFlavorAnthropicMessages
}

// switchMemoKey is the rejected-blob memo key of a request: the client session,
// the target account (the vendor account, else the serving server instance) and
// the flavor.
func switchMemoKey(session string, target routing.Target, flavor string) rejectedBlobKey {
	account := target.VendorAccountID
	if account == "" {
		account = target.ServerID + "/" + target.InstanceKey
	}
	return rejectedBlobKey{Session: session, Target: account, Flavor: flavor}
}

// blobSet turns hashes into the drop set removeBlobs takes.
func blobSet(hashes []blobHash) map[blobHash]struct{} {
	set := make(map[blobHash]struct{}, len(hashes))
	for _, h := range hashes {
		set[h] = struct{}{}
	}
	return set
}
