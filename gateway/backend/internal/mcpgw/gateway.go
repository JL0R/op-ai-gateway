// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package mcpgw is the MCP gateway core and the only package that imports the
// MCP Go SDK (archtest enforces the confinement). It terminates the MCP
// protocol for /mcp (every effective server, tool names "<slug>_<tool>") and
// /mcp/<slug> (one server, names unprefixed) on one stateless SDK handler that
// serves both protocol eras, dispatches calls to the built-in servers and, as
// their MCP client, to the container servers behind the agents' workload
// routers, applies
// the per-instance-and-principal rate limit, writes the call record, signals
// tools/list_changed on 2026-07-28 listen streams, and offers the same tools
// in-process to the portal chat and hosted web search.
package mcpgw

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/routing"
	"sort"
	"sync"
	"time"
)

// Gateway is the MCP gateway core. Create it with New.
type Gateway struct {
	o       Options
	limiter *rateLimiter
	listens *listenRegistry
	// remote implements the container servers, nil without Options.Remote.
	remote *remote
	// log overrides slog.Default when set (tests).
	log *slog.Logger
	// handler is Handler's answer, built once.
	handlerOnce sync.Once
	handler     *gatewayHandler
}

// Close ends the container client (its idle sweep and open sessions); the
// built-in servers hold nothing to close.
func (g *Gateway) Close() {
	if g.remote != nil {
		g.remote.close()
	}
}

// New validates o and builds a Gateway.
func New(o Options) (*Gateway, error) {
	if o.Directory == nil {
		return nil, errors.New("mcpgw: Options.Directory is required")
	}
	if o.Calls == nil {
		return nil, errors.New("mcpgw: Options.Calls is required")
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	g := &Gateway{o: o, listens: newListenRegistry()}
	g.limiter = newRateLimiter(g.now)
	if o.Remote != nil {
		r, err := newRemote(g, *o.Remote)
		if err != nil {
			return nil, err
		}
		g.remote = r
	}
	return g, nil
}

func (g *Gateway) now() time.Time { return g.o.Now() }

func (g *Gateway) logger() *slog.Logger {
	if g.log != nil {
		return g.log
	}
	return slog.Default()
}

// callsPerMinute is the server's calls-per-minute limit.
func (g *Gateway) callsPerMinute(srv routing.McpServer) int {
	if g.o.Settings == nil {
		return defaultCallsPerMinute
	}
	if limit, _ := g.o.Settings(srv); limit > 0 {
		return limit
	}
	return defaultCallsPerMinute
}

// approval is the server's approval setting, the one reading of it every
// approval decision uses (the chat's tool list, an agent session's call, and
// the save of either judged against a files server's write tool): Settings'
// answer, or, when that is "" (no Settings, settings that do not parse), the
// stored setting with the kind's default (mcpconf.ApprovalOf), so settings
// that cannot be read never make a tool that asks by default run unasked.
func (g *Gateway) approval(srv routing.McpServer) string {
	if g.o.Settings != nil {
		if _, approval := g.o.Settings(srv); approval != "" {
			return approval
		}
	}
	return mcpconf.ApprovalOf(srv.Kind, srv.Settings)
}

// effectiveServers is the principal's current effective set, enabled servers
// only. A directory error is returned and never allows.
func (g *Gateway) effectiveServers(ctx context.Context, p Principal) ([]routing.McpServer, error) {
	servers, err := g.o.Directory.McpEffectiveServers(ctx, p.Token, p.FullGrant)
	if err != nil {
		return nil, err
	}
	out := make([]routing.McpServer, 0, len(servers))
	for _, srv := range servers {
		if srv.Enabled {
			out = append(out, srv)
		}
	}
	return out, nil
}

// implementation is what runs servers of kind: the built-in of that kind, or
// the container client for kind container; nil when there is none.
func (g *Gateway) implementation(kind string) Builtin {
	if b := g.o.Builtins[kind]; b != nil {
		return b
	}
	if kind == mcpconf.KindContainer && g.remote != nil {
		return g.remote
	}
	return nil
}

// entry is one dispatchable tool: its exposed name, its server, and the
// built-in (or the container client) that runs it.
type entry struct {
	name    string
	srv     routing.McpServer
	builtin Builtin
	tool    Tool
	schema  json.RawMessage
}

// catalog lists the tools of servers, named "<slug>_<tool>" when prefixed and
// unprefixed otherwise, sorted by slug and then tool name. A container server's
// tools come from the list cache (remote_cache.go); wait selects the servers
// without a list whose first list the request waits for. A server without an
// implementation, or whose implementation fails to list, offers nothing; a tool whose name
// breaks the spec's rule or whose input schema is not an object schema is left
// out. Each omission is logged.
func (g *Gateway) catalog(ctx context.Context, p Principal, servers []routing.McpServer, prefixed bool, wait listWait) []entry {
	if g.remote != nil {
		g.remote.awaitFirstLists(ctx, p, servers, wait)
	}
	var out []entry
	for _, srv := range servers {
		out = append(out, g.serverEntries(ctx, p, srv, prefixed)...)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].srv.Slug != out[j].srv.Slug {
			return out[i].srv.Slug < out[j].srv.Slug
		}
		return out[i].tool.Name < out[j].tool.Name
	})
	return out
}

// serverEntries is srv's part of the catalog: nothing when its kind has no
// implementation or its tools fail to list, and each tool that passes
// toolEntry otherwise.
func (g *Gateway) serverEntries(ctx context.Context, p Principal, srv routing.McpServer, prefixed bool) []entry {
	b := g.implementation(srv.Kind)
	if b == nil {
		g.logger().WarnContext(ctx, "mcp: no implementation for the server kind", "code", "mcp.server_kind_unavailable", "server_id", srv.ID, "kind", srv.Kind)
		return nil
	}
	tools, err := b.Tools(ctx, p, srv)
	if err != nil {
		g.logger().WarnContext(ctx, "mcp: listing a server's tools failed", "code", "mcp.tools_unavailable", "server_id", srv.ID, "error", err)
		return nil
	}
	var out []entry
	for _, t := range tools {
		if e, ok := g.toolEntry(ctx, srv, b, t, prefixed); ok {
			out = append(out, e)
		}
	}
	return out
}

// toolEntry is the catalog entry of t, or false (logged) when its name breaks
// the spec's rule or its input schema is not an object schema.
func (g *Gateway) toolEntry(ctx context.Context, srv routing.McpServer, b Builtin, t Tool, prefixed bool) (entry, bool) {
	name := t.Name
	ok := validToolName(name)
	if ok && prefixed {
		name, ok = PrefixName(srv.Slug, t.Name)
	}
	if !ok {
		g.logger().WarnContext(ctx, "mcp: tool left out, its name is too long or invalid", "code", "mcp.tool_name_too_long", "server_id", srv.ID, "server_slug", srv.Slug, "tool", truncateUTF8(t.Name, maxRecordedNameBytes))
		return entry{}, false
	}
	schema, ok := objectSchema(t.InputSchema)
	if !ok {
		g.logger().WarnContext(ctx, "mcp: tool left out, its input schema is not an object schema", "code", "mcp.tool_schema_invalid", "server_id", srv.ID, "tool", t.Name)
		return entry{}, false
	}
	return entry{name: name, srv: srv, builtin: b, tool: t, schema: schema}, true
}

// listWait says for which container servers without any list yet a request
// waits (once, bounded) before its catalog is built: every server for a
// tools/list, the called server for a tools/call (slug), none otherwise.
// features says the request wants prompts, resources or templates, so the
// principal's own lists of a per_user or jwt server are refreshed and waited
// for as well.
type listWait struct {
	all      bool
	slug     string
	features bool
}

// waitAll is the wait of a tools/list.
var waitAll = listWait{all: true}

func (w listWait) wants(srv routing.McpServer) bool {
	return w.all || (w.slug != "" && srv.Slug == w.slug)
}

// objectSchema checks that raw is a JSON object with "type":"object" (the SDK
// refuses any other input schema); empty means the empty object schema.
func objectSchema(raw json.RawMessage) (json.RawMessage, bool) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return json.RawMessage(`{"type":"object"}`), true
	}
	var probe map[string]any
	if err := json.Unmarshal(raw, &probe); err != nil || probe["type"] != "object" {
		return nil, false
	}
	return raw, true
}

// admit applies the rate limit of e's server to p, or returns the
// rate_limited tool error with a retry hint.
func (g *Gateway) admit(e entry, p Principal) (Result, bool) {
	return g.allow(e.srv.ID, p, g.callsPerMinute(e.srv))
}

// approve asks Options.Approval about a call of an agent session (a run token) to a server
// whose approval is required, or whose save_to needs one (SaveToApproval, judged against
// the write tools of the principal's effective files servers), and returns "" to let the
// call run or the tool error code. Calls outside agent sessions, auto calls, or calls
// without a configured Approval pass. A directory error while judging a save asks.
//
// The wait also ends when request, the HTTP request, is done: the SDK's stateless handler
// does not cancel the context of a tool call when the client drops the connection, and the
// approval must be withdrawn then.
func (g *Gateway) approve(ctx, request context.Context, p Principal, e entry, args json.RawMessage) string {
	if g.o.Approval == nil || p.Token.AgentSessionID == "" {
		return ""
	}
	needed := ToolApproval(e.srv, e.tool, g.approval(e.srv)) == mcpconf.ApprovalRequired
	if policy := mcpconf.SaveToOf(e.srv.Kind, e.srv.Settings); !needed && SavesFile(e.srv, args) {
		// Only a call that saves pays for reading the effective set.
		needed = SaveToApproval(args, policy, g.filesWriteTools(ctx, p)) == mcpconf.ApprovalRequired
	}
	if !needed {
		return ""
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if request != nil {
		defer context.AfterFunc(request, cancel)()
	}
	code := g.o.Approval(ctx, p, e.srv, e.tool.Name, args)
	if code == "" && ctx.Err() != nil {
		// An allow that raced with the caller going away: no tool runs after that.
		return ApprovalCanceled
	}
	if _, known := approvalDetail[code]; code != "" && !known {
		g.logger().WarnContext(ctx, "mcp: unknown approval answer, denying the call", "server_id", e.srv.ID)
		return ApprovalDenied
	}
	return code
}

// filesWriteTools are the write tools of p's effective builtin_files servers,
// each with the approval its server's setting gives it: what a save under the
// files rules is judged against (SaveToApproval). A directory error gives
// none, so such a save asks.
func (g *Gateway) filesWriteTools(ctx context.Context, p Principal) []NamedTool {
	servers, err := g.effectiveServers(ctx, p)
	if err != nil {
		g.logger().WarnContext(ctx, "mcp: reading the effective servers for a save failed", "error", err)
		return nil
	}
	var out []NamedTool
	for _, srv := range servers {
		if srv.Kind != mcpconf.KindFiles {
			continue
		}
		write := Tool{Name: filesWriteTool}
		out = append(out, NamedTool{
			ServerID: srv.ID, ServerSlug: srv.Slug, ServerKind: srv.Kind, Tool: write,
			Approval: ToolApproval(srv, write, g.approval(srv)),
		})
	}
	return out
}

// unknownToolServer is the pseudo server id the rate limit counts refused
// unknown-tool calls under (no server has an empty id).
const unknownToolServer = ""

// admitUnknown applies defaultCallsPerMinute per principal to calls refused
// as unknown_tool, before they are recorded: a caller looping names outside
// its set writes at most that many call records a minute. Over it the call is
// answered with the rate_limited tool error and not recorded.
func (g *Gateway) admitUnknown(p Principal) (Result, bool) {
	return g.allow(unknownToolServer, p, defaultCallsPerMinute)
}

// allow counts one call of p against serverID's per-minute limit, or returns
// the rate_limited tool error with a retry hint.
func (g *Gateway) allow(serverID string, p Principal, limit int) (Result, bool) {
	ok, retry := g.limiter.allow(serverID, p.Key(), limit)
	if ok {
		return Result{}, true
	}
	secs := int(math.Ceil(retry.Seconds()))
	return ToolError(codeRateLimited, fmt.Sprintf("retry after %d s", secs)), false
}

// run calls the built-in and classifies the answer: ok, a tool error with its
// code, a refusal the gateway answered for a container server, or an upstream
// failure (the error is logged, never returned to the caller).
func (g *Gateway) run(ctx context.Context, p Principal, e entry, args json.RawMessage, c *toolCall) Result {
	res, err := e.builtin.Call(WithPrincipal(ctx, p), p, e.srv, e.tool.Name, args)
	switch {
	case err != nil:
		g.logger().WarnContext(ctx, "mcp: tool call failed upstream", "server_id", e.srv.ID, "tool", e.tool.Name, "error", err)
		c.outcome, c.errorCode = OutcomeUpstreamError, codeUpstreamError
		return ToolError(codeUpstreamError, "")
	case res.IsError && res.refused:
		c.outcome, c.errorCode = OutcomeRefused, res.ErrorCode
	case res.IsError:
		c.outcome, c.errorCode = OutcomeToolError, res.ErrorCode
	default:
		c.outcome = OutcomeOK
	}
	return res
}

// unknownTool is the in-process unknown-tool result; it never says whether a
// server of that name exists.
func unknownTool(name string) Result {
	return ToolError(codeUnknownTool, truncateUTF8(name, maxRecordedNameBytes))
}
