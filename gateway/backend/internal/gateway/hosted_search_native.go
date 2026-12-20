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
	"strings"
	"time"
)

// Hosted web search on native passthrough targets (MCP Gateway §13, ADR-168).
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
	// tools and toolChoice are the client's own tools and tool_choice as they
	// came (nil when absent): a Responses upstream echoes the request it was
	// sent, injected tools included, and the client gets its own back
	// (echoClientTools).
	tools, toolChoice json.RawMessage
}

// echoClientTools gives a Responses response object that echoes the request's
// tools and tool_choice the client's own back: the injected function tools
// never reach the client.
func (hn *hostedNative) echoClientTools(resp map[string]json.RawMessage) {
	if _, ok := resp["tools"]; ok {
		resp["tools"] = hn.tools
		if hn.tools == nil {
			resp["tools"] = json.RawMessage("[]")
		}
	}
	if _, ok := resp["tool_choice"]; ok && hn.toolChoice != nil {
		resp["tool_choice"] = hn.toolChoice
	}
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
// for a token whose setting is set and a body that names the tool at all
// (every other request is not decoded).
func hostedSpecOf(token auth.Token, flavor string, raw []byte) compat.HostedWebSearch {
	if token.HostedWebSearchServerID == "" || !bytes.Contains(raw, []byte("web_search")) {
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
	body, tools, toolChoice, err := prepareHostedBody(r.Context(), pr.raw, pr.apiFlavor, h)
	if err != nil {
		slog.WarnContext(r.Context(), "hosted web search: the passthrough body could not be prepared; relaying it without the search", "api_flavor", pr.apiFlavor, "token_id", pr.token.ID, "error", err)
		return false
	}
	hn := &hostedNative{h: h, tools: tools, toolChoice: toolChoice}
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

// prepareHostedBody prepares round one's body from the client's raw body in
// one decode: the client's named tools are what h's injected tools check a
// collision against (injectTools), the tools are rewritten (rewriteHostedTools)
// and the body is set to stream (every hosted round streams upstream, a
// buffered client request too: its answer is assembled from the rounds). It
// also answers the client's own tools and tool_choice as they came (nil when
// absent), which the upstream's echo of the request is given back in.
func prepareHostedBody(ctx context.Context, raw []byte, flavor string, h *hostedSearch) (body, tools, toolChoice json.RawMessage, err error) {
	top, err := decodeTopLevel(raw)
	if err != nil {
		return nil, nil, nil, err
	}
	entries, err := toolEntries(top)
	if err != nil {
		return nil, nil, nil, err
	}
	h.injectTools(ctx, &inference.Request{Tools: clientToolNames(entries, flavor)})
	tools, toolChoice = top["tools"], top["tool_choice"]
	if err := rewriteToolsTop(top, entries, flavor, h); err != nil {
		return nil, nil, nil, err
	}
	top["stream"] = json.RawMessage("true")
	body, err = marshalNoEscape(top)
	return body, tools, toolChoice, err
}

// toolEntries is the tools array of a decoded body, each entry as its raw
// bytes (none when absent or null).
func toolEntries(top map[string]json.RawMessage) ([]json.RawMessage, error) {
	var tools []json.RawMessage
	if t, ok := top["tools"]; ok && string(t) != "null" {
		if err := json.Unmarshal(t, &tools); err != nil {
			return nil, fmt.Errorf("tools: %w", err)
		}
	}
	return tools, nil
}

// clientToolNames is the named tools among a body's tools entries other than
// the hosted search tool, as names only: what injectTools checks a collision
// against.
func clientToolNames(entries []json.RawMessage, flavor string) []inference.Tool {
	var out []inference.Tool
	for _, t := range entries {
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
	entries, err := toolEntries(top)
	if err != nil {
		return nil, err
	}
	if err := rewriteToolsTop(top, entries, flavor, h); err != nil {
		return nil, err
	}
	return marshalNoEscape(top)
}

// rewriteToolsTop is rewriteHostedTools on a decoded body whose tools entries
// are entries.
func rewriteToolsTop(top map[string]json.RawMessage, entries []json.RawMessage, flavor string, h *hostedSearch) error {
	kept, err := appendInjectedToolDefs(clientToolEntries(entries, flavor, h), flavor, h)
	if err != nil {
		return err
	}
	if len(kept) == 0 {
		delete(top, "tools")
		delete(top, "tool_choice")
	} else {
		arr, err := marshalNoEscape(kept)
		if err != nil {
			return err
		}
		top["tools"] = arr
	}
	if tc, ok := top["tool_choice"]; ok && forcesHostedTool(flavor, tc, h) {
		delete(top, "tool_choice")
	}
	return nil
}

// clientToolEntries is the tools entries without the hosted tool and without
// the injected tools an earlier rewrite put there.
func clientToolEntries(entries []json.RawMessage, flavor string, h *hostedSearch) []json.RawMessage {
	kept := make([]json.RawMessage, 0, len(entries)+2)
	for _, t := range entries {
		var tool struct {
			Type string `json:"type"`
			Name string `json:"name"`
		}
		if json.Unmarshal(t, &tool) == nil && (isHostedToolType(flavor, tool.Type) || isInjectedToolEntry(flavor, tool.Type, tool.Name, h)) {
			continue
		}
		kept = append(kept, t)
	}
	return kept
}

// appendInjectedToolDefs adds h's injected tools' definitions, unless the
// search cap is reached (the tools are withdrawn then).
func appendInjectedToolDefs(kept []json.RawMessage, flavor string, h *hostedSearch) ([]json.RawMessage, error) {
	if h.used >= h.maxSearches {
		return kept, nil
	}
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
	return kept, nil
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

// appendHostedTurn appends one executed round to a decoded body's conversation, in the
// flavor's own shape, so the model is asked again. said is the round's own
// reasoning and text as the upstream produced them (Responses output items,
// Messages content blocks); calls are the injected calls the loop executed and
// outs their results, in the same order (a missing result is empty). For
// Responses it appends said, a function_call item per call and a
// function_call_output item per result to input (a string input first becomes
// one user message item). For Messages it appends an assistant message (said,
// then a tool_use block per call) and a user message with a tool_result block
// per result. Every other field keeps its value.
func appendHostedTurn(top map[string]json.RawMessage, flavor string, said []json.RawMessage, calls []inference.ToolCall, outs []hostedOutcome) error {
	switch flavor {
	case inference.APIFlavorOpenAIResponses:
		return appendResponsesHostedTurn(top, said, calls, outs)
	case inference.APIFlavorAnthropicMessages:
		return appendMessagesHostedTurn(top, said, calls, outs)
	default:
		return fmt.Errorf("hosted web search: no passthrough rounds for flavor %q", flavor)
	}
}

// hostedOutcomeText is the result text of call i (empty when it has none).
func hostedOutcomeText(outs []hostedOutcome, i int) string {
	if i < len(outs) {
		return outs[i].Text
	}
	return ""
}

// appendResponsesHostedTurn is appendHostedTurn for Responses.
func appendResponsesHostedTurn(top map[string]json.RawMessage, said []json.RawMessage, calls []inference.ToolCall, outs []hostedOutcome) error {
	items, err := responsesInputItems(top["input"])
	if err != nil {
		return err
	}
	items = append(items, said...)
	for _, c := range calls {
		args := c.Arguments
		if strings.TrimSpace(args) == "" {
			args = "{}"
		}
		if items, err = appendJSON(items, map[string]any{"type": "function_call", "call_id": c.ID, "name": c.Name, "arguments": args}); err != nil {
			return err
		}
	}
	for i, c := range calls {
		if items, err = appendJSON(items, map[string]any{"type": "function_call_output", "call_id": c.ID, "output": hostedOutcomeText(outs, i)}); err != nil {
			return err
		}
	}
	top["input"], err = marshalNoEscape(items)
	return err
}

// appendMessagesHostedTurn is appendHostedTurn for Messages.
func appendMessagesHostedTurn(top map[string]json.RawMessage, said []json.RawMessage, calls []inference.ToolCall, outs []hostedOutcome) error {
	var msgs []json.RawMessage
	if err := json.Unmarshal(top["messages"], &msgs); err != nil {
		return fmt.Errorf("messages: %w", err)
	}
	var err error
	content := append([]json.RawMessage{}, said...)
	results := make([]json.RawMessage, 0, len(calls))
	for i, c := range calls {
		if content, err = appendJSON(content, map[string]any{"type": "tool_use", "id": c.ID, "name": c.Name, "input": toolInput(c.Arguments)}); err != nil {
			return err
		}
		if results, err = appendJSON(results, map[string]any{"type": "tool_result", "tool_use_id": c.ID, "content": hostedOutcomeText(outs, i)}); err != nil {
			return err
		}
	}
	if msgs, err = appendJSON(msgs, map[string]any{"role": "assistant", "content": content}); err != nil {
		return err
	}
	if msgs, err = appendJSON(msgs, map[string]any{"role": "user", "content": results}); err != nil {
		return err
	}
	top["messages"], err = marshalNoEscape(msgs)
	return err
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
	searchRefused(out hostedOutcome)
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

// hostedNativeRunParams is what proxyNative set up for round one and hands to
// newHostedNativeRun.
type hostedNativeRunParams struct {
	// ctx is the relay's upstream context; r is the client request.
	ctx      context.Context
	r        *http.Request
	rel      nativeRelay
	proxy    provider.NativeProxyClient
	body     []byte
	id       string
	copier   *nativeCopier
	watchdog *time.Timer
	idle     time.Duration
	progress *requestProgress
}

// newHostedNativeRun builds the run proxyNative starts once round one answered
// 2xx.
func newHostedNativeRun(s *Server, p hostedNativeRunParams) *hostedNativeRun {
	rel := p.rel
	run := &hostedNativeRun{
		s: s, ctx: p.ctx, clientCtx: p.r.Context(), rel: rel, hn: rel.hosted, proxy: p.proxy, class: switchTargetClassOf(rel.target),
		id: p.id, copier: p.copier, watchdog: p.watchdog, idle: p.idle, progress: p.progress, live: rel.pfReq.Stream, body: p.body,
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
		// event of a round, a refusal, the total timeout) instead of a body;
		// outcome logs the failure.
		run.writeError(err)
	case errors.Is(err, errHostedRoundFailed):
		// The upstream's own failure event already ended the stream.
	default:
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

// outcome classifies the loop's end for proxyNative's usage row. It answers
// the error code of a round that failed and the error nativeTerminalStatus is
// to see -- only a failed client write, a copy error as on every relay. A
// later round's refusal is upstream.<status>, the total timeout
// provider.timeout, and an upstream failure event, a cut stream or a send
// error the gateway's code for it (completionErrorCode). A round an agent-managed
// target ended with its terminal error frame has no code here: proxyNative
// records the agent's own runtime.* code (run.failure) for it.
func (run *hostedNativeRun) outcome(err error) (string, error) {
	switch {
	case err == nil:
		return "", nil
	case run.writeErr != nil && errors.Is(err, run.writeErr),
		run.clientCtx.Err() != nil, errors.Is(run.ctx.Err(), context.Canceled):
		// A failed client write, a client gone or the idle watchdog:
		// nativeTerminalStatus records each as on every relay.
		return "", err
	case run.failure != nil && (errors.Is(err, errHostedRoundFailed) || errors.Is(err, errHostedRoundCut)):
		return "", nil
	}
	var refused *hostedRoundStatusError
	code := completionErrorCode(err)
	switch {
	case errors.As(err, &refused):
		code = fmt.Sprintf("upstream.%d", refused.status)
	case errors.Is(err, context.DeadlineExceeded):
		code = provider.ErrTimeout.Error()
	}
	slog.WarnContext(run.clientCtx, "inference native passthrough hosted web search round failed", "path", run.rel.path, "api_flavor", run.rel.pfReq.APIFlavor, "model", run.rel.pfReq.Model, "rounds", run.rounds, "code", code, "err", err)
	return code, nil
}

// nextBody builds the next round's body: the turn the loop appended, the
// tools again (withdrawn once the cap is reached), and the replayed history
// edited for the target as before every round.
func (run *hostedNativeRun) nextBody(rq *inference.Request) ([]byte, error) {
	flavor := run.rel.pfReq.APIFlavor
	calls, outs := hostedTurnOf(rq.Messages[min(run.seen, len(rq.Messages)):])
	top, err := decodeTopLevel(run.body)
	if err != nil {
		return nil, err
	}
	if err := appendHostedTurn(top, flavor, run.said, calls, outs); err != nil {
		return nil, err
	}
	entries, err := toolEntries(top)
	if err != nil {
		return nil, err
	}
	if err := rewriteToolsTop(top, entries, flavor, run.hn.h); err != nil {
		return nil, err
	}
	body, err := marshalNoEscape(top)
	if err != nil {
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
	rr := &nativeRoundReader{
		run:         run,
		flavor:      flavor,
		scanner:     newUsageScanner(flavor, run.s.captureMaxBytes, run.progress),
		agentErrors: newAgentStreamErrorFilter(run.rel.target, flavor, true, run.id),
		copilot:     newCopilotResponseFilter(run.rel.target.Vendor == routing.VendorGitHubCopilot, flavor, header.Get(contentTypeHeader), http.StatusOK),
	}
	rr.scanner.setUpstreamSentAt(sentAt)
	buf := make([]byte, 32*1024)
	for {
		n, readErr := body.Read(buf)
		if err := rr.read(buf[:n]); err != nil {
			return rr.finish(), err
		}
		if readErr == nil {
			continue
		}
		if err := rr.drain(); err != nil {
			return rr.finish(), err
		}
		if readErr != io.EOF {
			return rr.finish(), readErr
		}
		return rr.finish(), nil
	}
}

// nativeRoundReader is the state readRound keeps while it reads one round:
// the round's usage scanner, the relay's filters (nil when they do not apply)
// and the SSE parser.
type nativeRoundReader struct {
	run         *hostedNativeRun
	flavor      string
	scanner     *usageScanner
	agentErrors *agentStreamErrorFilter
	copilot     copilotResponseFilter
	parser      sseParser
}

// read handles the bytes of one body read; every non-empty read re-arms the
// idle watchdog.
func (rr *nativeRoundReader) read(chunk []byte) error {
	if len(chunk) == 0 {
		return nil
	}
	if rr.run.watchdog != nil {
		rr.run.watchdog.Reset(rr.run.idle)
	}
	return rr.handle(rr.filter(chunk))
}

// filter passes a chunk through the relay's filters.
func (rr *nativeRoundReader) filter(chunk []byte) []byte {
	if rr.agentErrors != nil {
		chunk = rr.agentErrors.push(chunk)
	}
	if rr.copilot != nil && len(chunk) > 0 {
		chunk = rr.copilot.push(chunk)
	}
	return chunk
}

// handle feeds a filtered chunk to the usage scanner and its frames to the
// flavor.
func (rr *nativeRoundReader) handle(chunk []byte) error {
	if len(chunk) == 0 {
		return nil
	}
	rr.scanner.feed(chunk, time.Now())
	frames, err := rr.parser.push(chunk)
	if err != nil {
		return err
	}
	return rr.frames(frames)
}

func (rr *nativeRoundReader) frames(frames []sseFrame) error {
	for _, f := range frames {
		if err := rr.run.f.frame(f); err != nil {
			return err
		}
	}
	return nil
}

// drain handles what the filters and the parser still hold once the body
// ended.
func (rr *nativeRoundReader) drain() error {
	if held := rr.agentErrors.flush(); len(held) > 0 {
		if rr.copilot != nil {
			held = rr.copilot.push(held)
		}
		if err := rr.handle(held); err != nil {
			return err
		}
	}
	if rr.copilot != nil {
		if err := rr.handle(rr.copilot.flush()); err != nil {
			return err
		}
	}
	return rr.frames(rr.parser.flush())
}

// finish ends the usage scan and returns the round's usage (a Copilot
// target's stated usage applied); it records an agent-managed target's
// terminal error frame on the run.
func (rr *nativeRoundReader) finish() inference.Usage {
	rr.scanner.finish(time.Now())
	u := rr.scanner.usage()
	if rr.copilot != nil {
		if stated, ok := rr.copilot.usage(); ok {
			applyCopilotStatedUsage(&u, stated, rr.flavor)
		}
	}
	if f := rr.agentErrors.recordedFailure(); f != nil {
		rr.run.failure = f
	}
	return u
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
func (k hostedNativeSink) searchRefused(out hostedOutcome) { k.run.f.searchRefused(out) }
func (k hostedNativeSink) answerText(text string)          { k.run.f.answerText(text) }
