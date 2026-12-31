// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Command stub-acp-agent is a stand-in ACP agent for the gateway's end-to-end agent test
// (internal/gateway/agent_e2e_test.go, build tag e2e_agent). It behaves like the reference
// image (images/agent-codex: entrypoint plus codex-acp) as far as the gateway can tell:
//
//   - At start it clones OP_GIT_URL at OP_GIT_REF into AGENT_REPO_DIR with the run token
//     scoped to OP_GATEWAY_URL in git's environment config, exactly as the entrypoint does.
//     A failed clone writes the one _op/startup line on stdout and exits 3.
//   - It speaks ACP (newline-delimited JSON-RPC) on stdin/stdout: initialize, authenticate,
//     session/new and session/prompt. Every prompt is echoed back as an agent_message_chunk
//     "echo: <prompt>". A prompt containing "use tools" first asks one permission; once
//     allowed it makes one /v1/chat/completions call with the base URL and headers the
//     gateway sent in authenticate, and one MCP tools/list plus tools/call with the MCP
//     server the gateway sent in session/new, and reports the outcome as a second chunk
//     "\ntools: permission=<option> v1=<status> mcp=<status>" (chunks are deltas of one
//     message, so the replay of a turn joins them).
//   - A prompt word "release:<name>" makes it GET /vault/v1/entries/<name> with the run
//     token during the turn, before it answers; the chunk "\nrelease: <name>=<status>"
//     reports the status. The released value goes to STUB_LOG only (event "release"),
//     written after the response arrived.
//   - A prompt containing "crash now" makes it write "fatal: e2e crash" to stderr and exit
//     with status 1 without answering (an instance crash).
//
// Everything it receives (its environment, every stdin line, the git trace with headers,
// every HTTP response) is written as JSON lines to STUB_LOG, so the test can show what the
// agent saw and what it did not. It is built by the test with go build; testdata keeps it
// out of ./... builds.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// stubSessionID is the agent-side session id session/new returns.
	stubSessionID = "stub-session-1"
	// mcpProtocol is the stateless MCP revision the gateway serves on /mcp.
	mcpProtocol = "2026-07-28"
	// toolsTrigger makes a prompt ask a permission and call the gateway.
	toolsTrigger = "use tools"
	// crashTrigger makes a prompt write a fatal line to stderr and exit without answering.
	crashTrigger = "crash now"
	// releasePrefix marks a prompt word "release:<name>": the stub fetches that vault entry
	// on demand from the gateway during the turn, before it answers.
	releasePrefix = "release:"
	maxLineBytes  = 16 << 20
)

// message is one JSON-RPC message in either direction.
type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

type agent struct {
	out io.Writer
	wmu sync.Mutex

	log *os.File
	lmu sync.Mutex

	mu      sync.Mutex
	nextID  int
	pending map[string]chan message
	// baseURL and headers come from authenticate's _meta.gateway; mcpURL and mcpHeaders
	// from the gateway entry of session/new's mcpServers.
	baseURL    string
	headers    map[string]string
	mcpURL     string
	mcpHeaders map[string]string

	client *http.Client
}

// stubDefaultModel is the model the stub reports as current.
const stubDefaultModel = "stub-default"

func main() {
	os.Exit(run())
}

// run is the agent's life; its result is the exit status.
func run() int {
	a := &agent{out: os.Stdout, pending: map[string]chan message{}, client: &http.Client{Timeout: 30 * time.Second}}
	if p := os.Getenv("STUB_LOG"); p != "" {
		f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			fmt.Fprintln(os.Stderr, "stub: open log:", err)
			return 2
		}
		a.log = f
		defer func() { _ = f.Close() }()
	}
	env := map[string]string{}
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		env[k] = v
	}
	a.record("env", map[string]any{"env": env})
	if os.Getenv("OP_GIT_URL") != "" {
		if status := a.clone(); status != 0 {
			a.startupFailed(fmt.Sprintf("clone failed: git exited with status %d", status))
			return 3
		}
	}
	a.serve(os.Stdin)
	return 0
}

// record appends one JSON line to the log.
func (a *agent) record(event string, fields map[string]any) {
	if a.log == nil {
		return
	}
	if fields == nil {
		fields = map[string]any{}
	}
	fields["event"] = event
	raw, err := json.Marshal(fields)
	if err != nil {
		return
	}
	a.lmu.Lock()
	defer a.lmu.Unlock()
	_, _ = a.log.Write(append(raw, '\n'))
}

func (a *agent) startupFailed(reason string) {
	line, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "method": "_op/startup",
		"params": map[string]any{"phase": "clone", "ok": false, "reason": reason},
	})
	_, _ = os.Stdout.Write(append(line, '\n'))
}

// clone runs the entrypoint's clone and returns git's exit status (0 on success).
func (a *agent) clone() int {
	dir := os.Getenv("AGENT_REPO_DIR")
	if dir == "" {
		dir = "/workspace/repo"
	}
	gateway := strings.TrimRight(os.Getenv("OP_GATEWAY_URL"), "/")
	trace, err := os.CreateTemp("", "stub-git-trace-*")
	if err != nil {
		a.record("clone", map[string]any{"ok": false, "error": "trace file"})
		return 1
	}
	tracePath := trace.Name()
	_ = trace.Close()
	defer func() { _ = os.Remove(tracePath) }()

	args := []string{"clone", "--depth", "1"}
	if ref := os.Getenv("OP_GIT_REF"); ref != "" {
		args = append(args, "--branch", ref)
	}
	args = append(args, os.Getenv("OP_GIT_URL"), dir)
	cmd := exec.Command("git", args...)
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http."+gateway+"/.extraHeader",
		"GIT_CONFIG_VALUE_0=Authorization: Bearer "+os.Getenv("OP_RUN_TOKEN"),
		"GIT_TERMINAL_PROMPT=0",
		// The trace keeps every request and response header in full (no redaction), so
		// the log shows everything that reached git.
		"GIT_TRACE_CURL="+tracePath,
		"GIT_TRACE_CURL_NO_DATA=1",
		"GIT_TRACE_REDACT=0",
	)
	var output bytes.Buffer
	cmd.Stdout = io.MultiWriter(&output, os.Stderr)
	cmd.Stderr = io.MultiWriter(&output, os.Stderr)
	runErr := cmd.Run()
	traced, _ := os.ReadFile(tracePath)
	status := 0
	var exitErr *exec.ExitError
	switch {
	case errors.As(runErr, &exitErr):
		status = exitErr.ExitCode()
	case runErr != nil:
		status = 1
	}
	fields := map[string]any{"ok": status == 0, "status": status, "output": output.String(), "trace": string(traced)}
	if status == 0 {
		files := map[string]string{}
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if e.Type().IsRegular() {
				if raw, err := os.ReadFile(filepath.Join(dir, e.Name())); err == nil {
					files[e.Name()] = string(raw)
				}
			}
		}
		fields["files"] = files
		if cfg, err := os.ReadFile(filepath.Join(dir, ".git", "config")); err == nil {
			fields["git_config"] = string(cfg)
		}
	} else {
		_ = os.RemoveAll(dir)
	}
	a.record("clone", fields)
	return status
}

// serve reads ACP lines until stdin ends.
func (a *agent) serve(in io.Reader) {
	br := bufio.NewReaderSize(in, 64<<10)
	for {
		line, err := br.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 && len(line) <= maxLineBytes {
			a.record("recv", map[string]any{"line": string(bytes.TrimRight(line, "\n"))})
			a.dispatch(line)
		}
		if err != nil {
			a.record("stdin_closed", nil)
			return
		}
	}
}

func (a *agent) dispatch(line []byte) {
	var m message
	if json.Unmarshal(line, &m) != nil {
		return
	}
	switch {
	case m.Method != "" && len(m.ID) > 0:
		if m.Method == "session/prompt" {
			go a.prompt(m)
			return
		}
		a.request(m)
	case m.Method != "":
		a.record("notification", map[string]any{"method": m.Method})
	default:
		a.mu.Lock()
		ch := a.pending[string(m.ID)]
		delete(a.pending, string(m.ID))
		a.mu.Unlock()
		if ch != nil {
			ch <- m
		}
	}
}

func (a *agent) send(v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		return
	}
	a.wmu.Lock()
	defer a.wmu.Unlock()
	_, _ = a.out.Write(append(raw, '\n'))
}

func (a *agent) reply(id json.RawMessage, result any) {
	a.send(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (a *agent) replyError(id json.RawMessage, code int, msg string) {
	a.send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": msg}})
}

// call sends a request to the client and waits for its answer.
func (a *agent) call(method string, params any) message {
	a.mu.Lock()
	a.nextID++
	id := json.RawMessage(fmt.Sprintf("%d", a.nextID))
	ch := make(chan message, 1)
	a.pending[string(id)] = ch
	a.mu.Unlock()
	a.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	return <-ch
}

func (a *agent) request(m message) {
	switch m.Method {
	case "initialize":
		a.record("initialize", map[string]any{"params": m.Params})
		a.reply(m.ID, map[string]any{
			"protocolVersion": 1,
			"agentCapabilities": map[string]any{
				"loadSession":        true,
				"mcpCapabilities":    map[string]any{"http": true},
				"promptCapabilities": map[string]any{},
			},
			"agentInfo":   map[string]any{"name": "stub-acp-agent", "version": "1"},
			"authMethods": []any{map[string]any{"id": "gateway", "name": "Gateway"}},
		})
	case "authenticate":
		var p struct {
			MethodID string `json:"methodId"`
			Meta     struct {
				Gateway struct {
					BaseURL string            `json:"baseUrl"`
					Headers map[string]string `json:"headers"`
				} `json:"gateway"`
			} `json:"_meta"`
		}
		_ = json.Unmarshal(m.Params, &p)
		a.mu.Lock()
		a.baseURL, a.headers = p.Meta.Gateway.BaseURL, p.Meta.Gateway.Headers
		a.mu.Unlock()
		a.record("authenticate", map[string]any{"method_id": p.MethodID, "base_url": p.Meta.Gateway.BaseURL})
		a.reply(m.ID, map[string]any{})
	case "session/new":
		var p struct {
			CWD        string `json:"cwd"`
			MCPServers []struct {
				Type    string `json:"type"`
				Name    string `json:"name"`
				URL     string `json:"url"`
				Headers []struct {
					Name  string `json:"name"`
					Value string `json:"value"`
				} `json:"headers"`
			} `json:"mcpServers"`
		}
		_ = json.Unmarshal(m.Params, &p)
		var names []string
		for _, s := range p.MCPServers {
			names = append(names, s.Name)
			if s.Type == "http" && a.mcpURL == "" {
				h := map[string]string{}
				for _, kv := range s.Headers {
					h[kv.Name] = kv.Value
				}
				a.mu.Lock()
				a.mcpURL, a.mcpHeaders = s.URL, h
				a.mu.Unlock()
			}
		}
		a.record("session_new", map[string]any{"cwd": p.CWD, "mcp_servers": names, "mcp_url": a.mcpURL})
		a.reply(m.ID, map[string]any{"sessionId": stubSessionID, "configOptions": stubConfigOptions()})
	case "session/set_config_option":
		var p struct {
			ConfigID string `json:"configId"`
			Value    string `json:"value"`
		}
		_ = json.Unmarshal(m.Params, &p)
		a.record("set_config", map[string]any{"config_id": p.ConfigID, "value": p.Value})
		a.reply(m.ID, map[string]any{"configOptions": stubConfigOptions()})
	case "session/load":
		a.record("session_load", map[string]any{"params": m.Params})
		a.reply(m.ID, map[string]any{})
	default:
		a.replyError(m.ID, -32601, "method not found")
	}
}

// stubConfigOptions is the one select option the stub offers, "model": the
// model it calls the gateway with and a second one.
func stubConfigOptions() []any {
	model := os.Getenv("STUB_MODEL")
	return []any{map[string]any{
		"id": "model", "name": "Model", "type": "select", "currentValue": stubDefaultModel,
		"options": []any{
			map[string]any{"value": stubDefaultModel, "name": stubDefaultModel},
			map[string]any{"value": model, "name": model},
		},
	}}
}

func (a *agent) chunk(text string) {
	a.send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
		"sessionId": stubSessionID,
		"update": map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"content":       map[string]any{"type": "text", "text": text},
		},
	}})
}

func (a *agent) prompt(m message) {
	var p struct {
		Prompt []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"prompt"`
	}
	_ = json.Unmarshal(m.Params, &p)
	var parts []string
	for _, b := range p.Prompt {
		if b.Type == "text" {
			parts = append(parts, b.Text)
		}
	}
	text := strings.Join(parts, " ")
	a.record("prompt", map[string]any{"text": text})
	if strings.Contains(text, crashTrigger) {
		fmt.Fprint(os.Stderr, "warming up\nfatal: e2e crash\n\n")
		a.record("crash", nil)
		os.Exit(1)
	}
	a.chunk("echo: " + text)
	for _, word := range strings.Fields(text) {
		if name, ok := strings.CutPrefix(word, releasePrefix); ok && name != "" {
			a.chunk(fmt.Sprintf("\nrelease: %s=%d", name, a.release(name)))
		}
	}
	if strings.Contains(text, toolsTrigger) {
		a.chunk("\ntools: " + a.useTools(text))
	}
	a.reply(m.ID, map[string]any{"stopReason": "end_turn"})
}

// release fetches the vault entry name on demand with the run token and returns the HTTP
// status (0 when the request failed). The released value is only logged.
func (a *agent) release(name string) int {
	endpoint := strings.TrimRight(os.Getenv("OP_GATEWAY_URL"), "/") + "/vault/v1/entries/" + name
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		a.record("release", map[string]any{"name": name, "error": err.Error()})
		return 0
	}
	req.Header.Set("Authorization", "Bearer "+os.Getenv("OP_RUN_TOKEN"))
	status, body := a.do(req)
	var dto struct {
		Value string `json:"value"`
	}
	_ = json.Unmarshal([]byte(body), &dto)
	a.record("release", map[string]any{"name": name, "status": status, "value": dto.Value})
	return status
}

// useTools asks one permission and, once allowed, calls /v1 and /mcp. It returns the
// summary the second chunk carries.
func (a *agent) useTools(text string) string {
	res := a.call("session/request_permission", map[string]any{
		"sessionId": stubSessionID,
		"toolCall":  map[string]any{"toolCallId": "stub-tool-1", "title": "Call the gateway", "kind": "fetch", "status": "pending"},
		"options": []any{
			map[string]any{"optionId": "allow", "name": "Allow", "kind": "allow_once"},
			map[string]any{"optionId": "reject", "name": "Reject", "kind": "reject_once"},
		},
	})
	var out struct {
		Outcome struct {
			Outcome  string `json:"outcome"`
			OptionID string `json:"optionId"`
		} `json:"outcome"`
	}
	_ = json.Unmarshal(res.Result, &out)
	a.record("permission", map[string]any{"outcome": out.Outcome.Outcome, "option_id": out.Outcome.OptionID, "error": res.Error})
	summary := "permission=" + out.Outcome.OptionID
	if out.Outcome.Outcome != "selected" || out.Outcome.OptionID != "allow" {
		return summary
	}
	v1 := a.chatCompletion(text)
	mcp := a.mcpTool()
	return fmt.Sprintf("%s v1=%d mcp=%d", summary, v1, mcp)
}

// chatCompletion is one /v1/chat/completions call with the gateway's base URL and
// headers. It returns the HTTP status (0 when the request failed).
func (a *agent) chatCompletion(text string) int {
	a.mu.Lock()
	base, headers := a.baseURL, a.headers
	a.mu.Unlock()
	model := os.Getenv("STUB_MODEL")
	if model == "" {
		model = "stub-model"
	}
	body, _ := json.Marshal(map[string]any{"model": model, "messages": []any{map[string]any{"role": "user", "content": text}}})
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(base, "/")+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		a.record("v1", map[string]any{"error": err.Error()})
		return 0
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	status, resBody := a.do(req)
	a.record("v1", map[string]any{"status": status, "body": resBody})
	return status
}

// mcpTool lists the tools of the gateway MCP server and calls the first. It returns the
// call's HTTP status (the list's when the list failed).
func (a *agent) mcpTool() int {
	status, result := a.mcpPost(1, "tools/list", "", map[string]any{})
	var list struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	_ = json.Unmarshal(result, &list)
	a.record("mcp_list", map[string]any{"status": status, "result": result})
	if status != http.StatusOK || len(list.Tools) == 0 {
		return status
	}
	name := list.Tools[0].Name
	status, result = a.mcpPost(2, "tools/call", name, map[string]any{"name": name, "arguments": map[string]any{}})
	a.record("mcp_call", map[string]any{"status": status, "tool": name, "result": result})
	return status
}

// mcpPost sends one stateless MCP request and returns the HTTP status and the JSON-RPC
// result (the last data line of an event stream answer).
func (a *agent) mcpPost(id int, method, name string, params map[string]any) (int, json.RawMessage) {
	a.mu.Lock()
	target, headers := a.mcpURL, a.mcpHeaders
	a.mu.Unlock()
	params["_meta"] = map[string]any{
		"io.modelcontextprotocol/protocolVersion":    mcpProtocol,
		"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "stub-acp-agent", "version": "1"},
		"io.modelcontextprotocol/clientCapabilities": map[string]any{},
	}
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	req, err := http.NewRequest(http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return 0, nil
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", mcpProtocol)
	req.Header.Set("Mcp-Method", method)
	if name != "" {
		req.Header.Set("Mcp-Name", name)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	status, resBody := a.do(req)
	payload := resBody
	if i := strings.LastIndex(resBody, "data: "); i >= 0 {
		payload, _, _ = strings.Cut(resBody[i+len("data: "):], "\n")
	}
	var rpc struct {
		Result json.RawMessage `json:"result"`
	}
	_ = json.Unmarshal([]byte(payload), &rpc)
	return status, rpc.Result
}

func (a *agent) do(req *http.Request) (int, string) {
	res, err := a.client.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer func() { _ = res.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	return res.StatusCode, string(raw)
}
