// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	protoModern = "2026-07-28"
	protoOld    = "2025-06-18"
	protoOldest = "2024-11-05"
	fakeKind    = "fake"
	tokenHeader = "X-Test-Token"
)

// fakeDirectory serves the effective set per token id and the module switch.
type fakeDirectory struct {
	mu        sync.Mutex
	servers   map[string][]routing.McpServer
	granted   map[string][]routing.McpServer
	moduleOff bool
	moduleErr error
	err       error
	calls     int
}

func (d *fakeDirectory) McpEffectiveServers(_ context.Context, principal auth.Token, _ bool) ([]routing.McpServer, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls++
	if d.err != nil {
		return nil, d.err
	}
	return slices.Clone(d.servers[principal.ID]), nil
}

func (d *fakeDirectory) McpGrantedServers(_ context.Context, principal auth.Token) ([]routing.McpServer, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		return nil, d.err
	}
	return slices.Clone(d.granted[principal.ID]), nil
}

func (d *fakeDirectory) setGranted(tokenID string, servers ...routing.McpServer) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.granted == nil {
		d.granted = map[string][]routing.McpServer{}
	}
	d.granted[tokenID] = servers
}

func (d *fakeDirectory) McpModuleEnabled(context.Context) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.moduleErr != nil {
		return false, d.moduleErr
	}
	return !d.moduleOff, nil
}

func (d *fakeDirectory) set(tokenID string, servers ...routing.McpServer) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.servers[tokenID] = servers
}

func (d *fakeDirectory) setModule(off bool, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.moduleOff, d.moduleErr = off, err
}

func (d *fakeDirectory) setErr(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.err = err
}

// fakeCalls collects call records.
type fakeCalls struct {
	mu   sync.Mutex
	rows []routing.McpToolCall
}

func (c *fakeCalls) InsertMcpToolCall(_ context.Context, row routing.McpToolCall) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rows = append(c.rows, row)
	return nil
}

func (c *fakeCalls) all() []routing.McpToolCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.rows)
}

// fakeBuiltin offers a fixed tool list; its tools answer "<slug>/<tool>" unless
// a tool named in results says otherwise.
type fakeBuiltin struct {
	tools   map[string][]Tool // by server slug; "" = every server
	results map[string]func() (Result, error)
}

func (b *fakeBuiltin) Tools(_ context.Context, _ Principal, srv routing.McpServer) ([]Tool, error) {
	if ts, ok := b.tools[srv.Slug]; ok {
		return ts, nil
	}
	return b.tools[""], nil
}

func (b *fakeBuiltin) Call(_ context.Context, _ Principal, srv routing.McpServer, tool string, _ json.RawMessage) (Result, error) {
	if f, ok := b.results[tool]; ok {
		return f()
	}
	return Result{Content: []Content{{Type: "text", Text: srv.Slug + "/" + tool}}}, nil
}

func tool(name string) Tool {
	return Tool{Name: name, Description: "the " + name + " tool", InputSchema: json.RawMessage(`{"type":"object"}`)}
}

func server(id, slug string) routing.McpServer {
	return routing.McpServer{ID: id, Slug: slug, Name: slug, Kind: fakeKind, Enabled: true}
}

func userToken(id, userID string) auth.Token {
	return auth.Token{ID: id, UserID: userID, Active: true, McpAccess: auth.McpAccessAll}
}

type testEnv struct {
	g          *Gateway
	dir        *fakeDirectory
	calls      *fakeCalls
	builtin    *fakeBuiltin
	http       *httptest.Server
	principals map[string]Principal
	// chats names the chat a token's requests run in (WithChatID), as handleMCP
	// sets it for an agent session's run token.
	chats map[string]string
	logs  *syncBuffer
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// newTestEnv builds a gateway over a fake directory with token "tokA" (user u1)
// and token "tokB" (user u2), both with no servers yet, and serves its handler.
func newTestEnv(t *testing.T, mutate func(*Options)) *testEnv {
	t.Helper()
	e := &testEnv{
		dir:     &fakeDirectory{servers: map[string][]routing.McpServer{}},
		calls:   &fakeCalls{},
		builtin: &fakeBuiltin{tools: map[string][]Tool{"": {tool("x"), tool("y")}}},
		principals: map[string]Principal{
			"tokA": {Token: userToken("tokA", "u1"), Bearer: "secret-a"},
			"tokB": {Token: userToken("tokB", "u2"), Bearer: "secret-b"},
		},
		logs: &syncBuffer{},
	}
	o := Options{
		Directory: e.dir,
		Calls:     e.calls,
		Builtins:  map[string]Builtin{fakeKind: e.builtin},
		Version:   "1.2.3",
	}
	if mutate != nil {
		mutate(&o)
	}
	g, err := New(o)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	g.log = slog.New(slog.NewTextHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	e.g = g
	t.Cleanup(g.Close)
	h := g.Handler()
	e.http = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p, ok := e.principals[r.Header.Get(tokenHeader)]; ok {
			r = r.WithContext(WithPrincipal(r.Context(), p))
		}
		if id, ok := e.chats[r.Header.Get(tokenHeader)]; ok {
			r = r.WithContext(WithChatID(r.Context(), id))
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(e.http.Close)
	return e
}

type tokenTransport struct {
	token string
	base  http.RoundTripper
}

func (tt tokenTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set(tokenHeader, tt.token)
	return tt.base.RoundTrip(r)
}

// connect opens an SDK client session as token on path, pinned to version.
func (e *testEnv) connect(t *testing.T, token, path, version string, impl *mcp.Implementation, opts *mcp.ClientOptions) *mcp.ClientSession {
	t.Helper()
	if impl == nil {
		impl = &mcp.Implementation{Name: "test-client", Version: "0.1"}
	}
	client := mcp.NewClient(impl, opts)
	transport := &mcp.StreamableClientTransport{
		Endpoint:   e.http.URL + path,
		HTTPClient: &http.Client{Transport: tokenTransport{token: token, base: http.DefaultTransport}},
		MaxRetries: -1,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cs, err := client.Connect(ctx, transport, &mcp.ClientSessionOptions{ProtocolVersion: version})
	if err != nil {
		t.Fatalf("connect %s %s: %v", path, version, err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func listNames(t *testing.T, cs *mcp.ClientSession) []string {
	t.Helper()
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	names := make([]string, 0, len(res.Tools))
	for _, tl := range res.Tools {
		names = append(names, tl.Name)
	}
	return names
}

func callText(t *testing.T, cs *mcp.ClientSession, name string) (*mcp.CallToolResult, string) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("tools/call %s: %v", name, err)
	}
	var text strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text.WriteString(tc.Text)
		}
	}
	return res, text.String()
}

// rawPost posts one JSON-RPC body (with extra headers as name/value pairs) and
// returns the response and the first JSON-RPC message in it (plain JSON or the
// first SSE data line).
func (e *testEnv) rawPost(t *testing.T, token, path, version, body string, headerPairs ...string) (*http.Response, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, e.http.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(tokenHeader, token)
	if version != "" {
		req.Header.Set("Mcp-Protocol-Version", version)
	}
	for i := 0; i+1 < len(headerPairs); i += 2 {
		req.Header.Set(headerPairs[i], headerPairs[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	payload := raw
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		payload = nil
		sc := bufio.NewScanner(bytes.NewReader(raw))
		for sc.Scan() {
			if data, ok := strings.CutPrefix(sc.Text(), "data:"); ok {
				payload = []byte(strings.TrimSpace(data))
				break
			}
		}
	}
	var msg map[string]any
	if len(payload) > 0 {
		_ = json.Unmarshal(payload, &msg)
	}
	if msg == nil {
		msg = map[string]any{"_raw": string(raw)}
	}
	return resp, msg
}

func (e *testEnv) rawDo(t *testing.T, method, token, path string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, e.http.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(tokenHeader, token)
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp
}

func initializeBody(version string) string {
	return `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"` + version +
		`","capabilities":{},"clientInfo":{"name":"raw","version":"9"}}}`
}

func TestHandlerBothEras(t *testing.T) {
	e := newTestEnv(t, nil)
	e.builtin.tools = map[string][]Tool{"": {tool("y"), tool("x")}}
	// Directory order is not slug order; the list must be sorted anyway.
	e.dir.set("tokA", server("srv_b", "bb"), server("srv_a", "aa"))
	want := []string{"aa_x", "aa_y", "bb_x", "bb_y"}

	t.Run("2026-07-28", func(t *testing.T) {
		cs := e.connect(t, "tokA", "/mcp", protoModern, nil, nil)
		init := cs.InitializeResult()
		if init.ProtocolVersion != protoModern {
			t.Fatalf("negotiated %q; want %q", init.ProtocolVersion, protoModern)
		}
		// The 2026-07-28 server/discover result reports what initialize does.
		if init.ServerInfo == nil || init.ServerInfo.Name != ServerName || init.ServerInfo.Version != "1.2.3" {
			t.Fatalf("discover serverInfo = %+v; want %s 1.2.3", init.ServerInfo, ServerName)
		}
		caps := init.Capabilities
		if caps == nil || caps.Tools == nil || !caps.Tools.ListChanged {
			t.Fatalf("discover capabilities = %+v; want tools.listChanged", caps)
		}
		// Read the wire keys: the SDK's Logging field is deprecated.
		rawCaps, _ := json.Marshal(caps)
		var capKeys map[string]any
		_ = json.Unmarshal(rawCaps, &capKeys)
		for _, absent := range []string{"prompts", "resources", "logging"} {
			if _, ok := capKeys[absent]; ok {
				t.Fatalf("discover capabilities = %s; want no %s", rawCaps, absent)
			}
		}
		if got := listNames(t, cs); !slices.Equal(got, want) {
			t.Fatalf("tools/list = %v; want %v", got, want)
		}
		res, text := callText(t, cs, "bb_x")
		if res.IsError || text != "bb/x" {
			t.Fatalf("tools/call = %q (isError %v); want bb/x", text, res.IsError)
		}
	})

	t.Run("2025-06-18 client", func(t *testing.T) {
		cs := e.connect(t, "tokA", "/mcp", protoOld, nil, nil)
		if got := cs.InitializeResult().ProtocolVersion; got != protoOld {
			t.Fatalf("negotiated %q; want %q", got, protoOld)
		}
		if got := listNames(t, cs); !slices.Equal(got, want) {
			t.Fatalf("tools/list = %v; want %v", got, want)
		}
		res, text := callText(t, cs, "aa_y")
		if res.IsError || text != "aa/y" {
			t.Fatalf("tools/call = %q (isError %v); want aa/y", text, res.IsError)
		}
	})

	t.Run("2025-06-18 initialize has no session and the GET/DELETE stream is refused", func(t *testing.T) {
		resp, msg := e.rawPost(t, "tokA", "/mcp", "", initializeBody(protoOld))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("initialize status %d (%v); want 200", resp.StatusCode, msg)
		}
		if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" {
			t.Fatalf("Mcp-Session-Id = %q; want none", sid)
		}
		result, _ := msg["result"].(map[string]any)
		if result == nil {
			t.Fatalf("initialize answered %v; want a result", msg)
		}
		if result["protocolVersion"] != protoOld {
			t.Fatalf("protocolVersion = %v; want %s", result["protocolVersion"], protoOld)
		}
		info, _ := result["serverInfo"].(map[string]any)
		if info["name"] != ServerName || info["version"] != "1.2.3" {
			t.Fatalf("serverInfo = %v; want %s 1.2.3", info, ServerName)
		}
		caps, _ := result["capabilities"].(map[string]any)
		tools, _ := caps["tools"].(map[string]any)
		if tools["listChanged"] != true {
			t.Fatalf("capabilities = %v; want tools.listChanged true", caps)
		}
		for _, absent := range []string{"prompts", "resources", "logging"} {
			if _, ok := caps[absent]; ok {
				t.Fatalf("capabilities = %v; want no %s", caps, absent)
			}
		}
		for _, m := range []string{http.MethodGet, http.MethodDelete} {
			if r := e.rawDo(t, m, "tokA", "/mcp"); r.StatusCode != http.StatusMethodNotAllowed {
				t.Fatalf("%s status %d; want 405", m, r.StatusCode)
			}
		}
	})

	t.Run("2024-11-05 over Streamable HTTP initializes", func(t *testing.T) {
		resp, msg := e.rawPost(t, "tokA", "/mcp", "", initializeBody(protoOldest))
		result, _ := msg["result"].(map[string]any)
		if resp.StatusCode != http.StatusOK || result == nil || result["protocolVersion"] != protoOldest {
			t.Fatalf("initialize 2024-11-05: status %d, %v; want 200 with protocolVersion %s", resp.StatusCode, msg, protoOldest)
		}
	})

	t.Run("an unknown revision is rejected", func(t *testing.T) {
		// An older unknown revision fails the SDK's header check.
		resp, msg := e.rawPost(t, "tokA", "/mcp", "2023-01-01", `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("revision 2023-01-01: status %d (%v); want 400", resp.StatusCode, msg)
		}
		// A newer unknown revision, otherwise well-formed, gets the SDK's
		// unsupported-version error with the supported list (clients negotiate
		// down from it).
		body := `{"jsonrpc":"2.0","id":3,"method":"tools/list","params":{"_meta":{` +
			`"io.modelcontextprotocol/protocolVersion":"2099-01-01",` +
			`"io.modelcontextprotocol/clientInfo":{"name":"raw","version":"1"},` +
			`"io.modelcontextprotocol/clientCapabilities":{}}}}`
		resp, msg = e.rawPost(t, "tokA", "/mcp", "2099-01-01", body, "Mcp-Method", "tools/list")
		rpcErr, _ := msg["error"].(map[string]any)
		if resp.StatusCode != http.StatusBadRequest || rpcErr == nil || rpcErr["code"] != float64(-32022) {
			t.Fatalf("revision 2099-01-01: status %d, %v; want 400 with JSON-RPC error -32022", resp.StatusCode, msg)
		}
		// The same request at 2026-07-28 is served, so the refusal above is the
		// version and nothing else.
		body = strings.Replace(body, "2099-01-01", protoModern, 1)
		if resp, msg := e.rawPost(t, "tokA", "/mcp", protoModern, body, "Mcp-Method", "tools/list"); resp.StatusCode != http.StatusOK || msg["result"] == nil {
			t.Fatalf("revision 2026-07-28: status %d, %v; want 200 with a result", resp.StatusCode, msg)
		}
	})
}

func TestAggregateNamingAndSingleServer(t *testing.T) {
	e := newTestEnv(t, nil)
	e.builtin.tools = map[string][]Tool{"": {tool("web_search")}}
	e.dir.set("tokA", server("srv_ws", "ws"))

	for _, version := range []string{protoModern, protoOld} {
		t.Run(version, func(t *testing.T) {
			agg := e.connect(t, "tokA", "/mcp", version, nil, nil)
			if got := listNames(t, agg); !slices.Equal(got, []string{"ws_web_search"}) {
				t.Fatalf("/mcp tools/list = %v; want [ws_web_search]", got)
			}
			single := e.connect(t, "tokA", "/mcp/ws", version, nil, nil)
			if got := listNames(t, single); !slices.Equal(got, []string{"web_search"}) {
				t.Fatalf("/mcp/ws tools/list = %v; want [web_search]", got)
			}
			if _, text := callText(t, single, "web_search"); text != "ws/web_search" {
				t.Fatalf("/mcp/ws call = %q; want ws/web_search", text)
			}

			// A slug outside the effective set and a name that never existed get
			// the same unknown-tool error.
			_, errOutside := agg.CallTool(context.Background(), &mcp.CallToolParams{Name: "zz_x", Arguments: map[string]any{}})
			_, errMissing := agg.CallTool(context.Background(), &mcp.CallToolParams{Name: "ws_nope", Arguments: map[string]any{}})
			var rpcOutside, rpcMissing interface{ Error() string }
			if errOutside == nil || errMissing == nil {
				t.Fatalf("errors = %v, %v; want both unknown-tool errors", errOutside, errMissing)
			}
			rpcOutside, rpcMissing = errOutside, errMissing
			norm := func(s, name string) string { return strings.ReplaceAll(s, name, "NAME") }
			if norm(rpcOutside.Error(), "zz_x") != norm(rpcMissing.Error(), "ws_nope") {
				t.Fatalf("outside-set error %q differs from missing-name error %q", rpcOutside, rpcMissing)
			}
			if !strings.Contains(rpcOutside.Error(), "unknown tool") {
				t.Fatalf("error %q; want the SDK's unknown-tool error", rpcOutside)
			}
		})
	}

	t.Run("an unknown, disabled or ungranted slug is one 404", func(t *testing.T) {
		disabled := server("srv_off", "off")
		disabled.Enabled = false
		e.dir.set("tokA", server("srv_ws", "ws"), disabled)
		e.dir.set("tokB", server("srv_other", "other"))
		var bodies []string
		for _, path := range []string{"/mcp/nope", "/mcp/off", "/mcp/other"} {
			resp, msg := e.rawPost(t, "tokA", path, "", initializeBody(protoOld))
			if resp.StatusCode != http.StatusNotFound {
				t.Fatalf("%s status %d; want 404", path, resp.StatusCode)
			}
			raw, _ := json.Marshal(msg)
			bodies = append(bodies, string(raw))
		}
		if bodies[0] != bodies[1] || bodies[1] != bodies[2] || !strings.Contains(bodies[0], "mcp.not_found") {
			t.Fatalf("404 bodies %v; want one identical mcp.not_found body", bodies)
		}
	})
}

func TestCallRecordWrittenPerCall(t *testing.T) {
	e := newTestEnv(t, func(o *Options) {
		o.Settings = func(srv routing.McpServer) (int, string) {
			if srv.Slug == "lim" {
				return 1, "auto"
			}
			return 30, "auto"
		}
	})
	e.builtin.tools = map[string][]Tool{"": {tool("ok"), tool("bad"), tool("boom")}}
	e.builtin.results = map[string]func() (Result, error){
		"bad":  func() (Result, error) { return ToolError("invalid_arguments", "query missing"), nil },
		"boom": func() (Result, error) { return Result{}, errors.New("provider down") },
	}
	e.dir.set("tokA", server("srv_ws", "ws"), server("srv_lim", "lim"))
	p := e.principals["tokA"]
	p.Token.ProjectID = "prj_1"
	e.principals["tokA"] = p

	longName := strings.Repeat("n", 100)
	modern := e.connect(t, "tokA", "/mcp", protoModern, &mcp.Implementation{Name: longName, Version: "7.0"}, nil)
	for _, name := range []string{"ws_ok", "ws_bad", "ws_boom", "lim_ok", "lim_ok"} {
		callText(t, modern, name)
	}
	if _, err := modern.CallTool(context.Background(), &mcp.CallToolParams{Name: "zz_ok", Arguments: map[string]any{}}); err == nil {
		t.Fatal("call of a slug outside the set succeeded; want an error")
	}
	old := e.connect(t, "tokA", "/mcp/ws", protoOld, &mcp.Implementation{Name: "old-client", Version: "1"}, nil)
	callText(t, old, "ok")

	rows := e.calls.all()
	type want struct{ serverID, slug, tool, endpoint, outcome, code string }
	wants := []want{
		{"srv_ws", "ws", "ok", EndpointAggregate, OutcomeOK, ""},
		{"srv_ws", "ws", "bad", EndpointAggregate, OutcomeToolError, "invalid_arguments"},
		{"srv_ws", "ws", "boom", EndpointAggregate, OutcomeUpstreamError, "upstream_error"},
		{"srv_lim", "lim", "ok", EndpointAggregate, OutcomeOK, ""},
		{"srv_lim", "lim", "ok", EndpointAggregate, OutcomeRateLimited, "rate_limited"},
		{"", "zz", "ok", EndpointAggregate, OutcomeRefused, "unknown_tool"},
		{"srv_ws", "ws", "ok", EndpointServer, OutcomeOK, ""},
	}
	if len(rows) != len(wants) {
		t.Fatalf("got %d rows %+v; want %d", len(rows), rows, len(wants))
	}
	ids := map[string]bool{}
	for i, w := range wants {
		r := rows[i]
		if r.ServerID != w.serverID || r.ServerSlug != w.slug || r.Tool != w.tool || r.Endpoint != w.endpoint ||
			r.Outcome != w.outcome || r.ErrorCode != w.code {
			t.Errorf("row %d = %+v; want %+v", i, r, w)
		}
		if r.UserID != "u1" || r.TokenID != "tokA" || r.ProjectID != "prj_1" || r.ServiceID != "" {
			t.Errorf("row %d identity = user %q token %q project %q service %q", i, r.UserID, r.TokenID, r.ProjectID, r.ServiceID)
		}
		if r.DurationMs < 0 || r.At.IsZero() || r.ID == "" || ids[r.ID] {
			t.Errorf("row %d: duration %d, at %v, id %q (dup %v)", i, r.DurationMs, r.At, r.ID, ids[r.ID])
		}
		ids[r.ID] = true
	}
	for i := range 6 {
		if rows[i].ClientName != longName[:64] || rows[i].ClientVersion != "7.0" {
			t.Errorf("row %d client = %q %q; want the 64-byte prefix and 7.0", i, rows[i].ClientName, rows[i].ClientVersion)
		}
	}
	// An initialize-era client names itself only in initialize.
	if rows[6].ClientName != "" || rows[6].ClientVersion != "" {
		t.Errorf("old-era row client = %q %q; want empty", rows[6].ClientName, rows[6].ClientVersion)
	}

	stored, _ := json.Marshal(rows)
	if strings.Contains(string(stored), "query missing") {
		t.Fatalf("records %s carry call content", stored)
	}
	if strings.Contains(e.logs.String(), "secret-a") {
		t.Fatal("log carries the bearer")
	}
	if !strings.Contains(e.logs.String(), "mcp tool call") {
		t.Fatalf("log %q; want the line %q", e.logs.String(), "mcp tool call")
	}
}

func TestCallRateLimitedAnswersWithRetryHint(t *testing.T) {
	e := newTestEnv(t, func(o *Options) {
		o.Settings = func(routing.McpServer) (int, string) { return 1, "auto" }
	})
	e.dir.set("tokA", server("srv_ws", "ws"))
	cs := e.connect(t, "tokA", "/mcp", protoModern, nil, nil)
	callText(t, cs, "ws_x")
	res, text := callText(t, cs, "ws_x")
	if !res.IsError || !strings.HasPrefix(text, "rate_limited: retry after ") {
		t.Fatalf("second call = %q (isError %v); want a rate_limited tool error with a retry hint", text, res.IsError)
	}
}

func TestDirectoryErrorIs500(t *testing.T) {
	e := newTestEnv(t, nil)
	e.dir.set("tokA", server("srv_ws", "ws"))
	e.dir.setErr(errors.New("store down"))
	for _, path := range []string{"/mcp", "/mcp/ws"} {
		if resp, msg := e.rawPost(t, "tokA", path, "", initializeBody(protoOld)); resp.StatusCode != http.StatusInternalServerError {
			t.Fatalf("%s with a directory error: status %d (%v); want 500", path, resp.StatusCode, msg)
		}
	}
	e.dir.setErr(nil)
	e.dir.setModule(false, errors.New("settings unreadable"))
	if resp, _ := e.rawPost(t, "tokA", "/mcp", "", initializeBody(protoOld)); resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("module read error: status %d; want 500", resp.StatusCode)
	}
	e.dir.setModule(true, nil)
	if resp, _ := e.rawPost(t, "tokA", "/mcp", "", initializeBody(protoOld)); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("module off: status %d; want 404", resp.StatusCode)
	}
	if resp, _ := e.rawPost(t, "nobody", "/mcp", "", initializeBody(protoOld)); resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("no principal in the context: status %d; want 500", resp.StatusCode)
	}
}

// listenClient counts tools/list_changed notifications of one session.
type listenClient struct {
	mu    sync.Mutex
	count int
	ch    chan struct{}
}

func (l *listenClient) handler(context.Context, *mcp.ToolListChangedRequest) {
	l.mu.Lock()
	l.count++
	l.mu.Unlock()
	l.ch <- struct{}{}
}

func (l *listenClient) n() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.count
}

func (l *listenClient) await(t *testing.T, what string) {
	t.Helper()
	select {
	case <-l.ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("no tools/list_changed for %s", what)
	}
}

func TestListChangedReachesOnlyAffectedListenStreams(t *testing.T) {
	e := newTestEnv(t, nil)
	e.dir.set("tokA", server("srv_1", "one"))
	e.dir.set("tokB", server("srv_2", "two"))

	a := &listenClient{ch: make(chan struct{}, 16)}
	b := &listenClient{ch: make(chan struct{}, 16)}
	e.connect(t, "tokA", "/mcp", protoModern, nil, &mcp.ClientOptions{ToolListChangedHandler: a.handler})
	e.connect(t, "tokB", "/mcp", protoModern, nil, &mcp.ClientOptions{ToolListChangedHandler: b.handler})
	deadline := time.Now().Add(5 * time.Second)
	for e.g.listens.size() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("%d listen streams registered; want 2", e.g.listens.size())
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Notifications on one stream arrive in order, so a misrouted earlier
	// notification would show up as a surplus count after the later one.
	e.g.fanOut(Change{TokenIDs: []string{"tokA"}})
	a.await(t, "A after its token changed")
	e.g.fanOut(Change{TokenIDs: []string{"tokB"}})
	b.await(t, "B after its token changed")
	e.g.fanOut(Change{ServerIDs: []string{"srv_2"}})
	b.await(t, "B after its server changed")
	e.g.fanOut(Change{ServerIDs: []string{"srv_1"}})
	a.await(t, "A after its server changed")

	// A server newly granted to A is not yet in A's registered set: the change
	// still reaches A because the set is re-read.
	e.dir.set("tokA", server("srv_1", "one"), server("srv_3", "three"))
	e.g.fanOut(Change{ServerIDs: []string{"srv_3"}})
	a.await(t, "A after a server was newly granted")

	e.g.fanOut(Change{All: true})
	a.await(t, "A after a change for all")
	b.await(t, "B after a change for all")

	time.Sleep(200 * time.Millisecond)
	if a.n() != 4 || b.n() != 3 {
		t.Fatalf("notifications A=%d B=%d; want A=4 B=3", a.n(), b.n())
	}

	// NotifyChanged is the asynchronous entry point.
	e.g.NotifyChanged(Change{TokenIDs: []string{"tokB"}})
	b.await(t, "B after NotifyChanged")

	// An initialize-era client opens no listen stream; nothing registers.
	e.connect(t, "tokA", "/mcp", protoOld, nil, &mcp.ClientOptions{ToolListChangedHandler: a.handler})
	if n := e.g.listens.size(); n != 2 {
		t.Fatalf("%d listen streams after an old-era connect; want 2", n)
	}
}

func TestToolNameTooLongIsSkippedAndLogged(t *testing.T) {
	e := newTestEnv(t, nil)
	long := strings.Repeat("t", 127)
	e.builtin.tools = map[string][]Tool{"": {tool("short"), tool(long), {Name: "arr", InputSchema: json.RawMessage(`{"type":"array"}`)}}}
	e.dir.set("tokA", server("srv_ws", "ws"))
	cs := e.connect(t, "tokA", "/mcp", protoModern, nil, nil)
	if got := listNames(t, cs); !slices.Equal(got, []string{"ws_short"}) {
		t.Fatalf("tools/list = %v; want [ws_short]", got)
	}
	if !strings.Contains(e.logs.String(), "mcp.tool_name_too_long") {
		t.Fatalf("log %q; want mcp.tool_name_too_long", e.logs.String())
	}
	// The unprefixed single-server endpoint still offers the 127-character name.
	single := e.connect(t, "tokA", "/mcp/ws", protoModern, nil, nil)
	if got := listNames(t, single); !slices.Equal(got, []string{"short", long}) {
		t.Fatalf("/mcp/ws tools/list = %v; want the long name and short", got)
	}
}

func TestCallNameComesFromTheBodyNotTheHeader(t *testing.T) {
	e := newTestEnv(t, nil)
	e.dir.set("tokA", server("srv_ws", "ws"))
	called := false
	e.builtin.results = map[string]func() (Result, error){
		"x": func() (Result, error) { called = true; return Result{}, nil },
	}
	meta := `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28",` +
		`"io.modelcontextprotocol/clientInfo":{"name":"raw","version":"1"},` +
		`"io.modelcontextprotocol/clientCapabilities":{}}`
	// The header names a tool in the set, the body one outside it: the SDK
	// refuses the mismatch before dispatch, so the header never authorizes.
	body := `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"zz_x","arguments":{},` + meta + `}}`
	resp, msg := e.rawPost(t, "tokA", "/mcp", protoModern, body, "Mcp-Method", "tools/call", "Mcp-Name", "ws_x")
	rpcErr, _ := msg["error"].(map[string]any)
	if rpcErr == nil || rpcErr["code"] != float64(-32020) || called {
		t.Fatalf("mismatched Mcp-Name: status %d, %v, dispatched %v; want the -32020 header mismatch and no call", resp.StatusCode, msg, called)
	}
	if rows := e.calls.all(); len(rows) != 0 {
		t.Fatalf("records %+v; want none for a request the SDK refused before dispatch", rows)
	}
}

func TestResultAdapterNeverSendsStructured(t *testing.T) {
	e := newTestEnv(t, nil)
	e.dir.set("tokA", server("srv_im", "im"))
	e.builtin.results = map[string]func() (Result, error){
		"x": func() (Result, error) {
			return Result{
				Content: []Content{
					{Type: "text", Text: "done"},
					{Type: "image", Data: []byte{0x89, 'P', 'N', 'G'}, MimeType: "image/png"},
					{Type: "resource", URI: "op://images/img_1", MimeType: "image/png", Data: []byte{1, 2}},
					{Type: "resource", URI: "op://notes/n_1", MimeType: "text/plain", Text: "a note"},
					{Type: "resource", URI: "op://images/img_2", MimeType: "image/png", Data: []byte{3}, Text: "caption"},
				},
				Structured: map[string]string{"hidden": "yes"},
			}, nil
		},
	}
	cs := e.connect(t, "tokA", "/mcp", protoModern, nil, nil)
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "im_x", Arguments: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	if res.StructuredContent != nil {
		t.Fatalf("structuredContent = %v; want none", res.StructuredContent)
	}
	if len(res.Content) != 6 {
		t.Fatalf("content = %+v; want 6 blocks", res.Content)
	}
	if tc, ok := res.Content[0].(*mcp.TextContent); !ok || tc.Text != "done" {
		t.Fatalf("block 0 = %#v; want text done", res.Content[0])
	}
	if ic, ok := res.Content[1].(*mcp.ImageContent); !ok || ic.MIMEType != "image/png" || string(ic.Data) != "\x89PNG" {
		t.Fatalf("block 1 = %#v; want the png image", res.Content[1])
	}
	if er, ok := res.Content[2].(*mcp.EmbeddedResource); !ok || er.Resource.URI != "op://images/img_1" || len(er.Resource.Blob) != 2 {
		t.Fatalf("block 2 = %#v; want the embedded resource", res.Content[2])
	}
	if er, ok := res.Content[3].(*mcp.EmbeddedResource); !ok || er.Resource.Text != "a note" || er.Resource.Blob != nil {
		t.Fatalf("block 3 = %#v; want the text resource", res.Content[3])
	}
	// Text and Data on one resource: Data is the resource, Text follows as
	// its own block, nothing is dropped.
	if er, ok := res.Content[4].(*mcp.EmbeddedResource); !ok || er.Resource.URI != "op://images/img_2" || string(er.Resource.Blob) != "\x03" {
		t.Fatalf("block 4 = %#v; want the blob resource", res.Content[4])
	}
	if tc, ok := res.Content[5].(*mcp.TextContent); !ok || tc.Text != "caption" {
		t.Fatalf("block 5 = %#v; want the resource's text as its own block", res.Content[5])
	}
}

func TestReadOnlyAnnotationOnlyWhenSet(t *testing.T) {
	e := newTestEnv(t, nil)
	ro := tool("ro")
	ro.ReadOnly = true
	saves := tool("saves")
	saves.Hints = &ToolHints{Destructive: false, Idempotent: false}
	idem := tool("idem")
	idem.Hints = &ToolHints{Destructive: true, Idempotent: true}
	e.builtin.tools = map[string][]Tool{"": {ro, tool("rw"), saves, idem}}
	e.dir.set("tokA", server("srv_ws", "ws"))
	cs := e.connect(t, "tokA", "/mcp", protoModern, nil, nil)
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil || len(res.Tools) != 4 {
		t.Fatalf("tools/list = %+v, %v; want 4 tools", res, err)
	}
	wire := map[string]string{}
	for _, tl := range res.Tools {
		raw, err := json.Marshal(tl.Annotations)
		if err != nil {
			t.Fatal(err)
		}
		wire[tl.Name] = string(raw)
	}
	// A tool without Hints keeps exactly its former annotations.
	for name, want := range map[string]string{
		"ws_ro":    `{"idempotentHint":false,"readOnlyHint":true}`,
		"ws_rw":    `null`,
		"ws_saves": `{"destructiveHint":false,"idempotentHint":false,"readOnlyHint":false}`,
		"ws_idem":  `{"destructiveHint":true,"idempotentHint":true,"readOnlyHint":false}`,
	} {
		if wire[name] != want {
			t.Errorf("%s annotations = %s; want %s", name, wire[name], want)
		}
	}
}

// TestUnknownToolCallsAreRateLimited: calls refused as unknown_tool count
// against a per-principal limit (defaultCallsPerMinute) before they are
// recorded, so a caller looping random names cannot write unbounded call
// records. Over it the call is answered rate_limited and not recorded; other
// principals and known tools keep their own limits.
func TestUnknownToolCallsAreRateLimited(t *testing.T) {
	e := newTestEnv(t, nil)
	e.dir.set("tokA", server("srv_ws", "ws"))
	e.dir.set("tokB", server("srv_ws", "ws"))
	cs := e.connect(t, "tokA", "/mcp", protoModern, nil, nil)
	ctx := context.Background()
	for i := range defaultCallsPerMinute {
		if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: fmt.Sprintf("zz_t%d", i), Arguments: map[string]any{}}); err == nil {
			t.Fatalf("unknown call %d succeeded", i)
		}
	}
	if res, text := callText(t, cs, "zz_more"); !res.IsError || !strings.HasPrefix(text, "rate_limited:") {
		t.Fatalf("over the limit = %+v %q; want the rate_limited tool error", res, text)
	}
	if n := len(e.calls.all()); n != defaultCallsPerMinute {
		t.Fatalf("records = %d, want %d", n, defaultCallsPerMinute)
	}
	if res, _ := callText(t, cs, "ws_x"); res.IsError {
		t.Fatalf("a known tool was limited by the unknown-tool budget: %+v", res)
	}
	other := e.connect(t, "tokB", "/mcp", protoModern, nil, nil)
	if _, err := other.CallTool(ctx, &mcp.CallToolParams{Name: "zz_b", Arguments: map[string]any{}}); err == nil {
		t.Fatal("another principal's unknown call succeeded")
	}
	if n := len(e.calls.all()); n != defaultCallsPerMinute+2 {
		t.Fatalf("records after the known and the other principal's call = %d, want %d", n, defaultCallsPerMinute+2)
	}
	// In-process refusals share the budget.
	r, err := e.g.CallTool(ctx, e.principals["tokA"], EndpointChat, "zz_inproc", json.RawMessage(`{}`))
	if err != nil || r.ErrorCode != codeRateLimited {
		t.Fatalf("in-process over the limit = %+v, %v", r, err)
	}
	if n := len(e.calls.all()); n != defaultCallsPerMinute+2 {
		t.Fatalf("an in-process refusal over the limit was recorded (%d rows)", n)
	}
}

// TestHandlerBuiltOnce: the SDK handler is built once per Gateway, not per
// request (handleMCP asks for it on every request).
func TestHandlerBuiltOnce(t *testing.T) {
	e := newTestEnv(t, nil)
	a, ok1 := e.g.Handler().(*gatewayHandler)
	b, ok2 := e.g.Handler().(*gatewayHandler)
	if !ok1 || !ok2 || a != b {
		t.Fatalf("Handler() returned %p and %p; want one shared handler", a, b)
	}
}

// keptFiles is a KeepFile that records what it was given and answers with a
// reference line, or with the replacement/error a test sets per content type.
type keptFiles struct {
	mu    sync.Mutex
	kept  []string // "<chat>:<type>:<mime>:<bytes>"
	reply map[string]func() (Content, error)
}

func (k *keptFiles) keep(_ context.Context, p Principal, chatID string, c Content) (Content, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.kept = append(k.kept, fmt.Sprintf("%s:%s:%s:%s:%d", p.Token.ID, chatID, c.Type, c.MimeType, len(c.Data)))
	if f, ok := k.reply[c.Type]; ok {
		return f()
	}
	return Content{Type: "text", Text: fmt.Sprintf("[file blob_%d %s]", len(k.kept), c.Type)}, nil
}

func (k *keptFiles) all() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.kept)
}

// binaryResult is a result of every content kind KeepFile looks at.
func binaryResult() (Result, error) {
	return Result{Content: []Content{
		{Type: "text", Text: "done"},
		{Type: "image", Data: []byte{0x89, 'P', 'N', 'G'}, MimeType: "image/png"},
		{Type: "audio", Data: []byte{1, 2, 3}, MimeType: "audio/wav"},
		{Type: "resource", URI: "op://files/r.pdf", MimeType: "application/pdf", Data: []byte("%PDF-")},
		{Type: "resource", URI: "op://notes/n_1", MimeType: "text/plain", Text: "a note"},
		{Type: "audio", MimeType: "audio/wav"}, // empty: nothing to keep
	}}, nil
}

func newKeepEnv(t *testing.T, k *keptFiles) *testEnv {
	t.Helper()
	e := newTestEnv(t, func(o *Options) { o.KeepFile = k.keep })
	agent := userToken("tokRun", "u1")
	agent.AgentSessionID = "ags_1"
	e.principals["tokRun"] = Principal{Token: agent, Bearer: "secret-run"}
	e.principals["tokNoChat"] = Principal{Token: agent, Bearer: "secret-run"}
	e.chats = map[string]string{"tokRun": "chat_1", "tokA": "chat_1"}
	for _, tok := range []string{"tokRun", "tokNoChat", "tokA"} {
		e.dir.set(tok, server("srv_f", "f"))
	}
	e.builtin.results = map[string]func() (Result, error){"x": binaryResult}
	return e
}

// An agent session's call inside its chat gets references for its binary
// results: audio and a binary resource are replaced by the line, an image stays
// and gets the line after it; text, a textual resource and empty binary content
// are left alone.
func TestAgentBinaryResultsBecomeReferences(t *testing.T) {
	k := &keptFiles{}
	e := newKeepEnv(t, k)
	cs := e.connect(t, "tokRun", "/mcp", protoModern, nil, nil)
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "f_x", Arguments: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"tokRun:chat_1:image:image/png:4", "tokRun:chat_1:audio:audio/wav:3", "tokRun:chat_1:resource:application/pdf:5"}
	if got := k.all(); !slices.Equal(got, want) {
		t.Fatalf("kept %v, want %v", got, want)
	}
	if len(res.Content) != 7 {
		t.Fatalf("content = %#v; want 7 blocks", res.Content)
	}
	if tc, ok := res.Content[0].(*mcp.TextContent); !ok || tc.Text != "done" {
		t.Fatalf("block 0 = %#v", res.Content[0])
	}
	if ic, ok := res.Content[1].(*mcp.ImageContent); !ok || string(ic.Data) != "\x89PNG" {
		t.Fatalf("block 1 = %#v; want the image inline", res.Content[1])
	}
	for i, line := range map[int]string{2: "[file blob_1 image]", 3: "[file blob_2 audio]", 4: "[file blob_3 resource]"} {
		if tc, ok := res.Content[i].(*mcp.TextContent); !ok || tc.Text != line {
			t.Fatalf("block %d = %#v; want %q", i, res.Content[i], line)
		}
	}
	if er, ok := res.Content[5].(*mcp.EmbeddedResource); !ok || er.Resource.Text != "a note" {
		t.Fatalf("block 5 = %#v; want the text resource", res.Content[5])
	}
	if ac, ok := res.Content[6].(*mcp.AudioContent); !ok || len(ac.Data) != 0 {
		t.Fatalf("block 6 = %#v; want the empty audio as it came", res.Content[6])
	}
}

// A built-in's Content.Name has no wire form, yet the kept file is named by
// it: the tool handler hands the names to keepFiles, which sees only the wire
// result. The wire block itself carries nothing new.
func TestKeptFileCarriesTheBuiltinsName(t *testing.T) {
	var mu sync.Mutex
	var names []string
	e := newTestEnv(t, func(o *Options) {
		o.KeepFile = func(_ context.Context, _ Principal, _ string, c Content) (Content, error) {
			mu.Lock()
			defer mu.Unlock()
			names = append(names, c.Name+"|"+FileName(c))
			return Content{Type: "text", Text: "[kept]"}, nil
		}
	})
	agent := userToken("tokRun", "u1")
	agent.AgentSessionID = "ags_1"
	e.principals["tokRun"] = Principal{Token: agent, Bearer: "secret-run"}
	e.chats = map[string]string{"tokRun": "chat_1", "tokA": "chat_1"}
	e.dir.set("tokRun", server("srv_f", "f"))
	e.dir.set("tokA", server("srv_f", "f"))
	e.builtin.results = map[string]func() (Result, error){"x": func() (Result, error) {
		return Result{Content: []Content{
			{Type: "resource", URI: "https://x.test/download?id=5", MimeType: "application/pdf", Data: []byte("%PDF-"), Name: "report.pdf"},
			{Type: "resource", URI: "https://x.test/plain.pdf", MimeType: "application/pdf", Data: []byte("%PDF-")},
		}}, nil
	}}
	cs := e.connect(t, "tokRun", "/mcp", protoModern, nil, nil)
	if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "f_x", Arguments: map[string]any{}}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got := slices.Clone(names)
	mu.Unlock()
	if want := []string{"report.pdf|report.pdf", "|plain.pdf"}; !slices.Equal(got, want) {
		t.Fatalf("kept names %q, want %q", got, want)
	}
	// Outside the agent's chat the bytes go out as they are, without the name.
	res, err := e.connect(t, "tokA", "/mcp", protoModern, nil, nil).CallTool(context.Background(), &mcp.CallToolParams{Name: "f_x", Arguments: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(res.Content[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "report.pdf") {
		t.Errorf("the name reached the wire: %s", raw)
	}
}

// Outside an agent session's chat nothing is kept: a user token in a chat, and
// an agent session whose chat was not established, get the bytes inline.
func TestBinaryResultsStayInlineOutsideAnAgentChat(t *testing.T) {
	k := &keptFiles{}
	e := newKeepEnv(t, k)
	for _, tok := range []string{"tokA", "tokNoChat"} {
		cs := e.connect(t, tok, "/mcp", protoModern, nil, nil)
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "f_x", Arguments: map[string]any{}})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Content) != 6 {
			t.Fatalf("%s: content = %#v; want the 6 blocks unchanged", tok, res.Content)
		}
		if er, ok := res.Content[3].(*mcp.EmbeddedResource); !ok || string(er.Resource.Blob) != "%PDF-" {
			t.Fatalf("%s: block 3 = %#v; want the pdf inline", tok, res.Content[3])
		}
	}
	if got := k.all(); len(got) != 0 {
		t.Fatalf("kept %v outside an agent chat", got)
	}
}

// A content KeepFile cannot keep stays inline (the call is not failed), and an
// empty replacement for an image adds no line.
func TestKeepFileFailureLeavesContentInline(t *testing.T) {
	k := &keptFiles{reply: map[string]func() (Content, error){
		"image":    func() (Content, error) { return Content{}, nil },
		"resource": func() (Content, error) { return Content{}, errors.New("store down") },
	}}
	e := newKeepEnv(t, k)
	cs := e.connect(t, "tokRun", "/mcp", protoModern, nil, nil)
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "f_x", Arguments: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError || len(res.Content) != 6 {
		t.Fatalf("content = %#v; want 6 blocks, no error", res.Content)
	}
	if _, ok := res.Content[1].(*mcp.ImageContent); !ok {
		t.Fatalf("block 1 = %#v; want the image", res.Content[1])
	}
	if tc, ok := res.Content[2].(*mcp.TextContent); !ok || tc.Text != "[file blob_2 audio]" {
		t.Fatalf("block 2 = %#v; want the audio's line right after the image", res.Content[2])
	}
	if er, ok := res.Content[3].(*mcp.EmbeddedResource); !ok || string(er.Resource.Blob) != "%PDF-" {
		t.Fatalf("block 3 = %#v; want the pdf inline after a failed keep", res.Content[3])
	}
	if !strings.Contains(e.logs.String(), "store down") {
		t.Fatalf("the failed keep was not logged: %s", e.logs.String())
	}
}

// A keep refused by the chat's access (a reader-only member's session) is
// expected: logged at debug, not warn. Any other failure stays a warning.
func TestRefusedKeepLogsAtDebug(t *testing.T) {
	k := &keptFiles{reply: map[string]func() (Content, error){
		"audio":    func() (Content, error) { return Content{}, fmt.Errorf("%w: reader", ErrKeepRefused) },
		"resource": func() (Content, error) { return Content{}, errors.New("store down") },
	}}
	e := newKeepEnv(t, k)
	cs := e.connect(t, "tokRun", "/mcp", protoModern, nil, nil)
	if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "f_x", Arguments: map[string]any{}}); err != nil {
		t.Fatal(err)
	}
	var refused, failed string
	for line := range strings.SplitSeq(e.logs.String(), "\n") {
		switch {
		case strings.Contains(line, "mcp.keep_file_failed") && strings.Contains(line, "type=audio"):
			refused = line
		case strings.Contains(line, "mcp.keep_file_failed") && strings.Contains(line, "type=resource"):
			failed = line
		}
	}
	if !strings.Contains(refused, "level=DEBUG") || !strings.Contains(failed, "level=WARN") {
		t.Fatalf("refused = %q, failed = %q; want DEBUG and WARN", refused, failed)
	}
}
