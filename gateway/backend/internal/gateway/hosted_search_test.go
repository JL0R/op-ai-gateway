// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/compat"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/websearch"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/usage"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// hostedStub is a scripted upstream: script answers round n (0-based) of the
// request it is given; every request is recorded. Streaming replays the
// answer as reasoning, text deltas, tool calls and the usage.
type hostedStub struct {
	mu     sync.Mutex
	reqs   []inference.Request
	script func(n int, req inference.Request) provider.Response
	// beforeRound, when set, runs before round n answers (a test cancels there).
	beforeRound func(n int)
}

func (h *hostedStub) answer(req inference.Request) provider.Response {
	h.mu.Lock()
	n := len(h.reqs)
	h.reqs = append(h.reqs, req)
	h.mu.Unlock()
	if h.beforeRound != nil {
		h.beforeRound(n)
	}
	return h.script(n, req)
}

// reset forgets the recorded requests, so the script starts at round 0 again.
func (h *hostedStub) reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reqs = nil
}

func (h *hostedStub) requests() []inference.Request {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.reqs)
}

func (h *hostedStub) Complete(ctx context.Context, _ routing.Target, req inference.Request) (provider.Response, error) {
	resp := h.answer(req)
	if err := ctx.Err(); err != nil {
		return provider.Response{}, err
	}
	return resp, nil
}

func (h *hostedStub) CompleteStream(ctx context.Context, _ routing.Target, req inference.Request, emit provider.StreamEmit) error {
	resp := h.answer(req)
	if err := ctx.Err(); err != nil {
		return err
	}
	if resp.Reasoning != "" {
		if err := emit(inference.StreamEvent{Type: inference.StreamEventTextDelta, Reasoning: resp.Reasoning}); err != nil {
			return err
		}
	}
	for _, part := range strings.SplitAfter(resp.Text, " ") {
		if part == "" {
			continue
		}
		if err := emit(inference.StreamEvent{Type: inference.StreamEventTextDelta, Text: part}); err != nil {
			return err
		}
	}
	for i := range resp.ToolCalls {
		if err := emit(inference.StreamEvent{Type: inference.StreamEventToolCall, ToolCall: &resp.ToolCalls[i]}); err != nil {
			return err
		}
	}
	u := resp.Usage
	return emit(inference.StreamEvent{Type: inference.StreamEventCompleted, Usage: &u})
}

// hostedCalls collects the MCP call records.
type hostedCalls struct {
	mu   sync.Mutex
	rows []routing.McpToolCall
}

func (c *hostedCalls) InsertMcpToolCall(_ context.Context, row routing.McpToolCall) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rows = append(c.rows, row)
	return nil
}

func (c *hostedCalls) all() []routing.McpToolCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.rows)
}

// hostedSearx is a SearXNG stand-in answering every query with hits.
type hostedSearx struct {
	srv     *httptest.Server
	mu      sync.Mutex
	queries []string
	hits    []websearch.Hit
	delay   time.Duration
	// lastRange is the latest request's time_range.
	lastRange string
	// onQuery, when set, runs as each query arrives.
	onQuery func()
	// status, when set, is the HTTP status of every answer (no body).
	status int
}

func newHostedSearx(t *testing.T, hits ...websearch.Hit) *hostedSearx {
	t.Helper()
	s := &hostedSearx{hits: hits}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.queries = append(s.queries, r.URL.Query().Get("q"))
		s.lastRange = r.URL.Query().Get("time_range")
		delay, onQuery, status := s.delay, s.onQuery, s.status
		s.mu.Unlock()
		if onQuery != nil {
			onQuery()
		}
		time.Sleep(delay)
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		rows := []map[string]string{}
		for _, h := range s.hits {
			rows = append(rows, map[string]string{"url": h.URL, "title": h.Title, "content": h.Snippet, "publishedDate": h.PageAge})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": rows})
	}))
	t.Cleanup(s.srv.Close)
	return s
}

// lastFreshness is the freshness of the latest query, as SearXNG's time_range.
func (s *hostedSearx) lastFreshness() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastRange
}

func (s *hostedSearx) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.queries)
}

const (
	hostedSecret = "hosted-secret"
	plainSecret  = "plain-secret"
	hostedSrvID  = "srv_ws"
)

type hostedEnv struct {
	srv      *Server
	stub     *hostedStub
	dir      *fakeMCPDirectory
	calls    *hostedCalls
	searx    *hostedSearx
	recorder *usage.Recorder
	wsServer routing.McpServer
}

// newHostedEnv serves a gateway whose qwen-coder target (a local mock
// application on the translate path) answers with stub. Token hosted-secret
// (tok_hosted) names the web search instance srv_ws, granted and enabled, over
// a SearXNG stand-in; plain-secret (tok_plain) has no setting.
func newHostedEnv(t *testing.T, stub *hostedStub, settings map[string]any, hits ...websearch.Hit) *hostedEnv {
	t.Helper()
	return newHostedEnvOn(t, newStreamTestServerWithProvider(stub), stub, settings, hits...)
}

// newHostedEnvOn is newHostedEnv on a server the caller built (a native
// passthrough test server; stub may then be nil).
func newHostedEnvOn(t *testing.T, srv *Server, stub *hostedStub, settings map[string]any, hits ...websearch.Hit) *hostedEnv {
	t.Helper()
	e := &hostedEnv{stub: stub, dir: &fakeMCPDirectory{servers: map[string][]routing.McpServer{}}, calls: &hostedCalls{}}
	e.searx = newHostedSearx(t, hits...)
	set := map[string]any{"provider": "searxng", "searxng_url": e.searx.srv.URL, "filter_mode": "blocklist", "domains": []string{}}
	for k, v := range settings {
		set[k] = v
	}
	raw, err := json.Marshal(set)
	if err != nil {
		t.Fatal(err)
	}
	e.wsServer = routing.McpServer{ID: hostedSrvID, Slug: "web", Name: "web", Kind: mcpconf.KindWebSearch, Enabled: true, Settings: raw}
	e.dir.setGranted("tok_hosted", e.wsServer)

	e.srv = srv
	e.recorder = e.srv.Usage.(*usage.Recorder)
	tokens := auth.NewTokenStore()
	tokens.AddPlainToken(auth.Token{ID: "tok_hosted", UserID: "usr_dev", Name: "Hosted", Active: true, Scopes: []string{scopeGatewayUse}, HostedWebSearchServerID: hostedSrvID}, hostedSecret)
	tokens.AddPlainToken(auth.Token{ID: "tok_plain", UserID: "usr_dev", Name: "Plain", Active: true, Scopes: []string{scopeGatewayUse}}, plainSecret)
	e.srv.Tokens = tokens
	g, err := mcpgw.New(mcpgw.Options{
		Directory: e.dir,
		Calls:     e.calls,
		Builtins:  map[string]mcpgw.Builtin{mcpconf.KindWebSearch: websearch.New(websearch.Options{})},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.srv.mcp, e.srv.mcpDirectory = g, e.dir
	return e
}

func (e *hostedEnv) post(t *testing.T, secret, body string) *httptest.ResponseRecorder {
	t.Helper()
	return e.postWith(t, secret, body, nil)
}

func (e *hostedEnv) postWith(t *testing.T, secret, body string, header http.Header) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	for k, v := range header {
		req.Header[k] = v
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	return rec
}

// captureLogs routes slog to a buffer for the test.
func captureLogs(t *testing.T) *syncLogBuffer {
	t.Helper()
	buf := &syncLogBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

var (
	goldenReqID     = regexp.MustCompile(`req_\d+_\d+`)
	goldenCreatedAt = regexp.MustCompile(`"created_at":\d+`)
)

// normalizeGolden replaces the per-request ids and timestamps.
func normalizeGolden(s string) string {
	s = goldenReqID.ReplaceAllString(s, "req_ID")
	return goldenCreatedAt.ReplaceAllString(s, `"created_at":0`)
}

// hostedGoldenBody is a Codex-like body: a hosted web search tool with a
// domain filter, a client function tool, and an earlier web_search_call.
const hostedGoldenBody = `{"model":"qwen-coder","stream":%s,"instructions":"be brief","tools":[{"type":"function","name":"shell","parameters":{"type":"object"}},{"type":"web_search","filters":{"allowed_domains":["a.com"]}}],"input":[
	{"type":"message","role":"user","content":[{"type":"input_text","text":"find x"}]},
	{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"search","query":"x"}},
	{"type":"message","role":"assistant","content":[{"type":"output_text","text":"x is y"}]},
	{"type":"message","role":"user","content":[{"type":"input_text","text":"and z?"}]}]}`

func goldenScript(n int, req inference.Request) provider.Response {
	if n%2 == 0 {
		return provider.Response{Reasoning: "think", Text: "z is w", Usage: inference.Usage{InputTokens: 3, OutputTokens: 4, TotalTokens: 7}}
	}
	return provider.Response{ToolCalls: []inference.ToolCall{{ID: "call_1", Name: "shell", Arguments: `{"cmd":"ls"}`}}, Usage: inference.Usage{InputTokens: 1, OutputTokens: 2, TotalTokens: 3}}
}

// hostedGoldenRun runs the golden body (streaming and not, text and tool
// answers) with secret and returns the normalized client bodies and upstream
// requests.
func hostedGoldenRun(t *testing.T, e *hostedEnv, secret string) string {
	t.Helper()
	e.stub.reset()
	var out strings.Builder
	for _, stream := range []string{"true", "false"} {
		for range 2 {
			before := len(e.stub.requests())
			rec := e.post(t, secret, strings.Replace(hostedGoldenBody, "%s", stream, 1))
			out.WriteString("== stream=" + stream + " client\n" + rec.Body.String() + "\n")
			for _, r := range e.stub.requests()[before:] {
				b, _ := json.Marshal(r)
				out.WriteString("== upstream\n" + string(b) + "\n")
			}
		}
	}
	return normalizeGolden(out.String())
}

const hostedGoldenFile = "testdata/hosted_search_off.golden"

// TestHostedSearchOffMatchesGolden pins today's translate output for a body
// carrying a hosted web search tool: with the token setting off the client
// bodies and the upstream requests stay byte-identical to the golden file,
// which was written before hosted web search existed. Regenerate with
// UPDATE_GOLDEN=1 only for an intended change of the translate path.
func TestHostedSearchOffMatchesGolden(t *testing.T) {
	e := newHostedEnv(t, &hostedStub{script: goldenScript}, nil)
	got := hostedGoldenRun(t, e, plainSecret)
	if os.Getenv("UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile(hostedGoldenFile, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(hostedGoldenFile)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("translate output with the setting off differs from the golden file:\n%s", firstDiff(got, string(want)))
	}
}

func firstDiff(a, b string) string {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			lo := max(0, i-200)
			return "got:  ..." + a[lo:min(len(a), i+200)] + "\nwant: ..." + b[lo:min(len(b), i+200)]
		}
	}
	return fmt.Sprintf("one is a prefix of the other: got %d bytes, want %d bytes", len(a), len(b))
}

func hasTool(req inference.Request, name string) bool {
	return slices.ContainsFunc(req.Tools, func(t inference.Tool) bool { return t.Name == name })
}

func searchCall(id, query string) inference.ToolCall {
	return inference.ToolCall{ID: id, Name: hostedToolSearch, Arguments: `{"query":"` + query + `"}`}
}

func usageOf(in int) inference.Usage {
	return inference.Usage{InputTokens: in, OutputTokens: 1, TotalTokens: in + 1}
}

// alwaysSearch calls web_search while it is offered and answers otherwise.
func alwaysSearch(n int, req inference.Request) provider.Response {
	if hasTool(req, hostedToolSearch) {
		return provider.Response{ToolCalls: []inference.ToolCall{searchCall("call_"+strings.Repeat("x", n+1), "q")}, Usage: usageOf(1)}
	}
	return provider.Response{Text: "done", Usage: usageOf(1)}
}

// scripted answers round n with rounds[n], and with "done" past the end.
func scripted(rounds ...provider.Response) func(int, inference.Request) provider.Response {
	return func(n int, _ inference.Request) provider.Response {
		if n < len(rounds) {
			return rounds[n]
		}
		return provider.Response{Text: "done", Usage: usageOf(1)}
	}
}

const hostedSimpleBody = `{"model":"qwen-coder","stream":%s,"tools":[{"type":"web_search"}],"input":"look it up"}`

func simpleBody(stream bool) string {
	if stream {
		return strings.Replace(hostedSimpleBody, "%s", "true", 1)
	}
	return strings.Replace(hostedSimpleBody, "%s", "false", 1)
}

func hostedToken() auth.Token {
	return auth.Token{ID: "tok_hosted", UserID: "usr_dev", Active: true, HostedWebSearchServerID: hostedSrvID}
}

var localTarget = routing.Target{Provider: routing.ProviderMock}

func TestHostedSearchActivation(t *testing.T) {
	e := newHostedEnv(t, &hostedStub{script: goldenScript}, nil)
	ctx := context.Background()
	spec := compatSpec()

	// Setting off: inactive, and the translate output is today's (golden).
	if _, ok := e.srv.hostedSearchFor(ctx, auth.Token{ID: "tok_plain"}, localTarget, inference.APIFlavorOpenAIResponses, spec); ok {
		t.Fatal("active without the token setting")
	}
	// No hosted tool in the request: inactive.
	if _, ok := e.srv.hostedSearchFor(ctx, hostedToken(), localTarget, inference.APIFlavorOpenAIResponses, specNone()); ok {
		t.Fatal("active without a hosted tool in the request")
	}
	// The native vendor searches itself.
	if _, ok := e.srv.hostedSearchFor(ctx, hostedToken(), routing.Target{Provider: routing.ProviderVendorOpenAI}, inference.APIFlavorOpenAIResponses, spec); ok {
		t.Fatal("active on an OpenAI vendor target")
	}
	if _, ok := e.srv.hostedSearchFor(ctx, hostedToken(), routing.Target{Provider: routing.ProviderVendorAnthropic}, inference.APIFlavorAnthropicMessages, spec); ok {
		t.Fatal("active on an Anthropic vendor target for Messages")
	}
	// Local target, granted web search instance: active, cap 5, client narrowing kept.
	hs, ok := e.srv.hostedSearchFor(ctx, hostedToken(), localTarget, inference.APIFlavorOpenAIResponses, spec)
	if !ok || hs.server.ID != hostedSrvID || hs.maxSearches != hostedMaxSearches || len(hs.extra) != 1 || hs.extra[0].Mode != mcpconf.FilterAllowlist {
		t.Fatalf("hostedSearchFor = %+v, %v; want active on srv_ws with cap 5 and the client allowlist", hs, ok)
	}
	// End to end: the injected tools reach the model next to the client's.
	before := len(e.stub.requests())
	e.post(t, hostedSecret, strings.Replace(hostedGoldenBody, "%s", "false", 1))
	up := e.stub.requests()[before]
	if !hasTool(up, "shell") || !hasTool(up, hostedToolSearch) || !hasTool(up, hostedToolOpenPage) {
		t.Fatalf("upstream tools %+v; want shell, web_search and open_page", up.Tools)
	}

	// Lapsed, disabled or wrong-kind instance: inactive with a log line, and the
	// request behaves exactly as today.
	disabled := e.wsServer
	disabled.Enabled = false
	images := e.wsServer
	images.Kind = mcpconf.KindImages
	for _, tc := range []struct {
		name    string
		granted []routing.McpServer
		reason  string
	}{
		{"grant lapsed", nil, "not_granted"},
		{"instance disabled", []routing.McpServer{disabled}, "not_granted"},
		{"not a web search server", []routing.McpServer{images}, "kind_invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			e.dir.setGranted("tok_hosted", tc.granted...)
			defer e.dir.setGranted("tok_hosted", e.wsServer)
			if _, ok := e.srv.hostedSearchFor(ctx, hostedToken(), localTarget, inference.APIFlavorOpenAIResponses, spec); ok {
				t.Fatal("active")
			}
			if l := logs.String(); !strings.Contains(l, hostedInactiveCode) || !strings.Contains(l, "reason="+tc.reason) {
				t.Fatalf("logs %q; want %s with reason %s", l, hostedInactiveCode, tc.reason)
			}
			assertGolden(t, hostedGoldenRun(t, e, hostedSecret))
		})
	}

	// A directory read error fails closed.
	e.dir.setErrs(nil, context.DeadlineExceeded)
	if _, ok := e.srv.hostedSearchFor(ctx, hostedToken(), localTarget, inference.APIFlavorOpenAIResponses, spec); ok {
		t.Fatal("active although the grant could not be read")
	}
	e.dir.setErrs(nil, nil)

	// Client max_uses lowers the cap, never raises it.
	low := spec
	low.MaxUses = 2
	if hs, _ := e.srv.hostedSearchFor(ctx, hostedToken(), localTarget, inference.APIFlavorAnthropicMessages, low); hs == nil || hs.maxSearches != 2 {
		t.Fatalf("max_uses 2: %+v; want cap 2", hs)
	}
	high := spec
	high.MaxUses = 50
	if hs, _ := e.srv.hostedSearchFor(ctx, hostedToken(), localTarget, inference.APIFlavorAnthropicMessages, high); hs == nil || hs.maxSearches != hostedMaxSearches {
		t.Fatalf("max_uses 50: %+v; want cap 5", hs)
	}
}

func assertGolden(t *testing.T, got string) {
	t.Helper()
	want, err := os.ReadFile(hostedGoldenFile)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("output differs from today's translate output:\n%s", firstDiff(got, string(want)))
	}
}

func compatSpec() compat.HostedWebSearch {
	return compat.HostedWebSearch{Present: true, AllowedDomains: []string{"a.com"}}
}

func specNone() compat.HostedWebSearch { return compat.HostedWebSearch{} }

func TestHostedSearchRoundLimit(t *testing.T) {
	for _, stream := range []bool{false, true} {
		e := newHostedEnv(t, &hostedStub{script: alwaysSearch}, nil, websearch.Hit{URL: "https://a.com/1", Title: "A", Snippet: "s"})
		e.post(t, hostedSecret, simpleBody(stream))
		reqs := e.stub.requests()
		if len(reqs) != hostedMaxSearches+1 || e.searx.count() != hostedMaxSearches {
			t.Fatalf("stream=%v: %d rounds, %d searches; want 6 rounds and 5 searches", stream, len(reqs), e.searx.count())
		}
		for i, r := range reqs {
			if offered := hasTool(r, hostedToolSearch); offered != (i < hostedMaxSearches) {
				t.Fatalf("stream=%v: round %d offers web_search = %v", stream, i+1, offered)
			}
		}
	}

	// The cap follows max_uses (Anthropic's, the only flavor that has it).
	e := newHostedEnv(t, &hostedStub{script: alwaysSearch}, nil)
	spec := compatSpec()
	spec.MaxUses = 2
	hs, ok := e.srv.hostedSearchFor(context.Background(), hostedToken(), localTarget, inference.APIFlavorOpenAIResponses, spec)
	if !ok {
		t.Fatal("inactive")
	}
	req := inference.Request{Model: "qwen-coder", Messages: []inference.Message{{Role: inference.RoleUser, Content: []inference.ContentPart{{Type: inference.ContentText, Text: "q"}}}}}
	hs.injectTools(context.Background(), &req)
	rounds := 0
	resp, err := hs.run(context.Background(), e.srv, req, func(rq *inference.Request) (provider.Response, error) {
		rounds++
		return alwaysSearch(rounds-1, *rq), nil
	}, nopSink{})
	if err != nil || resp.Text != "done" || hs.used != 2 || rounds != 3 || e.searx.count() != 2 {
		t.Fatalf("max_uses 2: resp %+v err %v used %d rounds %d searches %d; want 2 searches in 3 rounds", resp, err, hs.used, rounds, e.searx.count())
	}
}

type nopSink struct{}

func (nopSink) roundEnd(provider.Response)  {}
func (nopSink) searchStarted(hostedOutcome) {}
func (nopSink) searchDone(hostedOutcome)    {}
func (nopSink) answerText(string)           {}
func (nopSink) searchRefused(hostedOutcome) {}

// assertTranscript checks that every tool call of every assistant message is
// answered by a tool message right after it.
func assertTranscript(t *testing.T, msgs []inference.Message) {
	t.Helper()
	for i, m := range msgs {
		if m.Role != inference.RoleAssistant || len(m.ToolCalls) == 0 {
			continue
		}
		for j, c := range m.ToolCalls {
			k := i + 1 + j
			if k >= len(msgs) || msgs[k].Role != inference.RoleTool || msgs[k].ToolCallID != c.ID {
				t.Fatalf("call %s (%d of message %d) has no result right after it", c.ID, j, i)
			}
		}
	}
}

func toolResults(msgs []inference.Message) []string {
	var out []string
	for _, m := range msgs {
		if m.Role == inference.RoleTool {
			out = append(out, m.Text())
		}
	}
	return out
}

func TestHostedSearchOverBudgetCallsNotExecuted(t *testing.T) {
	var calls []inference.ToolCall
	for i := range 7 {
		calls = append(calls, searchCall("c"+string(rune('1'+i)), "q"+string(rune('1'+i))))
	}
	e := newHostedEnv(t, &hostedStub{script: scripted(provider.Response{ToolCalls: calls, Usage: usageOf(1)})}, nil, websearch.Hit{URL: "https://a.com/1", Title: "A", Snippet: "s"})
	e.post(t, hostedSecret, simpleBody(false))
	reqs := e.stub.requests()
	if len(reqs) != 2 || e.searx.count() != 5 || len(e.calls.all()) != 5 {
		t.Fatalf("%d rounds, %d searches, %d records; want 2 rounds, 5 searches, 5 records", len(reqs), e.searx.count(), len(e.calls.all()))
	}
	second := reqs[1]
	assertTranscript(t, second.Messages)
	res := toolResults(second.Messages)
	if len(res) != 7 || res[5] != hostedLimitReachedCode || res[6] != hostedLimitReachedCode || res[4] == hostedLimitReachedCode {
		t.Fatalf("tool results %q; want 5 results and then search_limit_reached twice", res)
	}
	if hasTool(second, hostedToolSearch) || hasTool(second, hostedToolOpenPage) {
		t.Fatalf("second round tools %+v; want the injected tools withdrawn", second.Tools)
	}
}

func TestHostedSearchOpenPageCountsTowardCap(t *testing.T) {
	open := func(id string) inference.ToolCall {
		return inference.ToolCall{ID: id, Name: hostedToolOpenPage, Arguments: `{"url":"https://blocked.test/page"}`}
	}
	round := provider.Response{ToolCalls: []inference.ToolCall{searchCall("s1", "a"), searchCall("s2", "b"), searchCall("s3", "c"), open("o1"), open("o2"), open("o3")}, Usage: usageOf(1)}
	// The instance blocks blocked.test, so web_fetch refuses before any network.
	e := newHostedEnv(t, &hostedStub{script: scripted(round)}, map[string]any{"domains": []string{"blocked.test"}})
	e.post(t, hostedSecret, simpleBody(false))
	rows := e.calls.all()
	tools := map[string]int{}
	for _, r := range rows {
		tools[r.Tool]++
	}
	if len(rows) != 5 || tools["web_search"] != 3 || tools["web_fetch"] != 2 {
		t.Fatalf("records %+v; want 3 web_search and 2 web_fetch", tools)
	}
	res := toolResults(e.stub.requests()[1].Messages)
	if len(res) != 6 || res[5] != hostedLimitReachedCode || !strings.Contains(res[3], "blocked_by_filter") {
		t.Fatalf("tool results %q; want the 6th limited and open_page refused by the filter", res)
	}
}

// The loop runs no approval, so an open_page with a save_to is refused before
// it reaches the instance: a model cannot save into the file area through
// hosted search. A refused call still counts toward the cap. web_search has no
// save_to, so the argument is ignored there like any unknown one.
func TestHostedSearchRefusesSaveTo(t *testing.T) {
	save := func(id, key string) inference.ToolCall {
		return inference.ToolCall{ID: id, Name: hostedToolOpenPage, Arguments: `{"url":"https://example.test/a.pdf","` + key + `":"/me/a.pdf"}`}
	}
	round := provider.Response{ToolCalls: []inference.ToolCall{
		save("o1", "save_to"),
		save("o2", "SAVE_TO"),
		{ID: "s1", Name: hostedToolSearch, Arguments: `{"query":"a","save_to":"/me/a.txt"}`},
		save("o3", "save_to"),
		save("o4", "save_to"),
		save("o5", "save_to"),
	}, Usage: usageOf(1)}
	e := newHostedEnv(t, &hostedStub{script: scripted(round)}, nil)
	e.post(t, hostedSecret, simpleBody(false))
	res := toolResults(e.stub.requests()[1].Messages)
	if len(res) != 6 {
		t.Fatalf("tool results %q; want six", res)
	}
	const refusal = "invalid_arguments: save_to is not available in hosted web search"
	for _, i := range []int{0, 1, 3, 4} {
		if res[i] != refusal {
			t.Errorf("result %d = %q; want the save_to refusal", i, res[i])
		}
	}
	if res[2] == refusal || strings.HasPrefix(res[2], "invalid_arguments") {
		t.Errorf("web_search result = %q; want the search to run", res[2])
	}
	// Five calls ran or were refused: the sixth is past the cap.
	if res[5] != hostedLimitReachedCode {
		t.Errorf("result 5 = %q; want %s (a refused call counts toward the cap)", res[5], hostedLimitReachedCode)
	}
	if rows := e.calls.all(); len(rows) != 1 || rows[0].Tool != "web_search" {
		t.Errorf("records %+v; want the one web_search (no open_page reached the instance)", rows)
	}
	if e.searx.count() != 1 {
		t.Errorf("%d searches; want one", e.searx.count())
	}
}

func TestHostedSearchInactiveWhenMcpModuleOff(t *testing.T) {
	e := newHostedEnv(t, &hostedStub{script: goldenScript}, nil)
	ctx := context.Background()
	e.dir.setOff(true)
	if _, ok := e.srv.hostedSearchFor(ctx, hostedToken(), localTarget, inference.APIFlavorOpenAIResponses, compatSpec()); ok {
		t.Fatal("active with the MCP module off")
	}
	assertGolden(t, hostedGoldenRun(t, e, hostedSecret))
	e.dir.setOff(false)
	if _, ok := e.srv.hostedSearchFor(ctx, hostedToken(), localTarget, inference.APIFlavorOpenAIResponses, compatSpec()); !ok {
		t.Fatal("inactive with the MCP module on again")
	}

	// Switched off while a request is in flight: its search call is refused.
	stub := &hostedStub{script: scripted(provider.Response{ToolCalls: []inference.ToolCall{searchCall("c1", "q")}, Usage: usageOf(1)})}
	e = newHostedEnv(t, stub, nil)
	stub.beforeRound = func(n int) {
		if n == 0 {
			e.dir.setOff(true)
		}
	}
	e.post(t, hostedSecret, simpleBody(false))
	rows := e.calls.all()
	if e.searx.count() != 0 || len(rows) != 1 || rows[0].Outcome != mcpgw.OutcomeRefused || rows[0].Endpoint != mcpgw.EndpointHostedResponses {
		t.Fatalf("searches %d, records %+v; want no search and one refused record", e.searx.count(), rows)
	}
	if res := toolResults(stub.requests()[1].Messages); len(res) != 1 || !strings.Contains(res[0], "unknown_tool") {
		t.Fatalf("tool results %q; want the refusal fed back", res)
	}
}

func TestHostedSearchClientCallMixing(t *testing.T) {
	round := provider.Response{Text: "checking", ToolCalls: []inference.ToolCall{searchCall("c1", "q"), {ID: "c2", Name: "shell", Arguments: `{"cmd":"ls"}`}}, Usage: usageOf(1)}
	for _, stream := range []bool{false, true} {
		e := newHostedEnv(t, &hostedStub{script: scripted(round)}, nil, websearch.Hit{URL: "https://a.com/1", Title: "A", Snippet: "s"})
		body := `{"model":"qwen-coder","stream":` + map[bool]string{true: "true", false: "false"}[stream] + `,"tools":[{"type":"function","name":"shell","parameters":{"type":"object"}},{"type":"web_search"}],"input":"go"}`
		rec := e.post(t, hostedSecret, body)
		if len(e.stub.requests()) != 1 || e.searx.count() != 1 {
			t.Fatalf("stream=%v: %d rounds, %d searches; want the search run and the answer sent after one round", stream, len(e.stub.requests()), e.searx.count())
		}
		out := rec.Body.String()
		if !strings.Contains(out, `"name":"shell"`) || strings.Contains(out, `"name":"web_search"`) || !strings.Contains(out, `"web_search_call"`) {
			t.Fatalf("stream=%v: client body %s; want the shell call and a web_search_call item, no injected call", stream, out)
		}
	}
}

func TestHostedSearchNarrowsWithClientDomains(t *testing.T) {
	hits := []websearch.Hit{{URL: "https://a.com/1", Title: "A", Snippet: "s"}, {URL: "https://b.com/2", Title: "B", Snippet: "s"}}
	round := provider.Response{ToolCalls: []inference.ToolCall{searchCall("c1", "q")}, Usage: usageOf(1)}
	body := `{"model":"qwen-coder","tools":[{"type":"web_search","filters":{"allowed_domains":["a.com"]}}],"input":"go"}`

	e := newHostedEnv(t, &hostedStub{script: scripted(round)}, nil, hits...)
	e.post(t, hostedSecret, body)
	res := toolResults(e.stub.requests()[1].Messages)
	if len(res) != 1 || !strings.Contains(res[0], "https://a.com/1") || strings.Contains(res[0], "b.com") {
		t.Fatalf("result %q; want only the a.com hit", res)
	}

	// The client list cannot re-allow what the instance blocks.
	e = newHostedEnv(t, &hostedStub{script: scripted(round)}, map[string]any{"domains": []string{"a.com"}}, hits...)
	e.post(t, hostedSecret, body)
	res = toolResults(e.stub.requests()[1].Messages)
	if len(res) != 1 || strings.Contains(res[0], "a.com") || strings.Contains(res[0], "b.com") {
		t.Fatalf("result %q; want no hit at all", res)
	}
}

func TestHostedSearchUsageSummed(t *testing.T) {
	rounds := []provider.Response{
		{ToolCalls: []inference.ToolCall{searchCall("c1", "q1")}, Usage: inference.Usage{InputTokens: 10, OutputTokens: 1, TotalTokens: 11}},
		{ToolCalls: []inference.ToolCall{searchCall("c2", "q2")}, Usage: inference.Usage{InputTokens: 20, OutputTokens: 2, TotalTokens: 22}},
		{Text: "answer", Usage: inference.Usage{InputTokens: 30, OutputTokens: 3, TotalTokens: 33}},
	}
	for _, stream := range []bool{false, true} {
		e := newHostedEnv(t, &hostedStub{script: scripted(rounds...)}, nil)
		e.post(t, hostedSecret, simpleBody(stream))
		rows := e.recorder.All()
		if len(rows) != 1 || rows[0].InputTokens != 60 || rows[0].OutputTokens != 6 || rows[0].Status != "success" {
			t.Fatalf("stream=%v: usage rows %+v; want one row with 60 input and 6 output tokens", stream, rows)
		}
		for _, c := range e.calls.all() {
			if c.Endpoint != mcpgw.EndpointHostedResponses || c.TokenID != "tok_hosted" {
				t.Fatalf("stream=%v: call record %+v; want hosted_responses for tok_hosted", stream, c)
			}
		}
		if len(e.calls.all()) != 2 {
			t.Fatalf("stream=%v: %d call records; want 2", stream, len(e.calls.all()))
		}
	}
}

func TestHostedSearchBadArgumentsAndDisconnect(t *testing.T) {
	round := provider.Response{ToolCalls: []inference.ToolCall{
		{ID: "b1", Name: hostedToolSearch, Arguments: ""},
		{ID: "b2", Name: hostedToolSearch, Arguments: "{"},
		searchCall("g1", "a"), searchCall("g2", "b"), searchCall("g3", "c"), searchCall("g4", "d"),
	}, Usage: usageOf(1)}
	e := newHostedEnv(t, &hostedStub{script: scripted(round)}, nil)
	e.post(t, hostedSecret, simpleBody(false))
	res := toolResults(e.stub.requests()[1].Messages)
	if len(res) != 6 || !strings.Contains(res[0], "invalid_arguments") || !strings.Contains(res[1], "invalid_arguments") || res[5] != hostedLimitReachedCode {
		t.Fatalf("tool results %q; want two argument errors, three searches, then the limit", res)
	}
	if e.searx.count() != 3 {
		t.Fatalf("%d searches; want 3 (the bad calls count toward the cap)", e.searx.count())
	}

	// The client goes away during the second round: the stream ends as a
	// disconnect with one usage row.
	stub := &hostedStub{script: scripted(provider.Response{ToolCalls: []inference.ToolCall{searchCall("c1", "q")}, Usage: usageOf(5)})}
	e = newHostedEnv(t, stub, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stub.beforeRound = func(n int) {
		if n == 1 {
			cancel()
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(simpleBody(true))).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+hostedSecret)
	e.srv.ServeHTTP(httptest.NewRecorder(), req)
	rows := e.recorder.All()
	// A cancelled request is the row status "error" with the code
	// provider.client_disconnected (usage rows know success and error only).
	if len(rows) != 1 || rows[0].Status != "error" || rows[0].ErrorCode != errCodeClientDisconnected || rows[0].InputTokens != 5 {
		t.Fatalf("usage rows %+v; want one error/client_disconnected row with the first round's tokens", rows)
	}
}

// TestHostedSearchStreamWatchdogSpansRounds: the idle watchdog is held while
// a search runs and armed afresh for each upstream round, so a search slower
// than the idle window does not end the stream.
func TestHostedSearchStreamWatchdogSpansRounds(t *testing.T) {
	round := provider.Response{ToolCalls: []inference.ToolCall{searchCall("c1", "q")}, Usage: usageOf(1)}
	e := newHostedEnv(t, &hostedStub{script: scripted(round)}, nil, websearch.Hit{URL: "https://a.com/1", Title: "A", Snippet: "s"})
	e.srv.streamIdleTimeout = 100 * time.Millisecond
	e.searx.delay = 300 * time.Millisecond
	rec := e.post(t, hostedSecret, simpleBody(true))
	if !strings.Contains(rec.Body.String(), "response.completed") || strings.Contains(rec.Body.String(), "response.failed") {
		t.Fatalf("stream %s; want it completed", rec.Body.String())
	}
	if rows := e.recorder.All(); len(rows) != 1 || rows[0].Status != "success" {
		t.Fatalf("usage rows %+v; want one success row", rows)
	}
}

// TestHostedSearchStopsOneRoundAfterWithdrawal: a model that keeps calling the
// withdrawn tools gets exactly one more round (answered search_limit_reached);
// the round after ends the loop, with a short answer since it produced no text.
func TestHostedSearchStopsOneRoundAfterWithdrawal(t *testing.T) {
	stubborn := func(n int, _ inference.Request) provider.Response {
		calls := []inference.ToolCall{searchCall("r"+string(rune('a'+n)), "q")}
		if n == 0 {
			calls = nil
			for i := range 7 {
				calls = append(calls, searchCall("c"+string(rune('1'+i)), "q"))
			}
		}
		return provider.Response{ToolCalls: calls, Usage: usageOf(1)}
	}
	for _, stream := range []bool{false, true} {
		e := newHostedEnv(t, &hostedStub{script: stubborn}, nil)
		rec := e.post(t, hostedSecret, simpleBody(stream))
		reqs := e.stub.requests()
		if len(reqs) != 3 || e.searx.count() != hostedMaxSearches {
			t.Fatalf("stream=%v: %d rounds, %d searches; want 3 rounds and 5 searches", stream, len(reqs), e.searx.count())
		}
		if hasTool(reqs[1], hostedToolSearch) || hasTool(reqs[2], hostedToolSearch) {
			t.Fatalf("stream=%v: the injected tools came back after the withdrawal", stream)
		}
		assertTranscript(t, reqs[2].Messages)
		if res := toolResults(reqs[2].Messages); len(res) != 8 || res[7] != hostedLimitReachedCode {
			t.Fatalf("stream=%v: third round tool results %q; want round 2's call answered search_limit_reached", stream, res)
		}
		body := rec.Body.String()
		if !strings.Contains(body, hostedLimitAnswer) || strings.Contains(body, `"name":"web_search"`) {
			t.Fatalf("stream=%v: answer %s; want the limit answer and no injected call", stream, body)
		}
	}
}

// TestHostedSearchCancelStopsTheRound: once the client is gone, the round's
// remaining calls are not executed.
func TestHostedSearchCancelStopsTheRound(t *testing.T) {
	round := provider.Response{ToolCalls: []inference.ToolCall{searchCall("c1", "a"), searchCall("c2", "b"), searchCall("c3", "c")}, Usage: usageOf(1)}
	e := newHostedEnv(t, &hostedStub{script: scripted(round)}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.searx.onQuery = cancel
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(simpleBody(true))).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+hostedSecret)
	e.srv.ServeHTTP(httptest.NewRecorder(), req)
	if e.searx.count() != 1 || len(e.calls.all()) != 1 || len(e.stub.requests()) != 1 {
		t.Fatalf("%d searches, %d records, %d rounds; want the first call only and no further round", e.searx.count(), len(e.calls.all()), len(e.stub.requests()))
	}
	if rows := e.recorder.All(); len(rows) != 1 || rows[0].ErrorCode != errCodeClientDisconnected {
		t.Fatalf("usage rows %+v; want one client_disconnected row", rows)
	}
}

// TestHostedSearchCallRecordClient: the call records name the client from the
// request's User-Agent.
func TestHostedSearchCallRecordClient(t *testing.T) {
	round := provider.Response{ToolCalls: []inference.ToolCall{searchCall("c1", "q")}, Usage: usageOf(1)}
	e := newHostedEnv(t, &hostedStub{script: scripted(round)}, nil)
	e.postWith(t, hostedSecret, simpleBody(false), http.Header{"User-Agent": {"codex_cli_rs/0.47.0 (Mac OS 15.0; arm64) iTerm"}})
	rows := e.calls.all()
	if len(rows) != 1 || rows[0].ClientName != "codex_cli_rs" || rows[0].ClientVersion != "0.47.0" {
		t.Fatalf("records %+v; want client codex_cli_rs 0.47.0", rows)
	}
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	r.Header.Del("User-Agent")
	if n, v := hostedClientInfo(r, "codex"); n != "codex" || v != "" {
		t.Fatalf("without a User-Agent = %q %q; want the session source", n, v)
	}
}
