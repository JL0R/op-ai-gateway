// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/imagewire"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/portal"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// The tool loop of the portal chat (docs/architecture/cross-cutting/mcp-gateway.md,
// "Tool calling in the portal chat: the loop and approval"). A text run whose
// chat selects MCP servers offers their tools to the model; when the model
// answers with tool calls the executor runs them in-process through mcpgw
// (endpoint "chat", the /mcp grant checks, rate limits and call records),
// hands the results back and asks again, checkpointing every round into the
// chat document. Calls on a server whose approval is required (and the chat's
// tools_always_allow is off) end the run as awaiting_approval; an approval
// answer starts a continuation run (chat_approval_endpoints.go).

const (
	// chatMaxToolRounds and chatMaxToolCalls bound one assistant answer: at
	// either limit the tools are withdrawn for a final round.
	chatMaxToolRounds = 20
	chatMaxToolCalls  = 50
	// runStatusAwaitingApproval is the terminal status of a run that stopped at
	// calls needing approval; it is the stored message status too.
	runStatusAwaitingApproval = "awaiting_approval"
	// chatToolEventMaxChars cuts a result's text on the tool_result event.
	chatToolEventMaxChars = 2_000
	// The tool errors the loop answers itself, without calling a server.
	toolErrCallLimit        = "tool_call_limit"
	toolErrInvalidArguments = "invalid_arguments"
	toolErrUnknownTool      = "unknown_tool"
	toolErrUpstream         = "upstream_error"
	// toolCanceled is the error text and the stored outcome of a call the run's
	// cancel (the user's Stop, a chat delete) cut short or never reached.
	toolCanceled = "canceled"
)

// runToolCall is the call of a tool_call event.
type runToolCall struct {
	ID         string          `json:"id"`
	ServerSlug string          `json:"server_slug"`
	Tool       string          `json:"tool"`
	Arguments  json.RawMessage `json:"arguments"`
}

// needsApproval reports whether a call of t with args waits for the user: the
// tool's approval is required, or its save_to needs one (mcpgw.SaveToApproval
// against tools, the run's tools: under the files rules a save follows the
// files server's write approval), and the chat does not always allow.
func needsApproval(t mcpgw.NamedTool, args json.RawMessage, tools []mcpgw.NamedTool, alwaysAllow bool) bool {
	if alwaysAllow {
		return false
	}
	return t.Approval == mcpconf.ApprovalRequired || mcpgw.SaveToApproval(args, t.SaveTo, tools) == mcpconf.ApprovalRequired
}

// chatPrincipal is the MCP principal of a chat run, and a bound on the servers
// it may use. The caller is who started the run (or answered its approvals).
// The full grant belongs to an interactive session caller only (no token id):
// a bearer-token caller acts as its own token, so its mcp_access and selection
// apply as on /mcp. A chat's run-as token is the principal when one is set; a
// bearer caller then also bounds it by the caller's own effective set (bound
// non-nil, possibly empty), so a run never reaches a server the calling token
// could not. bound nil means no bound beyond the principal's own. A run-as
// token that is no longer usable is an error.
func (s *Server) chatPrincipal(ctx context.Context, caller auth.Token, settings portal.ChatRunSettings) (p mcpgw.Principal, bound []string, err error) {
	session := caller.ID == ""
	id := strings.TrimSpace(settings.RunAsTokenID)
	if id == "" {
		return mcpgw.Principal{Token: portalChatToken(caller, isPortalChatCaller(caller)), FullGrant: session}, nil, nil
	}
	runAs, err := s.Portal.AuthorizeRunAsToken(ctx, caller, id)
	if err != nil {
		return mcpgw.Principal{}, nil, err
	}
	if session {
		return mcpgw.Principal{Token: portalChatToken(runAs, true)}, nil, nil
	}
	own, err := s.mcpDirectory.McpEffectiveServers(ctx, caller, false)
	if err != nil {
		return mcpgw.Principal{}, nil, err
	}
	bound = make([]string, 0, len(own))
	for _, srv := range own {
		bound = append(bound, srv.ID)
	}
	return mcpgw.Principal{Token: portalChatToken(runAs, caller.PortalChat)}, bound, nil
}

// chatSelection is a chat's server selection as ListTools takes it: trimmed,
// without duplicates and without the all-servers wildcard (a chat names its
// servers). Empty means no tools.
func chatSelection(ids []string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id != "" && id != mcpgw.AllServers && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// chatRunTools is the principal of a chat run and the tools of its selection
// that principal may call now (within the caller's bound, see chatPrincipal).
// Without the MCP core, a selection, or a usable principal, or when listing
// fails, there are no tools.
func (s *Server) chatRunTools(ctx context.Context, caller auth.Token, settings portal.ChatRunSettings) (mcpgw.Principal, []mcpgw.NamedTool) {
	ids := chatSelection(settings.McpServerIDs)
	if s.mcp == nil || s.mcpDirectory == nil || len(ids) == 0 {
		return mcpgw.Principal{}, nil
	}
	p, bound, err := s.chatPrincipal(ctx, caller, settings)
	if err != nil {
		slog.WarnContext(ctx, "chat run: the run's principal cannot use tools", "error", err)
		return mcpgw.Principal{}, nil
	}
	if bound != nil {
		ids = slices.DeleteFunc(ids, func(id string) bool { return !slices.Contains(bound, id) })
		if len(ids) == 0 {
			return p, nil
		}
	}
	tools, err := s.mcp.ListTools(ctx, p, ids)
	if err != nil {
		slog.WarnContext(ctx, "chat run: listing the chat's tools failed", "error", err)
		return p, nil
	}
	return p, tools
}

// chatCompletionsTools renders tools as Chat Completions function tools.
func chatCompletionsTools(tools []mcpgw.NamedTool) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		params := t.Tool.InputSchema
		if len(bytes.TrimSpace(params)) == 0 {
			params = json.RawMessage(`{"type":"object"}`)
		}
		out = append(out, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        t.Name,
				"description": t.Tool.Description,
				"parameters":  params,
			},
		})
	}
	return out
}

// toolLoop is one tool run in progress.
type toolLoop struct {
	s           *Server
	owner       auth.Token
	run         *ChatRun
	prep        PrepareRunResult
	principal   mcpgw.Principal
	byName      map[string]mcpgw.NamedTool // the selection's tools the principal may call
	listed      []mcpgw.NamedTool          // the same tools, in list order
	offered     []mcpgw.NamedTool          // what the model is offered (none for a model without tool support)
	vision      bool
	alwaysAllow bool
	history     []portal.ChatAPIMessage
	calls       int // calls answered in this answer (run or answered locally)
	// binaryLeft is what chatRunBinaryBudget has left for this run's binary
	// tool results (storedToolResult); calls run one at a time.
	binaryLeft int64

	mu     sync.Mutex // guards rounds against the checkpoint goroutine
	rounds []portal.ToolRound

	ckMu sync.Mutex // serializes checkpoint writes
	stop func()
}

// executeToolRun runs the tool loop for a text run with a server selection,
// or for an approval's continuation. A fresh run with nothing to offer (no
// selection, no usable tools, or a model whose listing reports no tool
// support) is the plain text run: ListTools is not even asked for an empty
// selection.
func (s *Server) executeToolRun(ctx context.Context, owner auth.Token, run *ChatRun, prep PrepareRunResult) {
	cont := prep.Continuation
	if cont == nil && len(chatSelection(prep.Settings.McpServerIDs)) == 0 {
		s.executeTextRun(ctx, owner, run, prep)
		return
	}
	l := &toolLoop{
		s: s, owner: owner, run: run, prep: prep, alwaysAllow: prep.Settings.AlwaysAllowsTools(),
		byName: map[string]mcpgw.NamedTool{}, binaryLeft: chatRunBinaryBudget,
	}
	var tools []mcpgw.NamedTool
	l.principal, tools = s.chatRunTools(ctx, owner, prep.Settings)
	l.listed = tools
	for _, t := range tools {
		l.byName[t.Name] = t
	}
	vision, capable := s.Portal.ChatModelSupport(ctx, owner, prep.Settings)
	if cont != nil {
		vision = cont.ModelHasVision
	}
	l.vision = vision
	if capable {
		l.offered = tools
	}
	if cont == nil && len(l.offered) == 0 {
		prep.Tools = nil
		s.executeTextRun(ctx, owner, run, prep)
		return
	}
	l.history = slices.Clone(prep.History)
	var pending []string
	if cont != nil {
		pending = l.restoreRounds(cont.Rounds)
	}
	l.stop = l.startCheckpoints()
	if cont != nil && !l.resume(ctx, pending, cont.Allowed) {
		return
	}
	l.loop(ctx)
}

// restoreRounds takes over a continuation's rounds and returns the ids its
// last round waited on. The claim took the waiting ids off the document; the
// loop holds them here, so no checkpoint writes them back while they are
// answered.
func (l *toolLoop) restoreRounds(rounds []portal.ToolRound) (pending []string) {
	if len(rounds) == 0 {
		return nil
	}
	l.rounds = cloneRounds(rounds)
	last := &l.rounds[len(l.rounds)-1]
	pending, last.PendingApproval = last.PendingApproval, nil
	for _, r := range l.rounds {
		l.calls += len(r.ToolResults)
	}
	return pending
}

// resume answers a continuation's pending calls and appends the restored
// rounds to the history. It reports false when the run already finished.
func (l *toolLoop) resume(ctx context.Context, pending []string, allowed map[string]bool) bool {
	if !l.resolvePending(ctx, pending, allowed) {
		l.finishCtx(ctx)
		return false
	}
	rh, err := l.s.Portal.ToolRoundsHistory(ctx, l.run.ChatID, l.roundsSnapshot(), l.vision)
	if err != nil {
		l.finish("error", err.Error())
		return false
	}
	l.history = append(l.history, rh...)
	return true
}

// loop asks the model round after round until it answers without calls, a
// round waits for approval, or the run ends otherwise.
func (l *toolLoop) loop(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			l.finishCtx(ctx)
			return
		}
		withTools := len(l.offered) > 0 && l.roundCount() < chatMaxToolRounds && l.calls < chatMaxToolCalls
		l.run.resetBuffers()
		calls, status, errMsg := l.stream(ctx, withTools)
		if status != "completed" {
			l.finish(status, errMsg)
			return
		}
		if len(calls) == 0 || !withTools {
			l.finish("completed", "")
			return
		}
		names := l.beginRound(calls)
		pending := l.executeRound(ctx, names)
		if ctx.Err() != nil {
			l.finishCtx(ctx)
			return
		}
		if len(pending) > 0 {
			l.mu.Lock()
			l.rounds[len(l.rounds)-1].PendingApproval = pending
			l.mu.Unlock()
			l.finish(runStatusAwaitingApproval, "")
			return
		}
		l.checkpoint()
		rounds := l.roundsSnapshot()
		rh, err := l.s.Portal.ToolRoundsHistory(ctx, l.run.ChatID, rounds[len(rounds)-1:], l.vision)
		if err != nil {
			l.finish("error", err.Error())
			return
		}
		l.history = append(l.history, rh...)
	}
}

// streamedCall is one tool call assembled from the stream's deltas.
type streamedCall struct {
	id, name string
	args     strings.Builder
}

// stream makes one round's request (with the offered tools when withTools)
// and reads its stream: text and reasoning fill the run's buffers as for a
// plain run, tool_calls deltas are assembled by index. status is "completed"
// or the run's terminal status.
func (l *toolLoop) stream(ctx context.Context, withTools bool) (calls []*streamedCall, status, errMsg string) {
	resp, status, errMsg := l.openRoundStream(ctx, withTools)
	if resp == nil {
		return nil, status, errMsg
	}
	defer resp.Body.Close()
	return l.readRoundStream(ctx, resp.Body)
}

// openRoundStream sends one round's request. It returns the response of a
// 200 answer, or a nil response with the run's terminal status and message.
func (l *toolLoop) openRoundStream(ctx context.Context, withTools bool) (resp *http.Response, status, errMsg string) {
	prep := l.prep
	prep.History = l.history
	prep.Tools = nil
	if withTools {
		prep.Tools = l.offered
	}
	body, err := buildChatCompletionsBody(prep)
	if err != nil {
		return nil, "error", err.Error()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, l.s.selfBaseURL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, "error", err.Error()
	}
	l.s.setRunLoopbackHeaders(req, l.owner, l.run, prep)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		status, errMsg = runStreamReadFailure(ctx, err)
		return nil, status, errMsg
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, int64(l.s.captureMaxBytes)))
		return nil, "error", imagewire.UpstreamErrorCode(b, resp.Status)
	}
	return resp, "completed", ""
}

// readRoundStream reads a round's SSE body: text and reasoning fill the run's
// buffers, tool_calls deltas are assembled by index, and the calls come back
// in index order.
func (l *toolLoop) readRoundStream(ctx context.Context, body io.Reader) (calls []*streamedCall, status, errMsg string) {
	timings := runStreamTimings{start: time.Now()}
	assembled := callAssembler{}
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	status = "completed"
	done := false
	for !done && scanner.Scan() {
		ev, kind := parseChatSSELine(scanner.Text())
		switch kind {
		case sseDone:
			done = true
		case sseError:
			status, errMsg, done = "error", ev.ErrMsg, true
		case sseDelta:
			assembled.add(ev.ToolCalls)
			if ev.Content != "" || ev.Reasoning != "" {
				timings.observeDelta(l.run, ev)
			}
		case sseUsage:
			timings.outputTokens = ev.OutputTokens
		}
	}
	if status == "completed" {
		if err := scanner.Err(); err != nil {
			status, errMsg = runStreamReadFailure(ctx, err)
		}
	}
	timings.recordFinalRates(l.run)
	return assembled.ordered(), status, errMsg
}

// callAssembler assembles a stream's tool_calls deltas by index: the opening
// delta carries the id and the name, later ones append argument text.
type callAssembler map[int]*streamedCall

// add folds one chunk's deltas into their calls.
func (a callAssembler) add(deltas []sseToolCallDelta) {
	for _, d := range deltas {
		c := a[d.Index]
		if c == nil {
			c = &streamedCall{}
			a[d.Index] = c
		}
		if d.ID != "" {
			c.id = d.ID
		}
		if d.Name != "" {
			c.name = d.Name
		}
		c.args.WriteString(d.Arguments)
	}
}

// ordered returns the assembled calls in index order (nil for none).
func (a callAssembler) ordered() []*streamedCall {
	indexes := make([]int, 0, len(a))
	for i := range a {
		indexes = append(indexes, i)
	}
	sort.Ints(indexes)
	var calls []*streamedCall
	for _, i := range indexes {
		calls = append(calls, a[i])
	}
	return calls
}

// beginRound turns the streamed calls into a new round: the round takes the
// buffered text (the buffers start empty again), each call gets an id of the
// gateway's own (the upstream's ids repeat across rounds) and a tool_call
// event. It returns the calls' aggregate names, in order.
func (l *toolLoop) beginRound(calls []*streamedCall) []string {
	reasoning, content := l.run.buffered()
	l.run.resetBuffers()
	round := portal.ToolRound{Content: content, Reasoning: reasoning}
	names := make([]string, 0, len(calls))
	for _, c := range calls {
		slug, tool := "", c.name
		if t, ok := l.byName[c.name]; ok {
			slug, tool = t.ServerSlug, t.Tool.Name
		} else if sl, tl, ok := mcpgw.SplitName(c.name); ok {
			slug, tool = sl, tl
		}
		args, _ := toolArguments(c.args.String())
		call := portal.StoredToolCall{ID: "call_" + compactHex(12), ServerSlug: slug, Tool: tool, Arguments: args}
		round.ToolCalls = append(round.ToolCalls, call)
		names = append(names, c.name)
		l.run.publishEvent(runEvent{Event: "tool_call", Type: "tool_call", Call: &runToolCall{ID: call.ID, ServerSlug: slug, Tool: tool, Arguments: args}})
	}
	l.mu.Lock()
	l.rounds = append(l.rounds, round)
	l.mu.Unlock()
	return names
}

// toolArguments is a call's arguments as stored: {} for none, the object as
// it came, and anything that is not a JSON object as a JSON string (ok false:
// the call is answered invalid_arguments, not run).
func toolArguments(raw string) (json.RawMessage, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return json.RawMessage("{}"), true
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal([]byte(trimmed), &obj) == nil && obj != nil {
		return json.RawMessage(trimmed), true
	}
	b, _ := json.Marshal(raw)
	return b, false
}

// executeRound answers the last round's calls in order: unknown names and bad
// arguments get a tool error (and a call record), a call over chatMaxToolCalls
// is answered tool_call_limit, calls needing approval are returned as pending
// (each holds its place in the budget, so an approval is never asked for a
// call that could only be refused), and auto calls run. It stops at a
// cancelled context, leaving the rest to finishCtx.
func (l *toolLoop) executeRound(ctx context.Context, names []string) (pending []string) {
	l.mu.Lock()
	calls := slices.Clone(l.rounds[len(l.rounds)-1].ToolCalls)
	l.mu.Unlock()
	for i, call := range calls {
		if ctx.Err() != nil {
			return pending
		}
		t, known := l.byName[names[i]]
		_, validArgs := toolArguments(string(call.Arguments))
		var res portal.StoredToolResult
		switch {
		case !known:
			res = l.refuseLocal(ctx, call.ID, names[i])
		case !validArgs:
			l.recordLocal(ctx, names[i], mcpgw.OutcomeToolError, toolErrInvalidArguments)
			res = toolErrorResult(call.ID, toolErrInvalidArguments, "the arguments must be a JSON object", mcpgw.OutcomeToolError)
		case l.calls+len(pending) >= chatMaxToolCalls:
			res = toolErrorResult(call.ID, toolErrCallLimit, "", mcpgw.OutcomeToolError)
		case needsApproval(t, call.Arguments, l.listed, l.alwaysAllow):
			pending = append(pending, call.ID)
			continue
		default:
			res = l.callTool(ctx, call.ID, names[i], call.Arguments)
		}
		l.addResult(res)
	}
	return pending
}

// refuseLocal answers a call of a tool the run cannot offer (a name the model
// made up, or one outside the caller's set) as /mcp refuses it: the
// unknown-tool error, with a refused call record.
func (l *toolLoop) refuseLocal(ctx context.Context, id, name string) portal.StoredToolResult {
	l.recordLocal(ctx, name, mcpgw.OutcomeRefused, toolErrUnknownTool)
	return toolErrorResult(id, toolErrUnknownTool, name, mcpgw.OutcomeRefused)
}

// recordLocal leaves the call record of a call the loop answered itself. A run
// without a principal (its run-as token stopped authorizing) has no one to
// record it for.
func (l *toolLoop) recordLocal(ctx context.Context, name, outcome, code string) {
	if l.principal.Token.UserID == "" && !l.principal.Token.IsService() {
		return
	}
	l.s.mcp.RecordLocalCall(ctx, l.principal, mcpgw.EndpointChat, name, outcome, code)
}

// resolvePending answers the calls the last round waited for, as the user
// decided: allowed ones run (their place in the call budget was held when
// they were parked), denied ones get the tool error denied_by_user, and a call
// the answering caller cannot reach is refused. It returns false when the run
// was cancelled meanwhile; finishCtx answers what is left.
func (l *toolLoop) resolvePending(ctx context.Context, pending []string, allowed map[string]bool) bool {
	if len(l.rounds) == 0 {
		return ctx.Err() == nil
	}
	l.mu.Lock()
	calls := slices.Clone(l.rounds[len(l.rounds)-1].ToolCalls)
	l.mu.Unlock()
	for _, call := range calls {
		if !slices.Contains(pending, call.ID) {
			continue
		}
		if ctx.Err() != nil {
			return false
		}
		name, _ := mcpgw.PrefixName(call.ServerSlug, call.Tool)
		var res portal.StoredToolResult
		_, known := l.byName[name]
		switch {
		case !allowed[call.ID]:
			res = toolErrorResult(call.ID, portal.ToolDeniedByUser, "", mcpgw.OutcomeToolError)
		case !known:
			res = l.refuseLocal(ctx, call.ID, name)
		default:
			res = l.callTool(ctx, call.ID, name, call.Arguments)
		}
		l.addResult(res)
	}
	l.checkpoint()
	return ctx.Err() == nil
}

// callTool runs one call in-process. A call the run's cancel cut short is
// answered canceled, not as a failure of the server.
func (l *toolLoop) callTool(ctx context.Context, id, name string, args json.RawMessage) portal.StoredToolResult {
	res, err := l.s.mcp.CallTool(mcpgw.WithChatID(ctx, l.run.ChatID), l.principal, mcpgw.EndpointChat, name, args)
	if ctx.Err() != nil && (err != nil || res.IsError) {
		return toolErrorResult(id, toolCanceled, "", toolCanceled)
	}
	if err != nil {
		slog.WarnContext(ctx, "chat run: a tool call failed", "tool", name, "error", err)
		return toolErrorResult(id, toolErrUpstream, "", mcpgw.OutcomeUpstreamError)
	}
	return storedToolResult(id, res, &l.binaryLeft)
}

// addResult appends a result to the last round, counts it against the call
// budget and announces it.
func (l *toolLoop) addResult(res portal.StoredToolResult) {
	l.mu.Lock()
	r := &l.rounds[len(l.rounds)-1]
	r.ToolResults = append(r.ToolResults, res)
	l.calls++
	l.mu.Unlock()
	l.run.publishEvent(runEvent{
		Event: "tool_result", Type: "tool_result", CallID: res.ToolCallID, Outcome: res.Outcome,
		Content: portal.CutToolText(toolResultText(res.Content), chatToolEventMaxChars),
	})
}

// toolErrorResult is a tool error the loop answers: "<code>" or "<code>: <detail>".
func toolErrorResult(id, code, detail, outcome string) portal.StoredToolResult {
	text := code
	if detail != "" {
		text = code + ": " + detail
	}
	return portal.StoredToolResult{ToolCallID: id, Content: toolPartsJSON([]map[string]any{textPart(text)}), Outcome: outcome}
}

func textPart(text string) map[string]any { return map[string]any{"type": "text", "text": text} }

func toolPartsJSON(parts []map[string]any) json.RawMessage {
	b, _ := json.Marshal(parts)
	return b
}

// chatRunBinaryBudget bounds the decoded binary bytes (images, audio, binary
// resources) the tool results of one chat run may hold: each is kept in the
// loop's rounds as a base64 data URL until the round's checkpoint stores it,
// and a run may make chatMaxToolCalls calls, mostly in one round. Past it a
// binary part becomes the too-large note before it is encoded, and the run
// goes on. A variable so tests can lower it.
var chatRunBinaryBudget int64 = 64 << 20

// storedToolResult turns an MCP result into the document's parts: text as
// text, an image as an image_url data url (the chat blob store takes it at
// the checkpoint), a textual resource as text (an empty one as empty text),
// and audio or a binary resource as a file part (a data url, name and media
// type; the checkpoint stores the bytes as a chat blob and the model sees a
// reference line). budget, when not nil, is what the run's
// chatRunBinaryBudget has left: each binary part is counted against it, and
// one that no longer fits is "[image omitted: too large]" or
// "[file omitted: too large]" instead, never encoded.
func storedToolResult(id string, res mcpgw.Result, budget *int64) portal.StoredToolResult {
	b := binaryBudget{left: budget}
	parts := make([]map[string]any, 0, len(res.Content))
	for _, c := range res.Content {
		if part, ok := storedToolPart(c, b); ok {
			parts = append(parts, part)
		}
	}
	return portal.StoredToolResult{ToolCallID: id, Content: toolPartsJSON(parts), Outcome: toolOutcome(res)}
}

// binaryBudget is what a run's chatRunBinaryBudget has left (nil: unbounded).
type binaryBudget struct{ left *int64 }

// fits counts data against the budget and reports whether it fit; data that
// does not fit is not counted.
func (b binaryBudget) fits(data []byte) bool {
	if b.left == nil {
		return true
	}
	if int64(len(data)) > *b.left {
		return false
	}
	*b.left -= int64(len(data))
	return true
}

// storedToolPart is the document part of one MCP content block (see
// storedToolResult), and false for a block of a type the document keeps
// nothing of.
func storedToolPart(c mcpgw.Content, b binaryBudget) (map[string]any, bool) {
	switch c.Type {
	case "text":
		return textPart(c.Text), true
	case "image":
		if !b.fits(c.Data) {
			return textPart(toolImageTooLargeNote), true
		}
		url := "data:" + c.MimeType + ";base64," + base64.StdEncoding.EncodeToString(c.Data)
		return map[string]any{"type": "image_url", "image_url": map[string]string{"url": url}}, true
	case "resource":
		return storedResourcePart(c, b), true
	case "resource_link":
		return textPart(strings.TrimSpace("[resource link: "+c.Text+" "+c.URI) + "]"), true
	case "audio":
		if !b.fits(c.Data) {
			return textPart(portal.ToolFileTooLargeNote), true
		}
		return binaryToolPart(c), true
	}
	return nil, false
}

// storedResourcePart is the part of an embedded resource: its text, an empty
// text for an empty text resource (not a missing file), the too-large note
// past the budget, else the file part.
func storedResourcePart(c mcpgw.Content, b binaryBudget) map[string]any {
	switch {
	case c.Text != "":
		return textPart(c.Text)
	case len(c.Data) == 0 && strings.HasPrefix(mcpgw.FileMediaType(c.MimeType), "text/"):
		return textPart("")
	case !b.fits(c.Data):
		return textPart(portal.ToolFileTooLargeNote)
	}
	return binaryToolPart(c)
}

// toolImageTooLargeNote replaces a tool image past the run's binary budget,
// the note the chat blob store's vetting gives an image over its cap.
const toolImageTooLargeNote = "[image omitted: too large]"

// binaryToolPart is the part for binary MCP content: a file, or a short note
// when it carries no bytes, so a result of such parts never reads as empty.
func binaryToolPart(c mcpgw.Content) map[string]any {
	if len(c.Data) == 0 {
		return textPart("[empty file omitted]")
	}
	return fileToolPart(c)
}

// fileToolPart is the document's file part for binary MCP content.
func fileToolPart(c mcpgw.Content) map[string]any {
	mt := mcpgw.FileMediaType(c.MimeType)
	return map[string]any{"type": "file", "file": map[string]any{
		"url":       "data:" + mt + ";base64," + base64.StdEncoding.EncodeToString(c.Data),
		"name":      mcpgw.FileName(c),
		"mime_type": mt,
		"size":      len(c.Data),
	}}
}

// toolOutcome is the outcome word of a result, as its call record has it.
func toolOutcome(res mcpgw.Result) string {
	if !res.IsError {
		return mcpgw.OutcomeOK
	}
	switch res.ErrorCode {
	case toolErrUnknownTool:
		return mcpgw.OutcomeRefused
	case "rate_limited":
		return mcpgw.OutcomeRateLimited
	case toolErrUpstream:
		return mcpgw.OutcomeUpstreamError
	}
	return mcpgw.OutcomeToolError
}

// toolResultText is the text of a result's parts for the tool_result event,
// an image as "[image]" and a file as "[file <name>]".
func toolResultText(content json.RawMessage) string {
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
		File struct {
			Name string `json:"name"`
		} `json:"file"`
	}
	_ = json.Unmarshal(content, &parts)
	texts := make([]string, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case "text":
			texts = append(texts, p.Text)
		case "file":
			texts = append(texts, "[file "+p.File.Name+"]")
		default:
			texts = append(texts, "[image]")
		}
	}
	return strings.Join(texts, "\n")
}

func (l *toolLoop) roundCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.rounds)
}

func (l *toolLoop) roundsSnapshot() []portal.ToolRound {
	l.mu.Lock()
	defer l.mu.Unlock()
	return cloneRounds(l.rounds)
}

// cloneRounds copies rounds deep enough that appending to a copy's slices
// never touches the original.
func cloneRounds(rounds []portal.ToolRound) []portal.ToolRound {
	out := make([]portal.ToolRound, len(rounds))
	for i, r := range rounds {
		r.ToolCalls = slices.Clone(r.ToolCalls)
		r.ToolResults = slices.Clone(r.ToolResults)
		r.PendingApproval = slices.Clone(r.PendingApproval)
		out[i] = r
	}
	return out
}

// checkpoint writes the answer so far (its rounds and the text of the round in
// progress) as the chat's pending trailing turn, bounded like every run write
// and on a context of its own: a cancel must not erase progress already made.
// Writes are serialized, so a periodic one never lands after a newer one.
func (l *toolLoop) checkpoint() {
	l.ckMu.Lock()
	defer l.ckMu.Unlock()
	reasoning, content := l.run.buffered()
	m := l.run.currentMetrics()
	ctx, cancel := context.WithTimeout(context.Background(), chatRunCommitTimeout)
	defer cancel()
	urls, err := l.s.Portal.CheckpointToolAssistant(ctx, l.owner, l.run.ChatID, portal.AssistantTurn{
		Reasoning: reasoning, Content: content, TTFTMs: m.TTFTMs, ReasoningMs: m.ReasoningMs,
		CharsPerSecond: m.CharsPerSecond, TokensPerSecond: m.TokensPerSecond,
		Rounds: l.roundsSnapshot(),
	})
	if err != nil {
		// The round's files and images stay data URLs: the model is told they
		// are unavailable, though a later write may still store them.
		slog.WarnContext(ctx, "chat run: the round checkpoint failed; its tool files are unavailable to the model until a later write stores them",
			"chat_id", l.run.ChatID, "error", err)
		return
	}
	if len(urls) > 0 {
		// Hold the stored references from now on: the next write (a tick, the
		// next round, the commit) reuses each blob instead of storing it again.
		l.mu.Lock()
		portal.StoredBlobRounds(l.rounds, urls)
		l.mu.Unlock()
	}
}

// startCheckpoints writes a checkpoint every runCheckpointInterval until the
// returned stop, which also waits for a write in flight (so the terminal
// commit is the last writer, as in startRunCheckpoints).
func (l *toolLoop) startCheckpoints() func() {
	ticker := time.NewTicker(runCheckpointInterval)
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				l.checkpoint()
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			ticker.Stop()
			close(done)
			wg.Wait()
		})
	}
}

// finish stops the checkpoints and commits the answer with its rounds.
func (l *toolLoop) finish(status, errMsg string) {
	l.stop()
	l.s.finishRunTurn(context.Background(), l.owner, l.run, runTurnOutcome{status: status, errMsg: errMsg, rounds: l.roundsSnapshot()})
}

// finishCtx finishes a run whose context ended: its deadline is a timeout,
// anything else the user's (or a delete's) cancel. Every call of the last
// round still without a result (not reached, or claimed by an approval and not
// yet run) is answered canceled first, so nothing is silently lost and the
// stored answer replays as it reads.
func (l *toolLoop) finishCtx(ctx context.Context) {
	l.answerUnanswered()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		l.finish("error", runTimedOutMessage)
		return
	}
	l.finish("canceled", "")
}

// answerUnanswered gives every call of the last round that has no result (and
// does not wait for approval) the canceled tool error.
func (l *toolLoop) answerUnanswered() {
	l.mu.Lock()
	if len(l.rounds) == 0 {
		l.mu.Unlock()
		return
	}
	last := l.rounds[len(l.rounds)-1]
	l.mu.Unlock()
	answered := map[string]bool{}
	for _, res := range last.ToolResults {
		answered[res.ToolCallID] = true
	}
	for _, call := range last.ToolCalls {
		if !answered[call.ID] && !slices.Contains(last.PendingApproval, call.ID) {
			l.addResult(toolErrorResult(call.ID, toolCanceled, "", toolCanceled))
		}
	}
}

// portalChatToken marks t as portal chat when session says the chat run was
// started by an interactive session, so the image tools the run calls over the
// loopback relay carry the not-captured marker. It only sets the privacy marker.
func portalChatToken(t auth.Token, session bool) auth.Token {
	if session {
		t.PortalChat = true
	}
	return t
}

// isPortalChatCaller reports whether the human behind t is in the portal UI: an
// interactive session principal (no token id) or a portal-origin agent run token.
// A bearer/API-token caller driving the same endpoints is API traffic.
func isPortalChatCaller(t auth.Token) bool {
	return (t.ID == "" && !t.IsService()) || t.PortalChat
}
