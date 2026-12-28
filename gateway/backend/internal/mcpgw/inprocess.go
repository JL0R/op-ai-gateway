// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"context"
	"encoding/json"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
)

// ListTools is the in-process tool list for the portal chat and hosted web
// search: the tools of the principal's effective servers among serverIDs,
// named "<slug>_<tool>" and sorted by slug and tool name. nil or empty
// serverIDs means no tools; a slice containing AllServers means every
// effective server. With the MCP module off (or its switch unreadable) the
// list is empty. A directory error is returned.
func (g *Gateway) ListTools(ctx context.Context, p Principal, serverIDs []string) ([]NamedTool, error) {
	if len(serverIDs) == 0 || !g.moduleOn(ctx) {
		return []NamedTool{}, nil
	}
	servers, err := g.effectiveServers(ctx, p)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(serverIDs, AllServers) {
		servers = slices.DeleteFunc(servers, func(s routing.McpServer) bool { return !slices.Contains(serverIDs, s.ID) })
	}
	entries := g.catalog(ctx, p, servers, true, waitAll)
	out := make([]NamedTool, 0, len(entries))
	for _, e := range entries {
		_, approval := g.settings(e.srv)
		out = append(out, NamedTool{
			Name: e.name, ServerID: e.srv.ID, ServerSlug: e.srv.Slug, ServerKind: e.srv.Kind,
			Approval: ToolApproval(e.srv, e.tool, approval), SaveTo: mcpconf.SaveToOf(e.srv.Kind, e.srv.Settings), Tool: e.tool,
		})
	}
	return out, nil
}

// ToolApproval is the approval a tool of srv needs given the server's setting.
// The file tools of a builtin_files server split by tool: the read-only ones
// never ask whatever the setting, the write tools follow it.
func ToolApproval(srv routing.McpServer, t Tool, setting string) string {
	if srv.Kind == mcpconf.KindFiles && t.ReadOnly {
		return mcpconf.ApprovalAuto
	}
	return setting
}

// SaveToApproval is the approval a call with args needs for its save_to, given
// policy, the save_to setting of the called tool's server (NamedTool.SaveTo),
// and tools, the tools in view of the caller. It is "" when there is nothing
// to approve for a save: policy is "" (a kind whose tools save nothing, where
// a save_to argument is the tool's own business) or args carries no save_to
// (absent, null or ""). Under mcpconf.SaveToAreaRights a save needs no
// approval of its own (mcpconf.ApprovalAuto). Under the files rules (any other
// policy) it needs what the write tool of a builtin_files server among tools
// needs, required when one of several requires it; with no such tool in view
// it is required, as the files server's default is: a save never runs
// unasked because the files rules could not be checked. A save_to value that
// is no string counts as present, the tool refuses it. The caller asks for an
// approval when either this or the tool's own approval is required.
func SaveToApproval(args json.RawMessage, policy string, tools []NamedTool) string {
	if policy == "" || !hasSaveTo(args) {
		return ""
	}
	if policy == mcpconf.SaveToAreaRights {
		return mcpconf.ApprovalAuto
	}
	approval := mcpconf.ApprovalRequired
	for _, t := range tools {
		if t.ServerKind != mcpconf.KindFiles || t.Tool.Name != filesWriteTool {
			continue
		}
		if t.Approval == mcpconf.ApprovalRequired {
			return mcpconf.ApprovalRequired
		}
		approval = mcpconf.ApprovalAuto
	}
	return approval
}

// filesWriteTool is the tool of a builtin_files server whose approval a save
// under the files rules follows.
const filesWriteTool = "write"

// SavesFile reports a call of a srv tool with args that saves into the file
// area: srv's kind has a save_to setting (mcpconf.SaveToOf) and args carries a
// save_to. An approval of such a call is its own: a remembered allow of the
// tool's plain calls does not cover it.
func SavesFile(srv routing.McpServer, args json.RawMessage) bool {
	return mcpconf.SaveToOf(srv.Kind, srv.Settings) != "" && hasSaveTo(args)
}

// hasSaveTo reports a save_to argument in args: present, not null and not "".
// It decodes args as the tools do (into a struct field tagged save_to), so a
// key differing only in case counts and the last of several wins: the check
// and the tool never disagree on whether a call saves.
func hasSaveTo(args json.RawMessage) bool {
	var probe struct {
		SaveTo json.RawMessage `json:"save_to"`
	}
	if json.Unmarshal(args, &probe) != nil {
		return false
	}
	switch strings.TrimSpace(string(probe.SaveTo)) {
	case "", "null", `""`:
		return false
	}
	return true
}

// CallTool calls the tool name ("<slug>_<tool>") in-process, against the
// principal's current effective set, with the rate limit and the call record
// of the MCP endpoint, recorded under endpoint. A name outside the set, and
// every call while the MCP module is off (or its switch unreadable), is
// refused with the unknown-tool result. A directory error is returned and
// never allows.
func (g *Gateway) CallTool(ctx context.Context, p Principal, endpoint, name string, args json.RawMessage) (Result, error) {
	c := &toolCall{principal: p, endpoint: endpoint, clientName: p.ClientName, clientVersion: p.ClientVersion}
	if s, t, ok := SplitName(name); ok {
		c.slug, c.tool = s, t
	} else {
		c.tool = name
	}
	if !g.moduleOn(ctx) {
		return g.refuse(ctx, c, name), nil
	}
	servers, err := g.effectiveServers(ctx, p)
	if err != nil {
		return Result{}, err
	}
	i := slices.IndexFunc(servers, func(s routing.McpServer) bool { return s.Slug == c.slug })
	if i < 0 {
		return g.refuse(ctx, c, name), nil
	}
	entries := g.catalog(ctx, p, servers[i:i+1], true, waitAll)
	j := slices.IndexFunc(entries, func(e entry) bool { return e.name == name })
	if j < 0 {
		return g.refuse(ctx, c, name), nil
	}
	e := entries[j]
	c.serverID = e.srv.ID
	ctx = g.beginCall(ctx, nil, c)
	defer g.finishCall(ctx, c)
	if limited, ok := g.admit(e, p); !ok {
		c.outcome, c.errorCode = OutcomeRateLimited, codeRateLimited
		return limited, nil
	}
	return g.run(ctx, p, e, args, c), nil
}

// CallServerTool calls tool (its own, unprefixed name) on the server serverID
// for hosted web search, with the rate limit and the call record of the MCP
// endpoint, recorded under endpoint. The caller checks the grant; the server is
// looked up in the principal's granted set (not the mcp_access selection) and
// must be enabled there, so a grant that lapsed in flight refuses. Every call
// while the MCP module is off (or its switch unreadable), an ungranted or
// disabled server and an unknown tool are refused with the unknown-tool result
// and a refused record. A directory error is returned and never allows.
func (g *Gateway) CallServerTool(ctx context.Context, p Principal, endpoint, serverID, tool string, args json.RawMessage) (Result, error) {
	c := &toolCall{principal: p, endpoint: endpoint, tool: tool, clientName: p.ClientName, clientVersion: p.ClientVersion}
	if !g.moduleOn(ctx) {
		return g.refuse(ctx, c, tool), nil
	}
	granted, err := g.o.Directory.McpGrantedServers(ctx, p.Token)
	if err != nil {
		return Result{}, err
	}
	i := slices.IndexFunc(granted, func(s routing.McpServer) bool { return s.ID == serverID && s.Enabled })
	if i < 0 {
		return g.refuse(ctx, c, tool), nil
	}
	c.slug = granted[i].Slug
	entries := g.catalog(ctx, p, granted[i:i+1], false, waitAll)
	j := slices.IndexFunc(entries, func(e entry) bool { return e.tool.Name == tool })
	if j < 0 {
		return g.refuse(ctx, c, tool), nil
	}
	e := entries[j]
	c.serverID = e.srv.ID
	ctx = g.beginCall(ctx, nil, c)
	defer g.finishCall(ctx, c)
	if limited, ok := g.admit(e, p); !ok {
		c.outcome, c.errorCode = OutcomeRateLimited, codeRateLimited
		return limited, nil
	}
	return g.run(ctx, p, e, args, c), nil
}

// refuse records c as refused/unknown_tool (no server id) and returns the
// unknown-tool result; over the per-principal unknown-tool limit
// (admitUnknown) it returns the rate_limited tool error and records nothing.
func (g *Gateway) refuse(ctx context.Context, c *toolCall, name string) Result {
	if limited, ok := g.admitUnknown(c.principal); !ok {
		return limited
	}
	c.serverID = ""
	c.outcome, c.errorCode = OutcomeRefused, codeUnknownTool
	ctx = g.beginCall(ctx, nil, c)
	g.finishCall(ctx, c)
	return unknownTool(name)
}

// moduleOn reads the module switch for the in-process callers; a read error
// counts as off (fail closed) and is logged.
func (g *Gateway) moduleOn(ctx context.Context) bool {
	enabled, err := g.o.Directory.McpModuleEnabled(ctx)
	if err != nil {
		g.logger().WarnContext(ctx, "mcp: reading the module switch failed; treating MCP as off", "error", err)
		return false
	}
	return enabled
}

func serverIDs(servers []routing.McpServer) []string {
	ids := make([]string, 0, len(servers))
	for _, s := range servers {
		ids = append(ids, s.ID)
	}
	return ids
}

// RecordLocalCall records a call an in-process caller answered itself without
// reaching a server, so its audit trail matches /mcp: a name it cannot offer
// (outcome refused, code unknown_tool) or arguments it cannot pass (outcome
// tool_error with the caller's code). name is "<slug>_<tool>" when it splits.
func (g *Gateway) RecordLocalCall(ctx context.Context, p Principal, endpoint, name, outcome, errorCode string) {
	c := &toolCall{
		principal: p, endpoint: endpoint, clientName: p.ClientName, clientVersion: p.ClientVersion,
		outcome: outcome, errorCode: errorCode,
	}
	if s, t, ok := SplitName(name); ok {
		c.slug, c.tool = s, t
	} else {
		c.tool = name
	}
	ctx = g.beginCall(ctx, nil, c)
	g.finishCall(ctx, c)
}
