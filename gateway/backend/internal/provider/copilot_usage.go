// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package provider

import (
	"bytes"
	"encoding/json"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/routing"
	"strings"
)

// CopilotUsageField is the key under which GitHub Copilot states a request's
// usage and cost: a top-level field of a non-stream JSON answer, and the only
// key of an extra SSE event's data object on a stream (Messages, Responses and
// Chat Completions alike). No other vendor sends it, and no client expects it.
//
// Its value, as observed live on 2026-12-13 (REVERSE-ENGINEERED / VERIFY-LIVE):
//
//	{"token_details":[{"model","token_type","token_count","batch_size","cost_per_batch"},...],
//	 "total_nano_aiu":<int>}
//
// token_type is input | cache_read | cache_write | output.
const CopilotUsageField = "copilot_usage"

// copilotNanoAIUPerUSD converts total_nano_aiu to USD: 1 AIU = 1 GitHub AI
// credit = USD 0.01, so USD = nano / 1e9 x 0.01 = nano / 1e11. One division by
// an exactly representable 1e11 rounds once, so 10 500 000 nano-AIU is exactly
// the float64 nearest 0.000105.
const copilotNanoAIUPerUSD = 1e11

// CopilotUsage is one copilot_usage object, read: the token counts its
// token_details state per token type (summed over entries; unknown types are
// ignored), and its total_nano_aiu converted to USD.
type CopilotUsage struct {
	InputTokens, OutputTokens, CacheReadTokens, CacheWriteTokens int64
	CostUSD                                                      float64
}

// ParseCopilotUsage reads a copilot_usage value. ok is false unless it is an
// object stating a non-negative numeric total_nano_aiu: without one there is no
// stated cost, and a cost must never be reported as 0 for unknown.
func ParseCopilotUsage(raw json.RawMessage) (CopilotUsage, bool) {
	var decoded struct {
		TokenDetails []struct {
			TokenType  string `json:"token_type"`
			TokenCount int64  `json:"token_count"`
		} `json:"token_details"`
		TotalNanoAIU *float64 `json:"total_nano_aiu"`
	}
	if trimmed := bytes.TrimSpace(raw); len(trimmed) == 0 || trimmed[0] != '{' {
		return CopilotUsage{}, false
	}
	if json.Unmarshal(raw, &decoded) != nil || decoded.TotalNanoAIU == nil || *decoded.TotalNanoAIU < 0 {
		return CopilotUsage{}, false
	}
	u := CopilotUsage{CostUSD: *decoded.TotalNanoAIU / copilotNanoAIUPerUSD}
	for _, d := range decoded.TokenDetails {
		switch d.TokenType {
		case "input":
			u.InputTokens += d.TokenCount
		case "output":
			u.OutputTokens += d.TokenCount
		case "cache_read":
			u.CacheReadTokens += d.TokenCount
		case "cache_write":
			u.CacheWriteTokens += d.TokenCount
		}
	}
	return u, true
}

// ApplyTo lays the stated usage onto the wire's own: VendorCostUSD is always
// set; the token counts only fill in what the wire lacks, since the protocol's
// own usage stays authoritative for tokens. A dst with no input and no output
// tokens takes all of Copilot's counts (InputTokens OpenAI-canonical, i.e. with
// both cache buckets included). Otherwise the cache counts are added only when
// the wire reported neither and they fit inside its input (input >= cached +
// written is what recordUsage's split relies on).
func (u CopilotUsage) ApplyTo(dst *inference.Usage) {
	cost := u.CostUSD
	dst.VendorCostUSD = &cost
	cache := int(u.CacheReadTokens + u.CacheWriteTokens)
	switch {
	case dst.InputTokens == 0 && dst.OutputTokens == 0:
		dst.InputTokens = int(u.InputTokens) + cache
		dst.OutputTokens = int(u.OutputTokens)
		dst.CachedTokens = int(u.CacheReadTokens)
		dst.CacheWriteTokens = int(u.CacheWriteTokens)
		dst.TotalTokens = dst.InputTokens + dst.OutputTokens
	case dst.CachedTokens == 0 && dst.CacheWriteTokens == 0 && cache > 0 && cache <= dst.InputTokens:
		dst.CachedTokens = int(u.CacheReadTokens)
		dst.CacheWriteTokens = int(u.CacheWriteTokens)
	}
}

// isCopilotTarget reports whether target is a GitHub Copilot target, the one
// kind whose answers carry copilot_usage.
func isCopilotTarget(target routing.Target) bool {
	return target.Vendor == routing.VendorGitHubCopilot
}

// copilotUsageInData reads the copilot_usage an SSE data payload carries, if any.
// The substring test keeps every other event from a second JSON decode.
func copilotUsageInData(data string) (CopilotUsage, bool) {
	if !strings.Contains(data, `"`+CopilotUsageField+`"`) {
		return CopilotUsage{}, false
	}
	return copilotUsageInBody([]byte(data))
}

// copilotUsageInBody reads the top-level copilot_usage of a JSON object body.
func copilotUsageInBody(body []byte) (CopilotUsage, bool) {
	var probe map[string]json.RawMessage
	if json.Unmarshal(body, &probe) != nil {
		return CopilotUsage{}, false
	}
	raw, ok := probe[CopilotUsageField]
	if !ok {
		return CopilotUsage{}, false
	}
	return ParseCopilotUsage(raw)
}

// applyCopilotBodyUsage lays a non-stream body's copilot_usage onto dst for a
// Copilot target; a no-op for every other target or a body without one.
func applyCopilotBodyUsage(target routing.Target, body []byte, dst *inference.Usage) {
	if !isCopilotTarget(target) {
		return
	}
	if cu, ok := copilotUsageInBody(body); ok {
		cu.ApplyTo(dst)
	}
}

// copilotStreamUsage is what a translate scan keeps of Copilot's stream extras:
// the last copilot_usage seen. Its zero value holds none.
type copilotStreamUsage struct {
	usage CopilotUsage
	seen  bool
}

// newCopilotStreamUsage answers the tracker for a Copilot target's stream, and
// nil (every method a no-op) for any other target.
func newCopilotStreamUsage(target routing.Target) *copilotStreamUsage {
	if !isCopilotTarget(target) {
		return nil
	}
	return &copilotStreamUsage{}
}

// drains reports whether the scan must read on past the protocol's terminal
// event to the end of the body: only a Copilot stream, whose copilot_usage
// event may follow it.
func (c *copilotStreamUsage) drains() bool { return c != nil }

// observe records the copilot_usage data carries, if any.
func (c *copilotStreamUsage) observe(data string) {
	if c == nil {
		return
	}
	if cu, ok := copilotUsageInData(data); ok {
		c.usage, c.seen = cu, true
	}
}

// completed answers the Completed event's usage: wire (nil when the wire
// reported none) with the stated usage laid over it, or wire unchanged when
// none was seen.
func (c *copilotStreamUsage) completed(wire *inference.Usage) *inference.Usage {
	if c == nil || !c.seen {
		return wire
	}
	var u inference.Usage
	if wire != nil {
		u = *wire
	}
	c.usage.ApplyTo(&u)
	return &u
}
