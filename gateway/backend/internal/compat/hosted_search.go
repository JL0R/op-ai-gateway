// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package compat

import (
	"bytes"
	"encoding/json"
	"op-ai-gateway/internal/inference"
	"strings"
)

// HostedWebSearch is a client's hosted web search tool as the gateway reads it
// for the hosted web search emulation: whether the request carries one, the
// domain lists it narrows the search to (they are applied in addition to the
// instance's filter, never instead of it) and Anthropic's max_uses (0 = none).
type HostedWebSearch struct {
	Present        bool
	AllowedDomains []string
	BlockedDomains []string
	MaxUses        int
}

// responsesHostedSearchTypes are the Responses tool types of OpenAI's hosted
// web search.
var responsesHostedSearchTypes = map[string]bool{"web_search": true, "web_search_preview": true}

// ResponsesHostedWebSearch reads the hosted web search tool of a Responses
// body: tools[].type "web_search" or "web_search_preview", with the domains of
// filters.allowed_domains. The read is tolerant: a body or tool entry that does
// not parse counts as no tool, and the first matching tool wins.
func ResponsesHostedWebSearch(raw []byte) HostedWebSearch {
	var body struct {
		Tools []json.RawMessage `json:"tools"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return HostedWebSearch{}
	}
	for _, t := range body.Tools {
		var tool struct {
			Type    string          `json:"type"`
			Filters json.RawMessage `json:"filters"`
		}
		if json.Unmarshal(t, &tool) != nil {
			continue
		}
		if out, ok := hostedSearchOfTool(tool.Type, tool.Filters); ok {
			return out
		}
	}
	return HostedWebSearch{}
}

// hostedSearchOfTool reads one Responses tool entry as a hosted web search
// tool; ok is false for any other type. A filters value that does not parse
// counts as none.
func hostedSearchOfTool(typ string, filters json.RawMessage) (HostedWebSearch, bool) {
	if !responsesHostedSearchTypes[typ] {
		return HostedWebSearch{}, false
	}
	out := HostedWebSearch{Present: true}
	var f struct {
		AllowedDomains []string `json:"allowed_domains"`
	}
	if len(filters) > 0 && json.Unmarshal(filters, &f) == nil {
		out.AllowedDomains = trimmedNonEmpty(f.AllowedDomains)
	}
	return out, true
}

// ResponsesHosted is a Responses body read once for hosted web search: the
// request (exactly ParseOpenAIResponses'), the hosted search tool, and the
// messages with each replayed web_search_call as a note (nil when the body
// has no hosted tool or no such item). The gateway uses NotedMessages only
// once it knows the search runs.
type ResponsesHosted struct {
	Request       inference.Request
	Search        HostedWebSearch
	NotedMessages []inference.Message
}

// ParseOpenAIResponsesHosted is ParseOpenAIResponses that also reads the
// hosted web search tool and the noted messages from the same decode; its
// error is ParseOpenAIResponses' error.
func ParseOpenAIResponsesHosted(raw []byte) (ResponsesHosted, error) {
	req, body, err := parseOpenAIResponses(raw)
	if err != nil {
		return ResponsesHosted{}, err
	}
	out := ResponsesHosted{Request: req}
	for _, t := range body.Tools {
		if s, ok := hostedSearchOfTool(t.Type, t.Filters); ok {
			out.Search = s
			break
		}
	}
	if out.Search.Present && bytes.Contains(raw, []byte(`"web_search_call"`)) {
		if msgs, err := parseOpenAIResponsesInput(body.Input, responsesParseOptions{webSearchNotes: true}); err == nil {
			out.NotedMessages = withInstructions(msgs, body.Instructions)
		}
	}
	return out, nil
}

// trimmedNonEmpty is in with each entry trimmed and empty entries left out; nil
// when nothing is left.
func trimmedNonEmpty(in []string) []string {
	var out []string
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// WebSearchCallNote is the short note a replayed Responses web_search_call item
// becomes for a local model while the gateway runs the client's hosted web
// search: "searched for: <query>" or "opened page: <url>". The old results are
// not part of the item and are not re-run. ok is false for an item with
// neither (it stays dropped). The translate parse and the native passthrough's
// history edit both use it, so the two paths give the model the same note.
func WebSearchCallNote(item map[string]any) (string, bool) {
	action, _ := item["action"].(map[string]any)
	if q, _ := action["query"].(string); strings.TrimSpace(q) != "" {
		return "searched for: " + strings.TrimSpace(q), true
	}
	if u, _ := action["url"].(string); strings.TrimSpace(u) != "" {
		return "opened page: " + strings.TrimSpace(u), true
	}
	return "", false
}

// anthropicHostedSearchType is the Anthropic server tool of the hosted web
// search (Claude Code's WebSearch).
const anthropicHostedSearchType = "web_search_20250305"

// AnthropicHostedWebSearch reads the hosted web search tool of a Messages
// body: the first tools[] entry of type "web_search_20250305", with its
// allowed_domains, blocked_domains and max_uses. The read is tolerant: a body
// or entry that does not parse counts as no tool. compat itself always drops
// the tool from the request it parses; the gateway decides whether it runs.
func AnthropicHostedWebSearch(raw []byte) HostedWebSearch {
	var body struct {
		Tools []json.RawMessage `json:"tools"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return HostedWebSearch{}
	}
	for _, t := range body.Tools {
		var tool struct {
			Type           string   `json:"type"`
			AllowedDomains []string `json:"allowed_domains"`
			BlockedDomains []string `json:"blocked_domains"`
			MaxUses        int      `json:"max_uses"`
		}
		if json.Unmarshal(t, &tool) != nil || tool.Type != anthropicHostedSearchType {
			continue
		}
		out := HostedWebSearch{Present: true, AllowedDomains: trimmedNonEmpty(tool.AllowedDomains), BlockedDomains: trimmedNonEmpty(tool.BlockedDomains)}
		if tool.MaxUses > 0 {
			out.MaxUses = tool.MaxUses
		}
		return out
	}
	return HostedWebSearch{}
}

// ReplayedSearch is an earlier hosted search of a Messages history: the
// server_tool_use id, its query and the encrypted_content of each result of
// the matching web_search_tool_result block (one string per result).
type ReplayedSearch struct {
	ToolUseID, Query string
	Sealed           []string
}

// AnthropicReplayedSearches lists the earlier web searches a Messages body
// carries, in order. A search without a result block has no Sealed entries.
// The read is tolerant of anything it does not recognise.
func AnthropicReplayedSearches(raw []byte) []ReplayedSearch {
	var body struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return nil
	}
	c := replayedSearchCollector{at: map[string]int{}}
	for _, m := range body.Messages {
		var blocks []json.RawMessage
		if json.Unmarshal(m.Content, &blocks) != nil {
			continue
		}
		for _, b := range blocks {
			c.add(b)
		}
	}
	return c.out
}

// replayedSearchBlock is the part of a content block AnthropicReplayedSearches
// reads.
type replayedSearchBlock struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	ToolUseID string          `json:"tool_use_id"`
	Input     json.RawMessage `json:"input"`
	Content   json.RawMessage `json:"content"`
}

// replayedSearchCollector gathers the searches for AnthropicReplayedSearches;
// at maps a server_tool_use id to its index in out.
type replayedSearchCollector struct {
	out []ReplayedSearch
	at  map[string]int
}

func (c *replayedSearchCollector) add(raw json.RawMessage) {
	var blk replayedSearchBlock
	if json.Unmarshal(raw, &blk) != nil {
		return
	}
	switch blk.Type {
	case "server_tool_use":
		c.addCall(blk)
	case "web_search_tool_result":
		c.addResult(blk)
	}
}

func (c *replayedSearchCollector) addCall(blk replayedSearchBlock) {
	if blk.Name != "web_search" || blk.ID == "" {
		return
	}
	var in struct {
		Query string `json:"query"`
	}
	_ = json.Unmarshal(blk.Input, &in)
	c.at[blk.ID] = len(c.out)
	c.out = append(c.out, ReplayedSearch{ToolUseID: blk.ID, Query: in.Query})
}

func (c *replayedSearchCollector) addResult(blk replayedSearchBlock) {
	i, ok := c.at[blk.ToolUseID]
	if !ok {
		return
	}
	var results []struct {
		Encrypted string `json:"encrypted_content"`
	}
	if json.Unmarshal(blk.Content, &results) != nil {
		return
	}
	for _, r := range results {
		c.out[i].Sealed = append(c.out[i].Sealed, r.Encrypted)
	}
}

// ParseAnthropicMessagesReplaying is ParseAnthropicMessages that gives the
// earlier hosted searches of the history to the model as a web_search call and
// its result: resultText maps a server_tool_use id to the result text (empty
// or absent: an empty result). The gateway uses it only once the search runs.
func ParseAnthropicMessagesReplaying(raw []byte, resultText map[string]string) (inference.Request, error) {
	if resultText == nil {
		resultText = map[string]string{}
	}
	return parseAnthropicMessagesReplay(raw, true, resultText)
}

// replayedSearchResult is the tool message answering a replayed web_search call.
func replayedSearchResult(id, text string) inference.Message {
	return inference.Message{Role: inference.RoleTool, ToolCallID: id, Content: []inference.ContentPart{{Type: inference.ContentText, Text: text}}}
}
