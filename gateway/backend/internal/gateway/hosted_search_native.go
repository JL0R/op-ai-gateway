// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/compat"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"strconv"
	"strings"
	"time"
)

// Hosted web search on native passthrough targets (spec §15.3-§15.5, ADR-168).
// Codex and Claude Code reach most local applications through native
// passthrough (tryProxyNative), where the gateway never parses the request
// into its neutral model. There the loop of hosted_search.go (hostedSearch.run)
// is driven by raw rounds in the client's own flavor: the hosted tool in the
// raw body is replaced by the injected function tools (rewriteHostedTools),
// every round is sent upstream streaming through the relay's resolved target,
// and its events reach the client live, except what belongs to the loop:
//
//   - the injected function_call items / tool_use blocks are held back (a
//     client call is held only until it is complete, then forwarded);
//   - the round's terminal event (response.completed, message_delta +
//     message_stop) is held until the loop has decided, and the client gets
//     exactly one, carrying every round's items and the summed usage;
//   - a later round's response.created / message_start is dropped, so the
//     client sees exactly one;
//   - output indexes (Responses output_index, Messages content block index)
//     are renumbered so they rise strictly across rounds and the search items;
//   - Responses sequence numbers are renumbered likewise.
//
// The executed calls appear as the client's usual search items (the sinks of
// hosted_search_responses.go and hosted_search_messages.go, framed here). The
// next round's body is the previous one with the round's own reasoning and
// text, the calls and their results appended (appendHostedTurn). A buffered
// client request gets the same rounds, streamed upstream, and one assembled
// body. proxyNative relays round one exactly like any passthrough (its re-
// selection off a gone instance and its vendor group failover included) and
// records one usage row with every round's tokens summed.

const (
	// hostedFrameMaxBytes bounds one upstream SSE frame the loop parses; a
	// frame that grows past it without ending fails the round.
	hostedFrameMaxBytes = 8 << 20
	// hostedErrorSnippetBytes bounds what a later round's refusal contributes
	// to the log line.
	hostedErrorSnippetBytes = 2 << 10
)

// hostedNative is the hosted web search of one native passthrough relay: the
// active search and, for Messages, the result texts of the history's earlier
// searches (unsealed once the search is known to run).
type hostedNative struct {
	h      *hostedSearch
	replay map[string]string
}

// history is the hosted edit of the relay's replayed history: inactive
// (today's edit) without a search.
func (hn *hostedNative) history() hostedHistory {
	if hn == nil {
		return hostedHistory{}
	}
	return hostedHistory{active: true, replay: hn.replay}
}

// hostedSpecOf reads the hosted web search tool of a passthrough body, only
// for a token whose setting is set (every other request is not examined).
func hostedSpecOf(token auth.Token, flavor string, raw []byte) compat.HostedWebSearch {
	if token.HostedWebSearchServerID == "" {
		return compat.HostedWebSearch{}
	}
	switch flavor {
	case inference.APIFlavorOpenAIResponses:
		return compat.ResponsesHostedWebSearch(raw)
	case inference.APIFlavorAnthropicMessages:
		return compat.AnthropicHostedWebSearch(raw)
	}
	return compat.HostedWebSearch{}
}

// relayHostedNative relays pr's request to target, which passes this endpoint
// through, with the hosted web search h running (relayPassthroughTarget hands
// over when hostedSearchFor is active). Round one goes through proxyNative like
// any passthrough, so a gone instance re-selects and a vendor group limit
// fails over exactly as relayPassthroughTarget's own relay does, and only while
// that first round failed before anything was written; later rounds stay on
// the resolved target. It reports true once it relayed (it then always
// answers), and false, having written nothing, when the body's tools cannot be
// rewritten: the caller then relays the request as it would without the search.
func (s *Server) relayHostedNative(w http.ResponseWriter, r *http.Request, pr passthroughRequest, target routing.Target, h *hostedSearch) bool {
	si := extractClientSession(r.Header, pr.raw, pr.endpoint)
	h.principal.ClientName, h.principal.ClientVersion = hostedClientInfo(r, si.Source)
	h.injectTools(r.Context(), &inference.Request{Tools: rawClientTools(pr.raw, pr.apiFlavor)})
	body, err := rewriteHostedTools(pr.raw, pr.apiFlavor, h)
	if err == nil {
		body, err = forceStream(body)
	}
	if err != nil {
		slog.WarnContext(r.Context(), "hosted web search: the passthrough body could not be prepared; relaying it without the search", "api_flavor", pr.apiFlavor, "token_id", pr.token.ID, "error", err)
		return false
	}
	hn := &hostedNative{h: h}
	if pr.apiFlavor == inference.APIFlavorAnthropicMessages && (bytes.Contains(pr.raw, []byte(`"server_tool_use"`)) || bytes.Contains(pr.raw, []byte(`"web_search_tool_result"`))) {
		// Unsealed only now: the search is known to run on this target.
		hn.replay = s.replayedSearchTexts(*pr.token, compat.AnthropicReplayedSearches(pr.raw))
	}
	path, _ := passthroughModeFor(target, pr.apiFlavor)
	rel := s.passthroughRelay(w, r, pr, target, path)
	rel.upstreamBody = body
	rel.hosted = hn
	s.proxyNative(w, r, rel)
	return true
}

// rawClientTools is the named tools of a passthrough body other than the
// hosted search tool, as names only: what injectTools checks a collision
// against.
func rawClientTools(raw []byte, flavor string) []inference.Tool {
	var body struct {
		Tools []json.RawMessage `json:"tools"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return nil
	}
	var out []inference.Tool
	for _, t := range body.Tools {
		var tool struct {
			Type string `json:"type"`
			Name string `json:"name"`
		}
		if json.Unmarshal(t, &tool) != nil || tool.Name == "" || isHostedToolType(flavor, tool.Type) {
			continue
		}
		out = append(out, inference.Tool{Name: tool.Name})
	}
	return out
}

// isHostedToolType reports whether a tools[] entry type is the flavor's hosted
// web search tool.
func isHostedToolType(flavor, typ string) bool {
	switch flavor {
	case inference.APIFlavorOpenAIResponses:
		return typ == "web_search" || typ == "web_search_preview"
	case inference.APIFlavorAnthropicMessages:
		return typ == "web_search_20250305"
	}
	return false
}

// rewriteHostedTools replaces the hosted web search tool in raw's tools array
// with h's injected function tools (Responses function tools, Messages custom
// tools with an input_schema) and removes them again once the cap is reached,
// so the model must answer. Every other tool and every other field keeps its
// value byte for byte (the body is re-encoded, so key order and insignificant
// whitespace may change). A function tool of an injected name that a client
// tool already owned (a collision) is the client's and stays. A tools array
// left empty is removed with its tool_choice; a tool_choice that forces the
// hosted tool or an injected one is removed, so the model chooses freely (the
// translate path drops it the same way). It is idempotent, so it runs before
// every round.
func rewriteHostedTools(raw []byte, flavor string, h *hostedSearch) ([]byte, error) {
	top, err := decodeTopLevel(raw)
	if err != nil {
		return nil, err
	}
	var tools []json.RawMessage
	if t, ok := top["tools"]; ok && string(t) != "null" {
		if err := json.Unmarshal(t, &tools); err != nil {
			return nil, fmt.Errorf("tools: %w", err)
		}
	}
	kept := make([]json.RawMessage, 0, len(tools)+2)
	for _, t := range tools {
		var tool struct {
			Type string `json:"type"`
			Name string `json:"name"`
		}
		if json.Unmarshal(t, &tool) == nil && (isHostedToolType(flavor, tool.Type) || isInjectedToolEntry(flavor, tool.Type, tool.Name, h)) {
			continue
		}
		kept = append(kept, t)
	}
	if h.used < h.maxSearches {
		for _, name := range []string{hostedToolSearch, hostedToolOpenPage} {
			if !h.injected[name] {
				continue
			}
			def, err := marshalNoEscape(hostedToolDef(flavor, name))
			if err != nil {
				return nil, err
			}
			kept = append(kept, def)
		}
	}
	if len(kept) == 0 {
		delete(top, "tools")
		delete(top, "tool_choice")
	} else {
		arr, err := marshalNoEscape(kept)
		if err != nil {
			return nil, err
		}
		top["tools"] = arr
	}
	if tc, ok := top["tool_choice"]; ok && forcesHostedTool(flavor, tc, h) {
		delete(top, "tool_choice")
	}
	return marshalNoEscape(top)
}

// isInjectedToolEntry reports whether a tools[] entry is an injected function
// tool of h (put there by an earlier rewrite).
func isInjectedToolEntry(flavor, typ, name string, h *hostedSearch) bool {
	if !h.injected[name] {
		return false
	}
	switch flavor {
	case inference.APIFlavorOpenAIResponses:
		return typ == "function"
	case inference.APIFlavorAnthropicMessages:
		return typ == "" || typ == "custom"
	}
	return false
}

// hostedToolDef is the flavor's function tool definition of an injected tool.
func hostedToolDef(flavor, name string) map[string]any {
	desc, schema := hostedSearchDescription, hostedSearchSchema
	if name == hostedToolOpenPage {
		desc, schema = hostedOpenPageDescription, hostedOpenPageSchema
	}
	if flavor == inference.APIFlavorAnthropicMessages {
		return map[string]any{"name": name, "description": desc, "input_schema": schema}
	}
	return map[string]any{"type": "function", "name": name, "description": desc, "parameters": schema}
}

// forcesHostedTool reports whether a tool_choice value forces the hosted tool
// (Responses {"type":"web_search"}) or an injected tool by name.
func forcesHostedTool(flavor string, raw json.RawMessage, h *hostedSearch) bool {
	var tc struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if json.Unmarshal(raw, &tc) != nil {
		return false
	}
	switch flavor {
	case inference.APIFlavorOpenAIResponses:
		return isHostedToolType(flavor, tc.Type) || tc.Type == "function" && h.injected[tc.Name]
	case inference.APIFlavorAnthropicMessages:
		return tc.Type == "tool" && h.injected[tc.Name]
	}
	return false
}

// forceStream sets the body's "stream" to true: every hosted round streams
// upstream, a buffered client request too (its answer is assembled from the
// rounds). A body that already streams is returned as it is.
func forceStream(raw []byte) ([]byte, error) {
	top, err := decodeTopLevel(raw)
	if err != nil {
		return nil, err
	}
	if string(top["stream"]) == "true" {
		return raw, nil
	}
	top["stream"] = json.RawMessage("true")
	return marshalNoEscape(top)
}

// decodeTopLevel decodes a JSON object body into its members, each kept as the
// raw bytes it had.
func decodeTopLevel(raw []byte) (map[string]json.RawMessage, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, err
	}
	if top == nil {
		return nil, errors.New("the body is not a JSON object")
	}
	return top, nil
}

// appendHostedTurn appends one executed round to raw's conversation, in the
// flavor's own shape, so the model is asked again. said is the round's own
// reasoning and text as the upstream produced them (Responses output items,
// Messages content blocks); calls are the injected calls the loop executed and
// outs their results, in the same order (a missing result is empty). For
// Responses it appends said, a function_call item per call and a
// function_call_output item per result to input (a string input first becomes
// one user message item). For Messages it appends an assistant message (said,
// then a tool_use block per call) and a user message with a tool_result block
// per result. Every other field keeps its value.
func appendHostedTurn(raw []byte, flavor string, said []json.RawMessage, calls []inference.ToolCall, outs []hostedOutcome) ([]byte, error) {
	top, err := decodeTopLevel(raw)
	if err != nil {
		return nil, err
	}
	result := func(i int) string {
		if i < len(outs) {
			return outs[i].Text
		}
		return ""
	}
	switch flavor {
	case inference.APIFlavorOpenAIResponses:
		items, err := responsesInputItems(top["input"])
		if err != nil {
			return nil, err
		}
		items = append(items, said...)
		for _, c := range calls {
			args := c.Arguments
			if strings.TrimSpace(args) == "" {
				args = "{}"
			}
			if items, err = appendJSON(items, map[string]any{"type": "function_call", "call_id": c.ID, "name": c.Name, "arguments": args}); err != nil {
				return nil, err
			}
		}
		for i, c := range calls {
			if items, err = appendJSON(items, map[string]any{"type": "function_call_output", "call_id": c.ID, "output": result(i)}); err != nil {
				return nil, err
			}
		}
		if top["input"], err = marshalNoEscape(items); err != nil {
			return nil, err
		}
	case inference.APIFlavorAnthropicMessages:
		var msgs []json.RawMessage
		if err := json.Unmarshal(top["messages"], &msgs); err != nil {
			return nil, fmt.Errorf("messages: %w", err)
		}
		content := append([]json.RawMessage{}, said...)
		results := make([]json.RawMessage, 0, len(calls))
		for i, c := range calls {
			if content, err = appendJSON(content, map[string]any{"type": "tool_use", "id": c.ID, "name": c.Name, "input": toolInput(c.Arguments)}); err != nil {
				return nil, err
			}
			if results, err = appendJSON(results, map[string]any{"type": "tool_result", "tool_use_id": c.ID, "content": result(i)}); err != nil {
				return nil, err
			}
		}
		if msgs, err = appendJSON(msgs, map[string]any{"role": "assistant", "content": content}); err != nil {
			return nil, err
		}
		if msgs, err = appendJSON(msgs, map[string]any{"role": "user", "content": results}); err != nil {
			return nil, err
		}
		if top["messages"], err = marshalNoEscape(msgs); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("hosted web search: no passthrough rounds for flavor %q", flavor)
	}
	return marshalNoEscape(top)
}

// responsesInputItems is a Responses input as its items: a string input is one
// user message item.
func responsesInputItems(raw json.RawMessage) ([]json.RawMessage, error) {
	var text string
	if len(raw) > 0 && raw[0] == '"' {
		if err := json.Unmarshal(raw, &text); err != nil {
			return nil, err
		}
		item, err := marshalNoEscape(map[string]any{"type": "message", "role": "user", "content": text})
		return []json.RawMessage{item}, err
	}
	var items []json.RawMessage
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, fmt.Errorf("input: %w", err)
		}
	}
	return items, nil
}

func appendJSON(list []json.RawMessage, v any) ([]json.RawMessage, error) {
	b, err := marshalNoEscape(v)
	if err != nil {
		return nil, err
	}
	return append(list, b), nil
}

// toolInput is a tool call's arguments as the object a tool_use block carries
// ({} when they are not one).
func toolInput(arguments string) json.RawMessage {
	trimmed := bytes.TrimSpace([]byte(arguments))
	var obj map[string]json.RawMessage
	if len(trimmed) == 0 || json.Unmarshal(trimmed, &obj) != nil || obj == nil {
		return json.RawMessage("{}")
	}
	return trimmed
}

// hostedTurnOf reads the turn the loop appended to its request after a round:
// the assistant message's injected calls and, in the same order, the results
// of the tool messages that answer them.
func hostedTurnOf(added []inference.Message) ([]inference.ToolCall, []hostedOutcome) {
	var calls []inference.ToolCall
	results := map[string]string{}
	for _, m := range added {
		switch m.Role {
		case inference.RoleAssistant:
			calls = append(calls, m.ToolCalls...)
		case inference.RoleTool:
			var b strings.Builder
			for _, p := range m.Content {
				b.WriteString(p.Text)
			}
			results[m.ToolCallID] = b.String()
		}
	}
	outs := make([]hostedOutcome, len(calls))
	for i, c := range calls {
		outs[i] = hostedOutcome{Text: results[c.ID]}
	}
	return calls, outs
}

// errHostedRoundCut ends a round whose upstream stream closed without its
// terminal event.
var errHostedRoundCut = errors.New("hosted web search: the upstream round ended without its terminal event")

// errHostedRoundFailed ends a round whose upstream sent its own failure event
// (relayed to the client as it came).
var errHostedRoundFailed = errors.New("hosted web search: the upstream round failed")

// hostedRoundStatusError is a later round the upstream refused.
type hostedRoundStatusError struct {
	status int
	body   string
}

func (e *hostedRoundStatusError) Error() string {
	return fmt.Sprintf("hosted web search: a later round was refused with status %d: %s", e.status, e.body)
}

// hostedNativeRun is the hosted loop of one native passthrough relay: what
// proxyNative resolved and set up for round one, the client writer, and the
// flavor's event handling.
type hostedNativeRun struct {
	s *Server
	// ctx is the relay's upstream context (credentials, the idle watchdog or
	// the total deadline); clientCtx is the client request's own.
	ctx       context.Context
	clientCtx context.Context
	rel       nativeRelay
	hn        *hostedNative
	proxy     provider.NativeProxyClient
	class     switchTargetClass
	id        string
	copier    *nativeCopier
	watchdog  *time.Timer
	idle      time.Duration
	progress  *requestProgress
	// live is a streaming client request: events are written as they are
	// handled. A buffered one gets the assembled body at the end.
	live bool

	// body is the latest round's upstream body.
	body []byte
	// seen counts the loop request's messages already turned into body.
	seen int
	// said is the latest round's own reasoning and text (appendHostedTurn).
	said   []json.RawMessage
	rounds int
	// holding is set while the gateway runs the calls between two rounds: the
	// idle watchdog is stopped and the progress events do not re-arm it.
	holding bool
	// failure is an agent-managed target's terminal error frame of a round.
	failure *agentStreamFailure
	// status is the HTTP status written for a buffered answer (0 = none).
	status   int
	writeErr error
	f        hostedNativeFlavor
}

// hostedNativeFlavor handles one flavor's events: round frames in, client
// frames out, plus the loop's search items and the final terminal event or
// body.
type hostedNativeFlavor interface {
	beginRound(r *nativeRound)
	frame(f sseFrame) error
	searchStarted(out hostedOutcome)
	searchDone(out hostedOutcome)
	answerText(text string)
	// finish writes the one terminal event (or the assembled body) of a loop
	// that ended with final.
	finish(final provider.Response) error
	// fail ends a started stream whose loop failed after round one.
	fail(message string)
}

// nativeRound is what one round produced.
type nativeRound struct {
	text, reasoning strings.Builder
	// calls is every function call / tool_use of the round, in order.
	calls []inference.ToolCall
	said  []json.RawMessage
	// terminal is set once the round's terminal event arrived; failed when the
	// upstream's own failure event was relayed instead.
	terminal, failed bool
}

// newHostedNativeRun builds the run proxyNative starts once round one answered
// 2xx.
func newHostedNativeRun(ctx context.Context, s *Server, r *http.Request, rel nativeRelay, proxy provider.NativeProxyClient, body []byte, id string, copier *nativeCopier, watchdog *time.Timer, idle time.Duration, progress *requestProgress) *hostedNativeRun {
	run := &hostedNativeRun{
		s: s, ctx: ctx, clientCtx: r.Context(), rel: rel, hn: rel.hosted, proxy: proxy, class: switchTargetClassOf(rel.target),
		id: id, copier: copier, watchdog: watchdog, idle: idle, progress: progress, live: rel.pfReq.Stream, body: body,
	}
	if rel.pfReq.APIFlavor == inference.APIFlavorAnthropicMessages {
		run.f = &messagesNativeFlavor{run: run}
	} else {
		run.f = &responsesNativeFlavor{run: run}
	}
	return run
}

// relay runs the loop: round one is first (already answered 2xx), every later
// round is sent here. It returns the summed usage of every round and the error
// the loop ended with (nil when the client got its terminal event).
func (run *hostedNativeRun) relay(first *provider.ProxyResponse, firstBody io.Reader, firstSentAt time.Time) (inference.Usage, error) {
	h := run.hn.h
	round := func(rq *inference.Request) (provider.Response, error) {
		body, header, sentAt := firstBody, first.Header, firstSentAt
		if run.rounds > 0 {
			next, err := run.nextBody(rq)
			if err != nil {
				return provider.Response{}, err
			}
			resp, at, err := run.send(next)
			if err != nil {
				return provider.Response{}, err
			}
			defer resp.Body.Close()
			body, header, sentAt = resp.Body, resp.Header, at
		}
		run.seen = len(rq.Messages)
		run.rounds++
		nr := &nativeRound{}
		run.f.beginRound(nr)
		u, err := run.readRound(body, header, sentAt)
		run.said = nr.said
		switch {
		case err != nil:
		case nr.failed:
			err = errHostedRoundFailed
		case !nr.terminal:
			err = errHostedRoundCut
		}
		return provider.Response{Text: nr.text.String(), Reasoning: nr.reasoning.String(), ToolCalls: nr.calls, Usage: u}, err
	}
	final, err := h.run(run.ctx, run.s, inference.Request{}, round, hostedNativeSink{run: run})
	switch {
	case err == nil:
		err = run.f.finish(final)
	case run.clientCtx.Err() != nil:
		// The client went away: nothing more is written.
	case !run.live:
		// A buffered request gets the gateway's error (an upstream failure
		// event of a round, a refusal, the total timeout) instead of a body.
		slog.WarnContext(run.clientCtx, "hosted web search: the passthrough loop failed", "api_flavor", run.rel.pfReq.APIFlavor, "rounds", run.rounds, "error", err)
		run.writeError(err)
	case errors.Is(err, errHostedRoundFailed):
		// The upstream's own failure event already ended the stream.
	default:
		slog.WarnContext(run.clientCtx, "hosted web search: the passthrough loop failed", "api_flavor", run.rel.pfReq.APIFlavor, "rounds", run.rounds, "error", err)
		message := msgProviderError
		if run.ctx.Err() != nil {
			message = msgStreamIdleTimeout
		}
		run.f.fail(message)
	}
	if err == nil {
		err = run.writeErr
	}
	return final.Usage, err
}

// nextBody builds the next round's body: the turn the loop appended, the
// tools again (withdrawn once the cap is reached), and the replayed history
// edited for the target as before every round.
func (run *hostedNativeRun) nextBody(rq *inference.Request) ([]byte, error) {
	flavor := run.rel.pfReq.APIFlavor
	calls, outs := hostedTurnOf(rq.Messages[min(run.seen, len(rq.Messages)):])
	body, err := appendHostedTurn(run.body, flavor, run.said, calls, outs)
	if err != nil {
		return nil, err
	}
	if body, err = rewriteHostedTools(body, flavor, run.hn.h); err != nil {
		return nil, err
	}
	body, _, _, _ = sanitizeSwitchHistoryFor(body, flavor, run.class, run.hn.history())
	run.body = body
	return body, nil
}

// send sends a later round upstream on the relay's target, with the relay's
// upstream context (credentials, deadline, idle watchdog). The watchdog is
// armed afresh, so the round gets the whole first-byte budget. A refusal is an
// error: the client's stream has already started.
func (run *hostedNativeRun) send(body []byte) (*provider.ProxyResponse, time.Time, error) {
	run.holding = false
	if run.watchdog != nil {
		run.watchdog.Reset(run.idle)
	}
	ctx := run.ctx
	target := run.rel.target
	if target.Vendor == routing.VendorGitHubCopilot && !target.CopilotCompletions {
		ctx = withCopilotInitiator(ctx, copilotInitiatorFromBody(run.rel.pfReq.APIFlavor, body))
	}
	sentAt := time.Now()
	resp, err := run.proxy.ProxyNative(ctx, target, run.rel.path, body, jsonContentType)
	if err != nil {
		return nil, sentAt, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, hostedErrorSnippetBytes))
		_ = resp.Body.Close()
		return nil, sentAt, &hostedRoundStatusError{status: resp.StatusCode, body: string(snippet)}
	}
	return resp, sentAt, nil
}

// readRound reads one round's stream: every chunk re-arms the idle watchdog,
// passes the relay's filters (an agent-managed target's error frame, a Copilot
// target's additions), feeds the round's own usage scanner and is parsed into
// frames for the flavor. It returns the round's usage.
func (run *hostedNativeRun) readRound(body io.Reader, header http.Header, sentAt time.Time) (inference.Usage, error) {
	flavor := run.rel.pfReq.APIFlavor
	scanner := newUsageScanner(flavor, run.s.captureMaxBytes, run.progress)
	scanner.setUpstreamSentAt(sentAt)
	agentErrors := newAgentStreamErrorFilter(run.rel.target, flavor, true, run.id)
	copilot := newCopilotResponseFilter(run.rel.target.Vendor == routing.VendorGitHubCopilot, flavor, header.Get(contentTypeHeader), http.StatusOK)
	var parser sseParser
	handle := func(chunk []byte) error {
		if len(chunk) == 0 {
			return nil
		}
		scanner.feed(chunk, time.Now())
		frames, err := parser.push(chunk)
		if err != nil {
			return err
		}
		for _, f := range frames {
			if err := run.f.frame(f); err != nil {
				return err
			}
		}
		return nil
	}
	filter := func(chunk []byte) []byte {
		if agentErrors != nil {
			chunk = agentErrors.push(chunk)
		}
		if copilot != nil && len(chunk) > 0 {
			chunk = copilot.push(chunk)
		}
		return chunk
	}
	finish := func() inference.Usage {
		scanner.finish(time.Now())
		u := scanner.usage()
		if copilot != nil {
			if stated, ok := copilot.usage(); ok {
				applyCopilotStatedUsage(&u, stated, flavor)
			}
		}
		if f := agentErrors.recordedFailure(); f != nil {
			run.failure = f
		}
		return u
	}
	buf := make([]byte, 32*1024)
	for {
		n, readErr := body.Read(buf)
		if n > 0 {
			if run.watchdog != nil {
				run.watchdog.Reset(run.idle)
			}
			if err := handle(filter(buf[:n])); err != nil {
				return finish(), err
			}
		}
		if readErr == nil {
			continue
		}
		if held := agentErrors.flush(); len(held) > 0 {
			if copilot != nil {
				held = copilot.push(held)
			}
			if err := handle(held); err != nil {
				return finish(), err
			}
		}
		if copilot != nil {
			if err := handle(copilot.flush()); err != nil {
				return finish(), err
			}
		}
		for _, f := range parser.flush() {
			if err := run.f.frame(f); err != nil {
				return finish(), err
			}
		}
		if readErr != io.EOF {
			return finish(), readErr
		}
		return finish(), nil
	}
}

// hold stops the idle watchdog while the gateway runs the round's calls (they
// have their own timeouts); send arms it again.
func (run *hostedNativeRun) hold() {
	run.holding = true
	if run.watchdog != nil {
		run.watchdog.Stop()
	}
}

// write sends client bytes of a streaming answer: the write deadline is set
// and (outside a hold) the idle watchdog re-armed, as the copier does; the
// bytes are flushed and teed into the capture. A buffered answer writes
// nothing until writeBody. The first write error is kept and ends nothing by
// itself: the client's going away cancels the request.
func (run *hostedNativeRun) write(b []byte) {
	if !run.live || run.writeErr != nil {
		return
	}
	c := run.copier
	if run.watchdog != nil {
		if !run.holding {
			run.watchdog.Reset(run.idle)
		}
		_ = c.rc.SetWriteDeadline(time.Now().Add(run.idle))
	}
	n, err := c.w.Write(b)
	c.written += int64(n)
	if err != nil {
		run.writeErr = err
		return
	}
	if c.flusher != nil {
		c.flusher.Flush()
	}
	run.tee(b)
}

func (run *hostedNativeRun) tee(b []byte) {
	c := run.copier
	if c.respBuf != nil && c.respBuf.Len() <= c.capBytes {
		c.respBuf.Write(b)
	}
}

// writeBody writes the assembled body of a buffered answer.
func (run *hostedNativeRun) writeBody(v any) error {
	b, err := marshalNoEscape(v)
	if err != nil {
		run.writeError(err)
		return err
	}
	w := run.copier.w
	w.Header().Set(contentTypeHeader, jsonContentType)
	w.WriteHeader(http.StatusOK)
	run.status = http.StatusOK
	n, err := w.Write(b)
	run.copier.written += int64(n)
	run.tee(b)
	return err
}

// writeError answers a buffered request whose loop failed with the gateway's
// error.
func (run *hostedNativeRun) writeError(err error) {
	if run.status != 0 {
		return
	}
	body := writeCompletionErrorCaptured(run.copier.w, err)
	run.status = completionHTTPStatus(err)
	run.copier.written += int64(len(body))
	run.tee(body)
}

// hostedNativeSink is the loop's sink on a passthrough relay.
type hostedNativeSink struct{ run *hostedNativeRun }

func (k hostedNativeSink) roundEnd(provider.Response)      { k.run.hold() }
func (k hostedNativeSink) searchStarted(out hostedOutcome) { k.run.f.searchStarted(out) }
func (k hostedNativeSink) searchDone(out hostedOutcome)    { k.run.f.searchDone(out) }
func (k hostedNativeSink) answerText(text string)          { k.run.f.answerText(text) }

// sseFrame is one server-sent event: its event name (empty without an event
// line) and its data lines joined.
type sseFrame struct {
	event string
	data  []byte
}

// sseParser splits a byte stream into server-sent events (a blank line ends
// one; CRLF line ends are accepted; comment lines and events without data are
// skipped).
type sseParser struct{ buf []byte }

func (p *sseParser) push(chunk []byte) ([]sseFrame, error) {
	p.buf = append(p.buf, chunk...)
	var out []sseFrame
	for {
		i, n := sseFrameEnd(p.buf)
		if i < 0 {
			break
		}
		if f, ok := parseSSEFrame(p.buf[:i]); ok {
			out = append(out, f)
		}
		p.buf = p.buf[i+n:]
	}
	if len(p.buf) > hostedFrameMaxBytes {
		return out, errors.New("hosted web search: an upstream event exceeds the frame limit")
	}
	if len(p.buf) == 0 {
		p.buf = nil
	}
	return out, nil
}

// flush parses what is left when the stream ends (an event without its
// closing blank line).
func (p *sseParser) flush() []sseFrame {
	rest := p.buf
	p.buf = nil
	if f, ok := parseSSEFrame(rest); ok {
		return []sseFrame{f}
	}
	return nil
}

func sseFrameEnd(b []byte) (int, int) {
	i := bytes.Index(b, []byte("\n\n"))
	j := bytes.Index(b, []byte("\r\n\r\n"))
	switch {
	case j >= 0 && (i < 0 || j < i):
		return j, 4
	case i >= 0:
		return i, 2
	}
	return -1, 0
}

func parseSSEFrame(b []byte) (sseFrame, bool) {
	var f sseFrame
	var data [][]byte
	for _, line := range bytes.Split(b, []byte("\n")) {
		line = bytes.TrimRight(line, "\r")
		if len(line) == 0 || line[0] == ':' {
			continue
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		value = bytes.TrimPrefix(value, []byte(" "))
		switch string(field) {
		case "event":
			f.event = string(value)
		case "data":
			data = append(data, value)
		}
	}
	if data == nil {
		return f, false
	}
	f.data = bytes.Join(data, []byte("\n"))
	return f, true
}

// sseBytes is one event on the wire.
func sseBytes(event string, data []byte) []byte {
	var b bytes.Buffer
	if event != "" {
		b.WriteString("event: ")
		b.WriteString(event)
		b.WriteByte('\n')
	}
	b.WriteString("data: ")
	b.Write(data)
	b.WriteString("\n\n")
	return b.Bytes()
}

// memberString reads a JSON string member ("" when absent or not a string).
func memberString(raw json.RawMessage) string {
	var s string
	_ = json.Unmarshal(raw, &s)
	return s
}

// memberInt reads a JSON integer member.
func memberInt(raw json.RawMessage) (int, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var n int
	if json.Unmarshal(raw, &n) != nil {
		return 0, false
	}
	return n, true
}

// memberObject decodes an object member, numbers kept as json.Number (nil when
// absent or not an object).
func memberObject(raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if dec.Decode(&m) != nil {
		return nil
	}
	return m
}

// rawMembers decodes an object member into its members (nil when absent or not
// an object).
func rawMembers(raw json.RawMessage) map[string]json.RawMessage {
	var m map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &m) != nil {
		return nil
	}
	return m
}

func mustRaw(v any) json.RawMessage {
	b, err := marshalNoEscape(v)
	if err != nil {
		return json.RawMessage("null")
	}
	return b
}

// sumUsageObjects adds two rounds' usage objects as the client sees them: a
// number both carry is summed, a nested object both carry is summed member by
// member, anything else is b's (the later round's). Either may be nil.
func sumUsageObjects(a, b map[string]any) map[string]any {
	out := make(map[string]any, len(a)+len(b))
	for k, v := range a {
		out[k] = v
	}
	for k, bv := range b {
		av, ok := out[k]
		if !ok {
			out[k] = bv
			continue
		}
		switch bt := bv.(type) {
		case json.Number:
			if at, ok := av.(json.Number); ok {
				out[k] = addJSONNumbers(at, bt)
				continue
			}
		case map[string]any:
			if at, ok := av.(map[string]any); ok {
				out[k] = sumUsageObjects(at, bt)
				continue
			}
		}
		out[k] = bv
	}
	return out
}

func addJSONNumbers(a, b json.Number) json.Number {
	if x, err := a.Int64(); err == nil {
		if y, err := b.Int64(); err == nil {
			return json.Number(strconv.FormatInt(x+y, 10))
		}
	}
	x, _ := a.Float64()
	y, _ := b.Float64()
	return json.Number(strconv.FormatFloat(x+y, 'f', -1, 64))
}

// overlayObject is a with b's members laid over it (the Messages round usage:
// message_start's, then message_delta's cumulative figures).
func overlayObject(a, b map[string]any) map[string]any {
	out := make(map[string]any, len(a)+len(b))
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}
