// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package compat

import (
	"encoding/json"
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
			Type    string `json:"type"`
			Filters *struct {
				AllowedDomains []string `json:"allowed_domains"`
			} `json:"filters"`
		}
		if json.Unmarshal(t, &tool) != nil || !responsesHostedSearchTypes[tool.Type] {
			continue
		}
		out := HostedWebSearch{Present: true}
		if tool.Filters != nil {
			out.AllowedDomains = trimmedNonEmpty(tool.Filters.AllowedDomains)
		}
		return out
	}
	return HostedWebSearch{}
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

// webSearchCallNote is the short note a replayed Responses web_search_call item
// becomes for a local model while the gateway runs the client's hosted web
// search: "searched for: <query>" or "opened page: <url>". The old results are
// not part of the item and are not re-run. ok is false for an item with
// neither (it stays dropped).
func webSearchCallNote(item map[string]any) (string, bool) {
	action, _ := item["action"].(map[string]any)
	if q, _ := action["query"].(string); strings.TrimSpace(q) != "" {
		return "searched for: " + strings.TrimSpace(q), true
	}
	if u, _ := action["url"].(string); strings.TrimSpace(u) != "" {
		return "opened page: " + strings.TrimSpace(u), true
	}
	return "", false
}
