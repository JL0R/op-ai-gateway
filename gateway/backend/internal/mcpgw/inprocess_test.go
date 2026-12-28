// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/routing"
	"strings"
	"testing"
)

func namedToolNames(ts []NamedTool) []string {
	out := make([]string, 0, len(ts))
	for _, t := range ts {
		out = append(out, t.Name)
	}
	return out
}

func TestInProcessCallUsesCurrentEffectiveSet(t *testing.T) {
	e := newTestEnv(t, nil)
	e.builtin.tools = map[string][]Tool{"": {tool("web_search")}}
	e.dir.set("tokA", server("srv_ws", "ws"))
	p := e.principals["tokA"]
	ctx := context.Background()

	res, err := e.g.CallTool(ctx, p, EndpointChat, "ws_web_search", json.RawMessage(`{"query":"q"}`))
	if err != nil || res.IsError || len(res.Content) != 1 || res.Content[0].Text != "ws/web_search" {
		t.Fatalf("CallTool = %+v, %v; want the tool's answer", res, err)
	}

	e.dir.set("tokA")
	res, err = e.g.CallTool(ctx, p, EndpointChat, "ws_web_search", nil)
	if err != nil {
		t.Fatalf("CallTool after the server left the set: %v", err)
	}
	if !res.IsError || res.ErrorCode != "unknown_tool" {
		t.Fatalf("CallTool after the server left the set = %+v; want the unknown-tool result", res)
	}
	rows := e.calls.all()
	if len(rows) != 2 {
		t.Fatalf("%d records; want 2", len(rows))
	}
	if rows[0].Outcome != OutcomeOK || rows[0].Endpoint != EndpointChat || rows[0].ServerID != "srv_ws" {
		t.Fatalf("first record %+v; want ok on chat for srv_ws", rows[0])
	}
	if rows[1].Outcome != OutcomeRefused || rows[1].ErrorCode != "unknown_tool" || rows[1].ServerID != "" {
		t.Fatalf("second record %+v; want refused/unknown_tool with no server id", rows[1])
	}

	// A directory error is returned, never "allow".
	e.dir.setErr(errors.New("store down"))
	if _, err := e.g.CallTool(ctx, p, EndpointChat, "ws_web_search", nil); err == nil {
		t.Fatal("CallTool with a directory error succeeded; want the error")
	}
}

func TestInProcessRateLimitAndUpstreamError(t *testing.T) {
	e := newTestEnv(t, func(o *Options) {
		o.Settings = func(routing.McpServer) (int, string) { return 1, "required" }
	})
	e.builtin.tools = map[string][]Tool{"": {tool("boom"), tool("ok")}}
	e.builtin.results = map[string]func() (Result, error){
		"boom": func() (Result, error) { return Result{}, errors.New("provider down") },
	}
	e.dir.set("tokA", server("srv_ws", "ws"), server("srv_im", "im"))
	p := e.principals["tokA"]
	ctx := context.Background()

	res, _ := e.g.CallTool(ctx, p, EndpointHostedResponses, "ws_boom", nil)
	if !res.IsError || res.ErrorCode != "upstream_error" {
		t.Fatalf("upstream failure = %+v; want the upstream_error tool error", res)
	}
	res, _ = e.g.CallTool(ctx, p, EndpointHostedResponses, "ws_ok", nil)
	if !res.IsError || res.ErrorCode != "rate_limited" {
		t.Fatalf("second call in the minute = %+v; want rate_limited", res)
	}
	res, _ = e.g.CallTool(ctx, p, EndpointHostedResponses, "im_ok", nil)
	if res.IsError {
		t.Fatalf("call on another server = %+v; want its own window", res)
	}
	rows := e.calls.all()
	if len(rows) != 3 {
		t.Fatalf("%d records %+v; want 3", len(rows), rows)
	}
	outcomes := []string{rows[0].Outcome, rows[1].Outcome, rows[2].Outcome}
	if outcomes[0] != OutcomeUpstreamError || outcomes[1] != OutcomeRateLimited || outcomes[2] != OutcomeOK {
		t.Fatalf("outcomes %v; want upstream_error, rate_limited, ok", outcomes)
	}
}

func TestListToolsNilMeansNone(t *testing.T) {
	e := newTestEnv(t, func(o *Options) {
		o.Settings = func(srv routing.McpServer) (int, string) {
			if srv.Slug == "aa" {
				return 30, "auto"
			}
			return 30, "required"
		}
	})
	e.dir.set("tokA", server("srv_b", "bb"), server("srv_a", "aa"))
	p := e.principals["tokA"]
	ctx := context.Background()

	for _, ids := range [][]string{nil, {}} {
		got, err := e.g.ListTools(ctx, p, ids)
		if err != nil || len(got) != 0 {
			t.Fatalf("ListTools(%v) = %v, %v; want no tools", ids, namedToolNames(got), err)
		}
	}
	all, err := e.g.ListTools(ctx, p, []string{AllServers})
	if err != nil {
		t.Fatal(err)
	}
	if got := namedToolNames(all); len(got) != 4 || got[0] != "aa_x" || got[3] != "bb_y" {
		t.Fatalf("ListTools(all) = %v; want aa_x, aa_y, bb_x, bb_y", got)
	}
	if all[0].ServerID != "srv_a" || all[0].ServerSlug != "aa" || all[0].Approval != "auto" || all[0].Tool.Name != "x" {
		t.Fatalf("first named tool = %+v", all[0])
	}
	if all[2].Approval != "required" {
		t.Fatalf("bb approval = %q; want required", all[2].Approval)
	}
	onlyA, err := e.g.ListTools(ctx, p, []string{"srv_a", "srv_not_granted"})
	if err != nil {
		t.Fatal(err)
	}
	if got := namedToolNames(onlyA); len(got) != 2 || got[0] != "aa_x" || got[1] != "aa_y" {
		t.Fatalf("ListTools([srv_a]) = %v; want aa_x, aa_y", got)
	}

	e.dir.setErr(errors.New("store down"))
	if _, err := e.g.ListTools(ctx, p, []string{AllServers}); err == nil {
		t.Fatal("ListTools with a directory error succeeded; want the error")
	}
}

func TestInProcessModuleOffDisablesEverything(t *testing.T) {
	e := newTestEnv(t, nil)
	e.dir.set("tokA", server("srv_ws", "ws"))
	p := e.principals["tokA"]
	ctx := context.Background()

	for _, tc := range []struct {
		name string
		off  bool
		err  error
	}{
		{"switched off", true, nil},
		{"unreadable", false, errors.New("settings unreadable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e.dir.setModule(tc.off, tc.err)
			before := len(e.calls.all())
			if got, err := e.g.ListTools(ctx, p, []string{AllServers}); err != nil || len(got) != 0 {
				t.Fatalf("ListTools with the module off = %v, %v; want empty", namedToolNames(got), err)
			}
			res, err := e.g.CallTool(ctx, p, EndpointChat, "ws_x", nil)
			if err != nil || !res.IsError || res.ErrorCode != "unknown_tool" {
				t.Fatalf("CallTool with the module off = %+v, %v; want the unknown-tool result", res, err)
			}
			rows := e.calls.all()
			if len(rows) != before+1 || rows[len(rows)-1].Outcome != OutcomeRefused {
				t.Fatalf("records %+v; want one refused record", rows[before:])
			}
		})
	}

	e.dir.setModule(false, nil)
	if got, err := e.g.ListTools(ctx, p, []string{AllServers}); err != nil || len(got) != 2 {
		t.Fatalf("ListTools with the module on again = %v, %v; want 2 tools", namedToolNames(got), err)
	}
	if res, err := e.g.CallTool(ctx, p, EndpointChat, "ws_x", nil); err != nil || res.IsError {
		t.Fatalf("CallTool with the module on again = %+v, %v; want ok", res, err)
	}
}

func TestPrincipalKeyAndContext(t *testing.T) {
	u := Principal{Token: userToken("t1", "u1"), Bearer: "secret"}
	if u.Key() != "user:u1" {
		t.Fatalf("user key %q", u.Key())
	}
	s := Principal{Bearer: "secret"}
	s.Token.Kind, s.Token.ServiceID = "service", "svc1"
	if s.Key() != "service:svc1" {
		t.Fatalf("service key %q", s.Key())
	}
	ctx := WithPrincipal(context.Background(), u)
	got, ok := PrincipalFrom(ctx)
	if !ok || got.Key() != "user:u1" {
		t.Fatalf("PrincipalFrom = %+v, %v", got, ok)
	}
	if _, ok := PrincipalFrom(context.Background()); ok {
		t.Fatal("PrincipalFrom on an empty context = ok")
	}
	if v := u.LogValue().String(); v == "" || strings.Contains(v, "secret") {
		t.Fatalf("LogValue %q; want no bearer", v)
	}
	nested := struct{ P Principal }{P: u}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		for _, v := range []any{u, &u, nested} {
			out := fmt.Sprintf(verb, v)
			if strings.Contains(out, "secret") || !strings.Contains(out, "[redacted]") {
				t.Fatalf("fmt %s of %T = %q; want the bearer redacted", verb, v, out)
			}
		}
	}
	if out := fmt.Sprintf("%+v", Principal{Token: userToken("t2", "u2")}); !strings.Contains(out, "Bearer:") || strings.Contains(out, "[redacted]") {
		t.Fatalf("fmt of a principal without bearer = %q; want an empty Bearer field", out)
	}
}

func TestToolErrorText(t *testing.T) {
	r := ToolError("rate_limited", "")
	if !r.IsError || r.ErrorCode != "rate_limited" || len(r.Content) != 1 || r.Content[0].Text != "rate_limited" {
		t.Fatalf("ToolError without detail = %+v", r)
	}
	r = ToolError("invalid_url", "bad host")
	if r.Content[0].Text != "invalid_url: bad host" || r.Content[0].Type != "text" {
		t.Fatalf("ToolError with detail = %+v", r)
	}
}

func TestCallServerToolUsesGrantRateLimitAndRecord(t *testing.T) {
	e := newTestEnv(t, func(o *Options) {
		o.Settings = func(routing.McpServer) (int, string) { return 2, "" }
	})
	e.builtin.tools = map[string][]Tool{"": {tool("web_search")}}
	// Granted but not in the effective (mcp_access) set: hosted search reaches
	// its instance through the grant alone.
	e.dir.setGranted("tokA", server("srv_ws", "ws"), routing.McpServer{ID: "srv_off", Slug: "off", Kind: fakeKind})
	p := e.principals["tokA"]
	ctx := context.Background()

	res, err := e.g.CallServerTool(ctx, p, EndpointHostedResponses, "srv_ws", "web_search", json.RawMessage(`{"query":"q"}`))
	if err != nil || res.IsError || res.Content[0].Text != "ws/web_search" {
		t.Fatalf("CallServerTool = %+v, %v; want the tool's answer", res, err)
	}
	for _, tc := range []struct{ name, server, tool string }{
		{"ungranted server", "srv_other", "web_search"},
		{"disabled server", "srv_off", "web_search"},
		{"unknown tool", "srv_ws", "nope"},
	} {
		res, err := e.g.CallServerTool(ctx, p, EndpointHostedResponses, tc.server, tc.tool, nil)
		if err != nil || !res.IsError || res.ErrorCode != "unknown_tool" {
			t.Fatalf("%s: CallServerTool = %+v, %v; want the unknown-tool result", tc.name, res, err)
		}
	}
	_, _ = e.g.CallServerTool(ctx, p, EndpointHostedResponses, "srv_ws", "web_search", nil)
	res, _ = e.g.CallServerTool(ctx, p, EndpointHostedResponses, "srv_ws", "web_search", nil)
	if !res.IsError || res.ErrorCode != "rate_limited" {
		t.Fatalf("third call in the minute = %+v; want rate_limited", res)
	}
	rows := e.calls.all()
	want := []string{OutcomeOK, OutcomeRefused, OutcomeRefused, OutcomeRefused, OutcomeOK, OutcomeRateLimited}
	if len(rows) != len(want) {
		t.Fatalf("%d records; want %d", len(rows), len(want))
	}
	for i, r := range rows {
		if r.Outcome != want[i] || r.Endpoint != EndpointHostedResponses {
			t.Fatalf("record %d = %+v; want %s on hosted_responses", i, r, want[i])
		}
	}
	if rows[0].ServerID != "srv_ws" || rows[0].ServerSlug != "ws" || rows[0].Tool != "web_search" {
		t.Fatalf("first record %+v; want srv_ws/ws/web_search", rows[0])
	}

	e.dir.setErr(errors.New("store down"))
	if _, err := e.g.CallServerTool(ctx, p, EndpointHostedResponses, "srv_ws", "web_search", nil); err == nil {
		t.Fatal("CallServerTool with a directory error succeeded; want the error")
	}
}

func TestCallServerToolRefusedWhileModuleOff(t *testing.T) {
	e := newTestEnv(t, nil)
	e.builtin.tools = map[string][]Tool{"": {tool("web_search")}}
	e.dir.setGranted("tokA", server("srv_ws", "ws"))
	p := e.principals["tokA"]
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		off  bool
		err  error
	}{
		{"switched off", true, nil},
		{"unreadable", false, errors.New("settings unreadable")},
	} {
		e.dir.setModule(tc.off, tc.err)
		before := len(e.calls.all())
		res, err := e.g.CallServerTool(ctx, p, EndpointHostedResponses, "srv_ws", "web_search", nil)
		if err != nil || !res.IsError || res.ErrorCode != "unknown_tool" {
			t.Fatalf("%s: CallServerTool = %+v, %v; want the unknown-tool result", tc.name, res, err)
		}
		rows := e.calls.all()
		if len(rows) != before+1 || rows[before].Outcome != OutcomeRefused || rows[before].Endpoint != EndpointHostedResponses {
			t.Fatalf("%s: records %+v; want one refused record on hosted_responses", tc.name, rows[before:])
		}
	}
}

func TestFilesReadToolsNeedNoApproval(t *testing.T) {
	e := newTestEnv(t, func(o *Options) {
		o.Builtins[mcpconf.KindFiles] = o.Builtins[fakeKind]
		o.Settings = func(routing.McpServer) (int, string) { return 0, mcpconf.ApprovalRequired }
	})
	e.builtin.tools = map[string][]Tool{"": {
		{Name: "read", ReadOnly: true, InputSchema: json.RawMessage(`{"type":"object"}`)},
		{Name: "write", InputSchema: json.RawMessage(`{"type":"object"}`)},
	}}
	e.dir.set("tokA",
		routing.McpServer{ID: "srv_files", Slug: "files", Kind: mcpconf.KindFiles, Enabled: true},
		server("srv_other", "other"))
	tools, err := e.g.ListTools(context.Background(), e.principals["tokA"], []string{AllServers})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, tl := range tools {
		got[tl.Name] = tl.Approval
	}
	want := map[string]string{
		"files_read": mcpconf.ApprovalAuto, "files_write": mcpconf.ApprovalRequired,
		"other_read": mcpconf.ApprovalRequired, "other_write": mcpconf.ApprovalRequired,
	}
	if len(got) != len(want) {
		t.Fatalf("tools %v; want %v", got, want)
	}
	for name, approval := range want {
		if got[name] != approval {
			t.Errorf("%s approval = %q; want %q", name, got[name], approval)
		}
	}
}

func TestSaveToApproval(t *testing.T) {
	filesWrite := func(approval string) NamedTool {
		return NamedTool{Name: "files_write", ServerKind: mcpconf.KindFiles, Approval: approval, Tool: Tool{Name: "write"}}
	}
	filesRead := NamedTool{Name: "files_read", ServerKind: mcpconf.KindFiles, Approval: mcpconf.ApprovalAuto, Tool: Tool{Name: "read", ReadOnly: true}}
	other := NamedTool{Name: "box_write", ServerKind: "container", Approval: mcpconf.ApprovalAuto, Tool: Tool{Name: "write"}}
	const saving = `{"url":"https://x.test","save_to":"/me/a.html"}`
	for name, c := range map[string]struct {
		args, policy string
		tools        []NamedTool
		want         string
	}{
		"no save_to":               {`{"url":"https://x.test"}`, mcpconf.SaveToFilesRules, []NamedTool{filesWrite(mcpconf.ApprovalRequired)}, ""},
		"save_to null":             {`{"save_to":null}`, mcpconf.SaveToFilesRules, nil, ""},
		"save_to empty":            {`{"save_to":""}`, mcpconf.SaveToFilesRules, nil, ""},
		"not an object":            {`[1]`, mcpconf.SaveToFilesRules, nil, ""},
		"a kind without save_to":   {saving, "", nil, ""},
		"files write required":     {saving, mcpconf.SaveToFilesRules, []NamedTool{filesRead, filesWrite(mcpconf.ApprovalRequired)}, mcpconf.ApprovalRequired},
		"files write auto":         {saving, mcpconf.SaveToFilesRules, []NamedTool{filesRead, filesWrite(mcpconf.ApprovalAuto)}, mcpconf.ApprovalAuto},
		"one of two files servers": {saving, mcpconf.SaveToFilesRules, []NamedTool{filesWrite(mcpconf.ApprovalAuto), filesWrite(mcpconf.ApprovalRequired)}, mcpconf.ApprovalRequired},
		"no files write in view":   {saving, mcpconf.SaveToFilesRules, []NamedTool{filesRead, other}, mcpconf.ApprovalRequired},
		"unknown policy":           {saving, "bogus", []NamedTool{filesWrite(mcpconf.ApprovalAuto)}, mcpconf.ApprovalAuto},
		"area rights":              {saving, mcpconf.SaveToAreaRights, []NamedTool{filesWrite(mcpconf.ApprovalRequired)}, mcpconf.ApprovalAuto},
		"save_to not a string":     {`{"save_to":5}`, mcpconf.SaveToFilesRules, nil, mcpconf.ApprovalRequired},
		// The tools decode their arguments into a struct: keys match without case, the last wins.
		"upper-case key":        {`{"SAVE_TO":"/me/x"}`, mcpconf.SaveToFilesRules, nil, mcpconf.ApprovalRequired},
		"empty then other case": {`{"save_to":"","Save_To":"/me/x"}`, mcpconf.SaveToFilesRules, nil, mcpconf.ApprovalRequired},
		"other case then empty": {`{"Save_To":"/me/x","save_to":""}`, mcpconf.SaveToFilesRules, nil, ""},
	} {
		if got := SaveToApproval(json.RawMessage(c.args), c.policy, c.tools); got != c.want {
			t.Errorf("%s: SaveToApproval = %q, want %q", name, got, c.want)
		}
	}
}

func TestSavesFile(t *testing.T) {
	img := routing.McpServer{Kind: mcpconf.KindImages}
	box := routing.McpServer{Kind: mcpconf.KindContainer}
	for _, c := range []struct {
		srv  routing.McpServer
		args string
		want bool
	}{
		{img, `{"save_to":"/me/x"}`, true},
		{img, `{"SAVE_TO":"/me/x"}`, true},
		{img, `{"prompt":"x"}`, false},
		{box, `{"save_to":"/me/x"}`, false}, // a container tool's own argument
	} {
		if got := SavesFile(c.srv, json.RawMessage(c.args)); got != c.want {
			t.Errorf("SavesFile(%s, %s) = %v, want %v", c.srv.Kind, c.args, got, c.want)
		}
	}
}

// Both save-approval paths read a files server's approval the same way: the
// chat's tool list and an agent session's save judged against the write tools
// (filesWriteTools). Settings that do not parse (Settings answers "", as the
// gateway's does) fall back to the stored setting with the kind's default, so
// neither path lets a write run unasked.
func TestApprovalReadSameOnBothPaths(t *testing.T) {
	for name, c := range map[string]struct {
		stored string
		want   string
	}{
		"unparsable, approval set": {`{"approval":"auto","calls_per_minute":"x"}`, mcpconf.ApprovalAuto},
		"garbage":                  {`not json`, mcpconf.ApprovalRequired},
		"parsed auto":              {`{"approval":"auto"}`, mcpconf.ApprovalAuto},
	} {
		srv := routing.McpServer{ID: "srv_files", Slug: "files", Kind: mcpconf.KindFiles, Enabled: true, Settings: json.RawMessage(c.stored)}
		e := newTestEnv(t, func(o *Options) {
			o.Builtins[mcpconf.KindFiles] = o.Builtins[fakeKind]
			// The gateway's Settings answers "" for settings that do not parse.
			o.Settings = func(s routing.McpServer) (int, string) {
				if json.Valid(s.Settings) && !strings.Contains(string(s.Settings), `"x"`) {
					return 0, mcpconf.ApprovalOf(s.Kind, s.Settings)
				}
				return 0, ""
			}
		})
		e.builtin.tools = map[string][]Tool{"": {{Name: "write", InputSchema: json.RawMessage(`{"type":"object"}`)}}}
		e.dir.set("tokA", srv)
		tools, err := e.g.ListTools(context.Background(), e.principals["tokA"], []string{AllServers})
		if err != nil || len(tools) != 1 {
			t.Fatalf("%s: tools %+v, %v", name, tools, err)
		}
		agent := e.g.filesWriteTools(context.Background(), e.principals["tokA"])
		if len(agent) != 1 {
			t.Fatalf("%s: files write tools %+v", name, agent)
		}
		if tools[0].Approval != c.want || agent[0].Approval != c.want {
			t.Errorf("%s: chat %q, agent %q; want both %q", name, tools[0].Approval, agent[0].Approval, c.want)
		}
	}
}
