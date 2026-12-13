// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/routing"
	"strings"
	"time"
)

// CopilotUsageField is the key under which GitHub Copilot states a request's
// usage and cost: a top-level member of a non-stream JSON answer (the last one
// on an images answer) and, on a stream, a top-level member of one protocol
// event's data object -- live, message_delta on Messages and response.completed
// on Responses (where it sits on a Chat Completions stream was not observed).
// No other vendor sends it, and no client expects it.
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

// CopilotDrainTimeout bounds how long a translate scan keeps reading a Copilot
// stream past its terminal event while waiting for copilot_usage.
const CopilotDrainTimeout = 3 * time.Second

// copilotDrainDeadline is CopilotDrainTimeout; tests shorten it.
var copilotDrainDeadline = CopilotDrainTimeout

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

// ApplyTo lays the stated usage onto the wire's own. VendorCostUSD is always
// set. The token counts are taken only when the wire reported no usage at all
// (no input and no output tokens), with InputTokens OpenAI-canonical, i.e. with
// both cache buckets included; a wire that reported usage is left exactly as it
// is -- the protocol's own usage is authoritative for tokens, and adding cache
// counts to it would shrink the fresh input recordUsage derives (an Anthropic
// wire's canonical InputTokens already folds its cache counts in).
func (u CopilotUsage) ApplyTo(dst *inference.Usage) {
	cost := u.CostUSD
	dst.VendorCostUSD = &cost
	if dst.InputTokens != 0 || dst.OutputTokens != 0 {
		return
	}
	dst.InputTokens = int(u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens)
	dst.OutputTokens = int(u.OutputTokens)
	dst.CachedTokens = int(u.CacheReadTokens)
	dst.CacheWriteTokens = int(u.CacheWriteTokens)
	dst.TotalTokens = dst.InputTokens + dst.OutputTokens
}

// isCopilotTarget reports whether target is a GitHub Copilot target, the one
// kind whose answers carry copilot_usage.
func isCopilotTarget(target routing.Target) bool {
	return target.Vendor == routing.VendorGitHubCopilot
}

// MayCarryCopilotUsage is the cheap pre-check shared by every reader of
// Copilot's extras (the translate scans here, the passthrough filter in the
// gateway): false means data has no copilot_usage key, and a JSON decode can be
// skipped. A key spelled with JSON escapes is not recognized.
func MayCarryCopilotUsage(data string) bool {
	return strings.Contains(data, `"`+CopilotUsageField+`"`)
}

// copilotUsageInData reads the copilot_usage an SSE data payload carries, if any.
func copilotUsageInData(data string) (CopilotUsage, bool) {
	if !MayCarryCopilotUsage(data) {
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

// copilotStreamUsage is what a translate scan keeps of Copilot's stream extras
// (the last copilot_usage seen), and the bound on reading for it past the
// terminal event. A nil *copilotStreamUsage -- every non-Copilot stream -- makes
// every method a no-op and the scan stop at the terminal event, as always.
type copilotStreamUsage struct {
	usage CopilotUsage
	seen  bool
	// body is closed by drainTimer when the post-terminal drain outlives
	// copilotDrainDeadline, which ends the scanner's blocked Read.
	body       io.Closer
	drainTimer *time.Timer
}

// newCopilotStreamUsage answers the tracker for a Copilot target's stream read
// from body, and nil for any other target. The caller defers stop.
func newCopilotStreamUsage(target routing.Target, body io.Closer) *copilotStreamUsage {
	if !isCopilotTarget(target) {
		return nil
	}
	return &copilotStreamUsage{body: body}
}

// readOn is asked once the terminal event has been seen, before every further
// read, and reports whether to keep reading. Live, Copilot's copilot_usage rides
// inside a protocol event (Messages: message_delta, before message_stop;
// Responses: response.completed); where a Chat Completions stream states it was
// not observed, so a Copilot stream is read on past its terminal event only
// while none has been seen yet, and then for at most copilotDrainDeadline: on
// the first call a timer is armed that closes the body, so a host or proxy that
// keeps the body open delays the client's final event by no more than that. Its
// read error is the drain's end, not a failure (the answer is complete). Always
// false for a non-Copilot stream.
func (c *copilotStreamUsage) readOn() bool {
	if c == nil || c.seen {
		return false
	}
	if c.drainTimer == nil && c.body != nil {
		body := c.body
		c.drainTimer = time.AfterFunc(copilotDrainDeadline, func() { _ = body.Close() })
	}
	return true
}

// stop disarms the drain timer, if one was armed.
func (c *copilotStreamUsage) stop() {
	if c != nil && c.drainTimer != nil {
		c.drainTimer.Stop()
	}
}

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

// scanSSEData is the read loop the Anthropic and OpenAI Responses scanStream
// share: it hands each `data:` line to apply until stopped reports the stream's
// terminal event or the stream ends. A Copilot stream (copilot non-nil) is read
// on past the terminal event, observed but not applied, while
// copilotStreamUsage.readOn allows; every other stream stops at the terminal
// event. A scanner error is mapped to the canonical provider error (ErrTimeout
// when ctx's deadline elapsed, ErrUnavailable otherwise).
func scanSSEData(ctx context.Context, r io.Reader, copilot *copilotStreamUsage, stopped func() bool, apply func(data string) error) error {
	activity := StreamActivityFrom(ctx)
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		data, ok := streamLineData(strings.TrimSpace(scanner.Text()), activity)
		if !ok {
			continue
		}
		copilot.observe(data)
		done, err := scanSSEStep(data, copilot, stopped, apply)
		if err != nil {
			return err
		}
		if done {
			break
		}
	}
	// A read error after the terminal event can only come from a Copilot drain:
	// the answer is whole, and only Copilot's stated usage is lost.
	if err := scanner.Err(); err != nil && !stopped() {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return ErrTimeout
		}
		return fmt.Errorf("%w: read stream: %v", ErrUnavailable, err)
	}
	return nil
}

// scanSSEStep applies one data payload and reports whether reading is done.
func scanSSEStep(data string, copilot *copilotStreamUsage, stopped func() bool, apply func(data string) error) (done bool, err error) {
	if stopped() {
		// Only a Copilot drain reads past the terminal event; nothing after it
		// is applied.
		return !copilot.readOn(), nil
	}
	if err := apply(data); err != nil {
		return false, err
	}
	return stopped() && !copilot.readOn(), nil
}
