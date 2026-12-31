// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build e2e_agent

package gateway

// The end-to-end agent test: a real stub ACP agent process (internal/acphub/testdata/
// stub-acp-agent) runs as the session's agent instance behind the production relay, and
// is driven through the portal chat API, the git broker against a real git http-backend,
// the run token on /v1 and /mcp, and an external ACP client (cmd/op-acp, a real process).
//
// Run it with: go test ./internal/gateway/ -run TestAgentEndToEnd -tags e2e_agent -count=1
//
// What is real: the gateway server and its HTTP listener, the portal service on the
// memory stores, the hub, the relay client (agentRelay: router target resolution through
// the portal's ContainerRoute, the op-mcp-stdio upgrade, the 409 instance_env_required
// retry with X-OP-Instance-Env, the instance DELETE), run token minting, resolution and
// address binding, the git broker with a vault git entry, the usage recorder, the MCP
// core with its call store, the /acp endpoint, op-acp, git and git-http-backend.
//
// What is stood in: the ServerAgent's workload router (e2eRouter below execs the stub on
// each stdio relay, with the instance environment the gateway sent, and kills it on
// DELETE), the ServerAgent's presence and declared features, the inference upstream (the
// test routes' mock provider), the MCP directory and builtin (a fake server, as the run
// token MCP attribution test uses), and the broker's DNS: the vault entry names a
// fictional host and brokerRewriteURL sends the built https URL to the loopback TLS
// git-http-backend (a broker host cannot carry a port).

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"op-ai-gateway/internal/acphub"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/safefetch"
	"op-ai-gateway/internal/store"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	e2eWait        = 30 * time.Second
	e2eGitHost     = "git.e2e.test"
	e2eGitUser     = "e2e-git-user"
	e2eRouterToken = "e2e-router-token"
	e2eModel       = "qwen-coder"
)

// e2eOwner is the chat owner as the portal service sees it.
var e2eOwner = auth.Token{UserID: "usr_owner", Scopes: []string{"gateway:use"}}

// ---- the stand-in workload router ----

// e2eInstance is one running stub process behind one relay.
type e2eInstance struct {
	cmd    *exec.Cmd
	conn   net.Conn
	done   chan struct{}
	stderr *syncBuffer
}

// e2eRouter answers the gateway the way the ServerAgent's workload router does for an
// agent definition: GET /c/<id>/u/<key>/stdio with the op-mcp-stdio upgrade is refused 409
// instance_env_required until it carries X-OP-Instance-Env, then starts the instance (the
// stub binary, with that environment) and relays its stdin/stdout over the upgraded
// connection; DELETE /c/<id>/u/<key> stops the instance and answers 204 (404 for an
// instance it does not know). Every request needs the router token and every response
// carries X-OP-Agent-Boot-Id, the boot id of this one router process.
//
// GET /c/<id>/u/<key>/last-stderr answers the instance's stderr tail: live while its process
// runs, retained (live false) after the process exited on its own, 404 for an unknown one.
// POST /c/<id>/u/<key>/mask records the values it was sent, in the stub's log file (event
// "router_mask") so the log's line order shows a mask before the stub's release answer.
type e2eRouter struct {
	t    *testing.T
	srv  *httptest.Server
	stub string
	// boot is the router's boot id: 32 lowercase hex characters.
	boot string
	// logPath is the stub's log file, which the router also appends router_mask lines to.
	logPath string
	// base is the process environment of every instance before the instance env: what
	// the container image would bring (PATH, HOME, git config isolation, the stub's log).
	base []string

	mu        sync.Mutex
	deletes   []string
	envs      []map[string]string
	relays    []string
	instances map[string]*e2eInstance
	// retained is the stderr tail of an instance whose process exited without a DELETE.
	retained map[string]string
	masks    []e2eMaskPost
}

// e2eMaskPost is one value a POST .../mask carried, with the instance it was for.
type e2eMaskPost struct {
	path, name, value string
}

func newE2ERouter(t *testing.T, stub, logPath string, base []string) *e2eRouter {
	t.Helper()
	var boot [16]byte
	if _, err := rand.Read(boot[:]); err != nil {
		t.Fatal(err)
	}
	r := &e2eRouter{
		t: t, stub: stub, base: base, logPath: logPath, boot: hex.EncodeToString(boot[:]),
		instances: map[string]*e2eInstance{}, retained: map[string]string{},
	}
	r.srv = httptest.NewServer(http.HandlerFunc(r.serve))
	t.Cleanup(func() {
		r.mu.Lock()
		all := make([]*e2eInstance, 0, len(r.instances))
		for _, in := range r.instances {
			all = append(all, in)
		}
		r.mu.Unlock()
		for _, in := range all {
			r.kill(in)
		}
		r.srv.Close()
		if t.Failed() {
			for _, in := range all {
				t.Logf("stub stderr:\n%s", in.stderr.String())
			}
		}
	})
	return r
}

func (r *e2eRouter) port() int {
	_, p, _ := net.SplitHostPort(r.srv.Listener.Addr().String())
	n, _ := strconv.Atoi(p)
	return n
}

func (r *e2eRouter) kill(in *e2eInstance) {
	if in.cmd.Process != nil {
		_ = in.cmd.Process.Kill()
	}
	_ = in.conn.Close()
	select {
	case <-in.done:
	case <-time.After(e2eWait):
		r.t.Errorf("stub instance did not exit")
	}
}

func (r *e2eRouter) serve(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("X-OP-Agent-Boot-Id", r.boot)
	if req.Header.Get("Authorization") != "Bearer "+e2eRouterToken {
		stubRouterRefusal(w, http.StatusUnauthorized, "router.unauthorized", "")
		return
	}
	switch {
	case req.Method == http.MethodDelete:
		r.mu.Lock()
		r.deletes = append(r.deletes, req.URL.Path)
		in := r.instances[req.URL.Path]
		delete(r.instances, req.URL.Path)
		r.mu.Unlock()
		if in == nil {
			stubRouterRefusal(w, http.StatusNotFound, "container.not_found", "instance_not_found")
			return
		}
		r.kill(in)
		w.WriteHeader(http.StatusNoContent)
	case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/stdio"):
		r.relay(w, req)
	case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/last-stderr"):
		r.lastStderr(w, strings.TrimSuffix(req.URL.Path, "/last-stderr"))
	case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/mask"):
		r.mask(w, req)
	default:
		stubRouterRefusal(w, http.StatusBadRequest, "router.stdio_only", "")
	}
}

func (r *e2eRouter) relay(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	r.relays = append(r.relays, req.URL.Path)
	r.mu.Unlock()
	if req.Header.Get("Upgrade") != "op-mcp-stdio" {
		stubRouterRefusal(w, http.StatusBadRequest, "router.upgrade_required", "")
		return
	}
	header := req.Header.Get("X-OP-Instance-Env")
	if header == "" {
		stubRouterRefusal(w, http.StatusConflict, "instance_env_required", "")
		return
	}
	raw, err := base64.StdEncoding.DecodeString(header)
	var env map[string]string
	if err != nil || json.Unmarshal(raw, &env) != nil {
		stubRouterRefusal(w, http.StatusBadRequest, "router.instance_env_invalid", "")
		return
	}
	key := strings.TrimSuffix(req.URL.Path, "/stdio")
	r.mu.Lock()
	r.envs = append(r.envs, env)
	old := r.instances[key]
	delete(r.instances, key)
	r.mu.Unlock()
	if old != nil { // a new relay restarts the instance's process
		r.kill(old)
	}

	cmd := exec.Command(r.stub)
	cmd.Env = append([]string(nil), r.base...)
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		stubRouterRefusal(w, http.StatusServiceUnavailable, "container.unavailable", "start_failed")
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stubRouterRefusal(w, http.StatusServiceUnavailable, "container.unavailable", "start_failed")
		return
	}
	in := &e2eInstance{cmd: cmd, done: make(chan struct{}), stderr: &syncBuffer{}}
	cmd.Stderr = in.stderr
	if err := cmd.Start(); err != nil {
		stubRouterRefusal(w, http.StatusServiceUnavailable, "container.unavailable", "start_failed")
		return
	}
	conn, brw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return
	}
	in.conn = conn
	r.mu.Lock()
	r.instances[key] = in
	r.mu.Unlock()
	_, _ = brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: op-mcp-stdio\r\nX-OP-Agent-Boot-Id: " + r.boot + "\r\n\r\n")
	_ = brw.Flush()
	go func() { // relay -> stdin; the relay closing ends the process's input
		_, _ = io.Copy(stdin, brw.Reader)
		_ = stdin.Close()
	}()
	_, _ = io.Copy(conn, stdout) // stdout -> relay, until the process exits
	_ = cmd.Wait()
	// The tail is kept before the relay's connection closes, so the gateway's probe after
	// the EOF finds it. An instance a DELETE or a new relay already removed keeps none.
	r.mu.Lock()
	if r.instances[key] == in {
		delete(r.instances, key)
		r.retained[key] = in.stderr.String()
	}
	r.mu.Unlock()
	_ = conn.Close()
	close(in.done)
}

// lastStderr answers GET <instance>/last-stderr.
func (r *e2eRouter) lastStderr(w http.ResponseWriter, key string) {
	r.mu.Lock()
	in, running := r.instances[key]
	text, kept := r.retained[key]
	r.mu.Unlock()
	switch {
	case running:
		text = in.stderr.String()
	case !kept:
		stubRouterRefusal(w, http.StatusNotFound, "container.not_found", "instance_not_found")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"text": text, "truncated": false, "live": running})
}

// mask answers POST <instance>/mask: it records the values (and appends them to the stub's
// log before answering) and returns how many it holds for the instance.
func (r *e2eRouter) mask(w http.ResponseWriter, req *http.Request) {
	key := strings.TrimSuffix(req.URL.Path, "/mask")
	var body struct {
		Values []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"values"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		stubRouterRefusal(w, http.StatusBadRequest, "router.mask_invalid", "")
		return
	}
	r.mu.Lock()
	_, running := r.instances[key]
	r.mu.Unlock()
	if !running {
		stubRouterRefusal(w, http.StatusNotFound, "container.not_found", "instance_not_found")
		return
	}
	f, err := os.OpenFile(r.logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		r.t.Errorf("router mask: open the stub log: %v", err)
		stubRouterRefusal(w, http.StatusServiceUnavailable, "container.unavailable", "log")
		return
	}
	defer func() { _ = f.Close() }()
	for _, v := range body.Values {
		// One write per line: appends below PIPE_BUF are atomic against the stub's own.
		line, _ := json.Marshal(map[string]any{"event": "router_mask", "path": key, "name": v.Name, "value": v.Value})
		if _, err := f.Write(append(line, '\n')); err != nil {
			r.t.Errorf("router mask: write the stub log: %v", err)
		}
		r.mu.Lock()
		r.masks = append(r.masks, e2eMaskPost{path: key, name: v.Name, value: v.Value})
		r.mu.Unlock()
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]int{"masked": len(body.Values)})
}

func (r *e2eRouter) snapshot() (deletes, relays []string, envs []map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.deletes...), append([]string(nil), r.relays...), append([]map[string]string(nil), r.envs...)
}

func (r *e2eRouter) maskPosts() []e2eMaskPost {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]e2eMaskPost(nil), r.masks...)
}

func (r *e2eRouter) running() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.instances)
}

// ---- the git upstream ----

// e2eGitHit is one request the git upstream received.
type e2eGitHit struct {
	method, path, auth string
	status             int
}

// e2eGitUpstream is git-http-backend behind a TLS server that demands HTTP Basic with
// the vault entry's username and value.
type e2eGitUpstream struct {
	srv  *httptest.Server
	mu   sync.Mutex
	hits []e2eGitHit
}

type e2eStatusWriter struct {
	http.ResponseWriter
	status int
}

func (w *e2eStatusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *e2eStatusWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(p)
}

func newE2EGitUpstream(t *testing.T, backend, root, home, secret string) *e2eGitUpstream {
	t.Helper()
	u := &e2eGitUpstream{}
	h := &cgi.Handler{
		Path: backend,
		Root: "/",
		Env: []string{
			"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1",
			"HOME=" + home, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		},
		InheritEnv: []string{"PATH"},
		Stderr:     io.Discard,
	}
	u.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := &e2eStatusWriter{ResponseWriter: w}
		user, pass, ok := r.BasicAuth()
		if !ok || user != e2eGitUser || pass != secret {
			w.Header().Set("WWW-Authenticate", `Basic realm="e2e"`)
			http.Error(sw, "unauthorized", http.StatusUnauthorized)
		} else {
			h.ServeHTTP(sw, r)
		}
		u.mu.Lock()
		u.hits = append(u.hits, e2eGitHit{method: r.Method, path: r.URL.Path, auth: r.Header.Get("Authorization"), status: sw.status})
		u.mu.Unlock()
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *e2eGitUpstream) seen() []e2eGitHit {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]e2eGitHit(nil), u.hits...)
}

// ---- helpers ----

// e2eGitEnv is an environment that keeps git away from the user's and the system's
// configuration.
func e2eGitEnv(home string) []string {
	return []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + home,
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=e2e", "GIT_AUTHOR_EMAIL=e2e@example.test",
		"GIT_COMMITTER_NAME=e2e", "GIT_COMMITTER_EMAIL=e2e@example.test",
	}
}

func e2eRun(t *testing.T, dir string, env []string, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir, cmd.Env = dir, env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// e2eBuild builds the package at pkg (relative to this package's directory) into dir.
func e2eBuild(t *testing.T, goBin, pkg, dir, name string) string {
	t.Helper()
	out := filepath.Join(dir, name)
	cmd := exec.Command(goBin, "build", "-o", out, pkg)
	if res, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build %s: %v\n%s", pkg, err, res)
	}
	return out
}

func e2eRandom(t *testing.T) string {
	t.Helper()
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b[:])
}

// e2eWaitFor polls cond until it holds.
func e2eWaitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(e2eWait)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// stubRecord is one line of the stub's log.
type stubRecord map[string]any

func (r stubRecord) str(k string) string {
	s, _ := r[k].(string)
	return s
}

// stubLog reads the stub's log: every line and the raw file.
func stubLog(t *testing.T, path string) ([]stubRecord, string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var out []stubRecord
	for _, line := range bytes.Split(raw, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var rec stubRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatalf("stub log line %q: %v", line, err)
		}
		out = append(out, rec)
	}
	return out, string(raw)
}

func stubEvents(recs []stubRecord, event string) []stubRecord {
	var out []stubRecord
	for _, r := range recs {
		if r.str("event") == event {
			out = append(out, r)
		}
	}
	return out
}

// e2eSSE reads one SSE stream into frames.
func e2eSSE(t *testing.T, body io.Reader) <-chan agentSSEFrame {
	t.Helper()
	frames := make(chan agentSSEFrame, 256)
	go func() {
		defer close(frames)
		sc := bufio.NewScanner(body)
		sc.Buffer(make([]byte, 1<<20), 4<<20)
		var f agentSSEFrame
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "event: "):
				f.name = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				f.data = strings.TrimPrefix(line, "data: ")
			case line == "" && f.name != "":
				frames <- f
				f = agentSSEFrame{}
			}
		}
	}()
	return frames
}

// e2eFrame returns the next frame named name whose data contains want, skipping others.
func e2eFrame(t *testing.T, frames <-chan agentSSEFrame, name, want string) agentSSEFrame {
	t.Helper()
	timeout := time.After(e2eWait)
	for {
		select {
		case f, ok := <-frames:
			if !ok {
				t.Fatalf("stream closed before %s %q", name, want)
			}
			if f.name == name && strings.Contains(f.data, want) {
				return f
			}
		case <-timeout:
			t.Fatalf("no %s event with %q", name, want)
		}
	}
}

// e2eACPClient drives op-acp over its stdin and stdout.
type e2eACPClient struct {
	t      *testing.T
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	lines  chan acpMsg
	stderr *syncBuffer
	nextID int
}

func startE2EACPClient(t *testing.T, bin, endpoint, token string) *e2eACPClient {
	t.Helper()
	cmd := exec.Command(bin, endpoint)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "OP_ACP_TOKEN=" + token}
	c := &e2eACPClient{t: t, cmd: cmd, lines: make(chan acpMsg, 256), stderr: &syncBuffer{}}
	cmd.Stderr = c.stderr
	var err error
	if c.stdin, err = cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(c.lines)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 1<<20), 16<<20)
		for sc.Scan() {
			var m acpMsg
			if json.Unmarshal(sc.Bytes(), &m) == nil {
				c.lines <- m
			}
		}
	}()
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
		if t.Failed() {
			t.Logf("op-acp stderr:\n%s", c.stderr.String())
		}
	})
	return c
}

// call sends a request and returns the response plus every notification that came
// before it, in order.
func (c *e2eACPClient) call(method string, params any) (acpMsg, []acpMsg) {
	c.t.Helper()
	c.nextID++
	id := c.nextID
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if _, err := c.stdin.Write(append(raw, '\n')); err != nil {
		c.t.Fatalf("op-acp stdin: %v", err)
	}
	want := strconv.Itoa(id)
	var before []acpMsg
	timeout := time.After(e2eWait)
	for {
		select {
		case m, ok := <-c.lines:
			if !ok {
				c.t.Fatalf("op-acp ended before the %s response; stderr: %s", method, c.stderr.String())
			}
			if m.Method == "" && string(m.ID) == want {
				if m.Error != nil {
					c.t.Fatalf("%s: %+v", method, m.Error)
				}
				return m, before
			}
			before = append(before, m)
		case <-timeout:
			c.t.Fatalf("no %s response", method)
		}
	}
}

// e2eUpdateTexts is "kind:text" of every session/update in msgs.
func e2eUpdateTexts(msgs []acpMsg) []string {
	var out []string
	for _, m := range msgs {
		if m.Method != "session/update" {
			continue
		}
		var n struct {
			Update struct {
				Kind    string `json:"sessionUpdate"`
				Content struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"update"`
		}
		_ = json.Unmarshal(m.Params, &n)
		out = append(out, n.Update.Kind+":"+n.Update.Content.Text)
	}
	return out
}

func containsAll(have []string, want ...string) bool {
	for _, w := range want {
		found := false
		for _, h := range have {
			if h == w {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// ---- the test ----

func TestAgentEndToEnd(t *testing.T) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("e2e agent test: git is not installed")
	}
	execPath, err := exec.Command(gitBin, "--exec-path").Output()
	if err != nil {
		t.Skip("e2e agent test: git --exec-path failed")
	}
	backend := filepath.Join(strings.TrimSpace(string(execPath)), "git-http-backend")
	if _, err := os.Stat(backend); err != nil {
		t.Skipf("e2e agent test: git-http-backend not found at %s", backend)
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("e2e agent test: the go tool is not on PATH (it builds the stub and op-acp)")
	}

	tmp := t.TempDir()
	bin := filepath.Join(tmp, "bin")
	stubBin := e2eBuild(t, goBin, "../acphub/testdata/stub-acp-agent", bin, "stub-acp-agent")
	opACP := e2eBuild(t, goBin, "../../cmd/op-acp", bin, "op-acp")
	ctx := context.Background()

	// The repository: a bare repo served by git-http-backend, one commit on main.
	home := filepath.Join(tmp, "home")
	gitRoot := filepath.Join(tmp, "git")
	for _, d := range []string{home, filepath.Join(gitRoot, "org")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	genv := e2eGitEnv(home)
	marker := "e2e marker " + e2eRandom(t)
	work := filepath.Join(tmp, "work")
	e2eRun(t, tmp, genv, gitBin, "init", "--bare", "-b", "main", filepath.Join(gitRoot, "org", "repo.git"))
	e2eRun(t, tmp, genv, gitBin, "init", "-b", "main", work)
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte(marker), 0o600); err != nil {
		t.Fatal(err)
	}
	e2eRun(t, work, genv, gitBin, "add", "README.md")
	e2eRun(t, work, genv, gitBin, "commit", "-m", "seed")
	e2eRun(t, work, genv, gitBin, "push", filepath.Join(gitRoot, "org", "repo.git"), "main")

	gitSecret := "ghp_e2e_" + e2eRandom(t)
	upstream := newE2EGitUpstream(t, backend, gitRoot, home, gitSecret)
	pool := upstream.srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs

	// The workload router that runs the stub as the agent instance.
	stubLogPath := filepath.Join(tmp, "stub.log")
	stubHome := filepath.Join(tmp, "stub-home")
	if err := os.MkdirAll(stubHome, 0o755); err != nil {
		t.Fatal(err)
	}
	router := newE2ERouter(t, stubBin, stubLogPath, []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + stubHome, "TMPDIR=" + tmp,
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"AGENT_REPO_DIR=" + filepath.Join(tmp, "workspace", "repo"),
		"STUB_LOG=" + stubLogPath, "STUB_MODEL=" + e2eModel,
	})

	// The gateway: memory stores, the agents module on, a workload server whose
	// ServerAgent (0.39.0) is present, declares workload_agent and reports its router.
	cipher, err := capture.New(captureDetailKey)
	if err != nil {
		t.Fatal(err)
	}
	features := newAgentFeaturesRegistry()
	features.Set("srv_wl", []string{
		portal.AgentFeatureWorkloadRole, portal.AgentFeatureWorkloadDocker, portal.AgentFeatureWorkloadMcp, portal.AgentFeatureWorkloadAgent,
		"router_boot_id", agentFeatureInstanceLastStderr, agentFeatureInstanceMask,
	})
	presence := NewAgentPresenceRegistry(time.Minute)
	presence.Report("srv_wl")
	presenceCtx, stopPresence := context.WithCancel(ctx)
	t.Cleanup(stopPresence)
	go func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-presenceCtx.Done():
				return
			case <-tick.C:
				presence.Report("srv_wl")
			}
		}
	}()
	env := newAgentEndpointEnvWith(t, func(d *portal.ServiceDeps) {
		d.Chats = store.NewMemoryChatStore(0)
		d.Cipher = cipher
		d.AgentFeatures = features
		d.AgentPresence = presence
	})
	srv := env.srv
	svc := srv.Portal.(*portal.Service)
	svc.SetInstanceMasker(srv.InstanceMasker())
	// The relay reads the agent's features from the server's own registry (the portal's
	// copy is what the template validation reads): both see the one declared set.
	srv.AgentFeatures = features

	wl, err := srv.Routes.AIServerByID(ctx, "srv_wl")
	if err != nil {
		t.Fatal(err)
	}
	wl.LANAddress, wl.LANSource = "127.0.0.1", routing.LANSourceManual
	if err := srv.Routes.UpdateAIServer(ctx, wl); err != nil {
		t.Fatal(err)
	}
	if err := srv.Routes.ReplaceWorkloadKinds(ctx, "srv_wl", []routing.WorkloadKind{{Kind: routing.WorkloadKindDocker}}); err != nil {
		t.Fatal(err)
	}
	sealedRouter, err := capture.SealSecret(cipher, false, e2eRouterToken)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Routes.SetServerWorkloadRouter(ctx, "srv_wl", router.port(), sealedRouter); err != nil {
		t.Fatal(err)
	}
	svc.NoteWorkloadCaps("srv_wl", &portal.WorkloadCaps{Docker: &portal.WorkloadKindCaps{Allowed: true, Available: true}})
	// The agent's stream connects from loopback, the address the stub calls from.
	srv.AgentStreams.add("srv_wl", &agentStreamConn{addr: netip.MustParseAddr("127.0.0.1")})

	// The parent token may use MCP; the MCP core serves one fake server to it.
	tokRec, err := env.dir.TokenByID(ctx, "tok_agent_owner")
	if err != nil {
		t.Fatal(err)
	}
	tokRec.McpAccess = "all"
	if err := env.dir.UpdateTokenMetadata(ctx, tokRec); err != nil {
		t.Fatal(err)
	}
	mcpDir := &fakeMCPDirectory{servers: map[string][]routing.McpServer{}}
	mcpDir.set("tok_agent_owner", mcpTestServer("mcp_e2e", "e2e", true))
	srv.mcp = newMCPGateway(mcpgw.Options{
		Directory: mcpDir, Calls: srv.Routes, Builtins: map[string]mcpgw.Builtin{mcpTestKind: fakeMCPBuiltin{}},
		MaxRequestBodyBytes: srv.imageEditBodyLimit(), Now: time.Now,
		Approval: srv.approveAgentToolCall, KeepFile: srv.keepAgentToolFile,
	})
	srv.mcpDirectory = mcpDir
	if srv.mcp == nil {
		t.Fatal("the MCP core was not built")
	}

	// The broker trusts the upstream's certificate; its target URL goes to the upstream.
	srv.brokerTransform = func(o safefetch.Options) safefetch.Options {
		o.RootCAs = pool
		return o
	}
	upstreamHost := upstream.srv.Listener.Addr().String()
	srv.brokerRewriteURL = func(u *url.URL) { u.Host = upstreamHost }

	// The public listener, and the hub with the production relay.
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	// The public URL carries the portal's base path, as a deployment sets it for the mail
	// links; the agent must still get the gateway's routes at the origin (#585).
	srv.PublicURL = ts.URL + "/portal/"
	hubLogs := &syncBuffer{}
	deps := srv.newAgentHubDeps()
	deps.Logger = slog.New(slog.NewTextHandler(hubLogs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	srv.AgentHub = acphub.New(deps)
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), e2eWait)
		defer cancel()
		rows, _ := srv.Routes.ActiveAgentSessions(stopCtx)
		for _, r := range rows {
			_ = srv.AgentHub.Stop(stopCtx, r.ID, routing.AgentEndUserStopped)
		}
		if t.Failed() {
			t.Logf("hub log:\n%s", hubLogs.String())
			_, raw := stubLog(t, stubLogPath)
			t.Logf("stub log:\n%s", raw)
		}
	})

	// The template with its repository, and the git entry for it.
	rec := doJSON(t, srv, env.owner, http.MethodPost, "/api/portal/agents", agentBody(func(m map[string]any) {
		m["slug"] = "e2e"
		m["repo_url"] = "https://" + e2eGitHost + "/org/repo.git"
		m["repo_ref"] = "main"
	}))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create template = %d %s", rec.Code, rec.Body.String())
	}
	var tpl portal.AgentTemplateDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &tpl); err != nil {
		t.Fatal(err)
	}
	rec = doJSON(t, srv, env.owner, http.MethodPost, "/api/portal/me/vault", fmt.Sprintf(
		`{"name":"e2e-git","kind":"git","value":%q,"host":%q,"path_prefix":"org/","username":%q}`,
		gitSecret, e2eGitHost, e2eGitUser))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create vault entry = %d %s", rec.Code, rec.Body.String())
	}
	var entry struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &entry); err != nil {
		t.Fatal(err)
	}
	if err := srv.Routes.SetVaultEntryAgents(ctx, entry.ID, []string{tpl.ID}); err != nil {
		t.Fatal(err)
	}
	// The upstream is on loopback: the entry needs allow_private_address, which only a
	// system admin may set; the store write stands in for that admin's edit.
	vaultEntry, err := srv.Routes.VaultEntryByID(ctx, entry.ID)
	if err != nil {
		t.Fatal(err)
	}
	vaultEntry.AllowPrivateAddress = true
	if _, err := srv.Routes.UpdateVaultEntry(ctx, vaultEntry); err != nil {
		t.Fatal(err)
	}
	// A secret released on demand only (no release_env): the stub fetches it during a turn.
	releaseSecret := "e2e-released-" + e2eRandom(t)
	rec = doJSON(t, srv, env.owner, http.MethodPost, "/api/portal/me/vault", fmt.Sprintf(
		`{"name":"e2e-token","kind":"secret","value":%q,"release_allowed":true}`, releaseSecret))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create secret entry = %d %s", rec.Code, rec.Body.String())
	}
	var secretEntry struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &secretEntry); err != nil {
		t.Fatal(err)
	}
	if err := srv.Routes.SetVaultEntryAgents(ctx, secretEntry.ID, []string{tpl.ID}); err != nil {
		t.Fatal(err)
	}
	basicCred := "Basic " + base64.StdEncoding.EncodeToString([]byte(e2eGitUser+":"+gitSecret))

	// ---- 1. the portal chat starts the session ----
	chatRec := doJSON(t, srv, env.owner, http.MethodPost, "/api/portal/chats", `{"title":"","content":{"messages":[]}}`)
	if chatRec.Code != http.StatusCreated {
		t.Fatalf("create chat = %d %s", chatRec.Code, chatRec.Body.String())
	}
	var chat struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(chatRec.Body.Bytes(), &chat)
	startRun := func(text string, settings map[string]any) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"user_message": text, "settings": settings})
		rec := doJSON(t, srv, env.owner, http.MethodPost, "/api/portal/chats/"+chat.ID+"/runs", string(body))
		if rec.Code != http.StatusCreated {
			t.Fatalf("start run %q = %d %s", text, rec.Code, rec.Body.String())
		}
	}
	chatContent := func() string {
		dto, err := svc.GetChat(ctx, e2eOwner, chat.ID)
		if err != nil {
			t.Fatal(err)
		}
		return string(dto.Content)
	}
	waitTurn := func(want string) {
		t.Helper()
		e2eWaitFor(t, "a committed turn with "+want, func() bool {
			// A session that ended instead (clone_failed, agent_error, ...) fails at once.
			if st, err := svc.AgentChatSettings(ctx, e2eOwner, chat.ID); err == nil && st.AgentSessionID != "" {
				if s, err := srv.Routes.AgentSessionByID(ctx, st.AgentSessionID); err == nil && s.EndReason != "" {
					t.Fatalf("the session ended %s (%s) while waiting for %q", s.EndReason, s.State, want)
				}
			}
			c := chatContent()
			return strings.Contains(c, want) && strings.Contains(c, `"stop_reason"`) && !strings.Contains(c, `"status":"pending"`)
		})
	}
	startRun("hello stub", map[string]any{
		"agent_template_id": tpl.ID, "run_as_token_id": "tok_agent_owner", "vault_entry_ids": []string{entry.ID, secretEntry.ID},
		"model": e2eModel,
	})
	waitTurn("echo: hello stub")
	settings, err := svc.AgentChatSettings(ctx, e2eOwner, chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	sessID := settings.AgentSessionID
	sess, err := srv.Routes.AgentSessionByID(ctx, sessID)
	if err != nil {
		t.Fatal(err)
	}
	if sess.State != routing.AgentStateReady || sess.StartedAt == nil || sess.ACPSessionID != "stub-session-1" || sess.ChatID != chat.ID {
		t.Fatalf("session after the first turn = %+v, want ready with the stub's session id", sess)
	}

	_, relays, envs := router.snapshot()
	if len(envs) != 1 || len(relays) != 2 {
		t.Fatalf("router relays = %v with %d environments, want the 409 then one start", relays, len(envs))
	}
	instEnv := envs[0]
	runToken := instEnv[portal.EnvRunToken]
	if !strings.HasPrefix(runToken, portal.RunTokenPrefix) || instEnv[portal.EnvSessionID] != sessID ||
		instEnv[portal.EnvGatewayURL] != ts.URL || instEnv[portal.EnvGitURL] != ts.URL+"/git/"+e2eGitHost+"/org/repo.git" ||
		instEnv[portal.EnvGitRef] != "main" || !strings.Contains(instEnv[portal.EnvCodexConfig], ts.URL+"/mcp") {
		t.Fatalf("instance env keys %v", sortedEnvKeys(instEnv))
	}

	// The clone reached git-http-backend through the broker, every request with the
	// entry's Basic credential, and nothing else.
	hits := upstream.seen()
	var sawRefs, sawPack bool
	for _, h := range hits {
		if h.auth != basicCred || h.status != http.StatusOK {
			t.Fatalf("upstream hit %s %s auth-ok=%v status=%d", h.method, h.path, h.auth == basicCred, h.status)
		}
		sawRefs = sawRefs || (h.method == http.MethodGet && h.path == "/org/repo.git/info/refs")
		sawPack = sawPack || (h.method == http.MethodPost && h.path == "/org/repo.git/git-upload-pack")
	}
	if !sawRefs || !sawPack {
		t.Fatalf("upstream hits = %+v, want info/refs and git-upload-pack", hits)
	}
	accessRows, err := srv.Routes.VaultAccessByEntry(ctx, entry.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(accessRows) < 2 {
		t.Fatalf("vault access rows = %+v, want one per broker request", accessRows)
	}
	for _, r := range accessRows {
		if r.Kind != routing.VaultAccessGitFetch || r.Outcome != "ok" {
			t.Fatalf("vault access row %+v", r)
		}
	}

	// The stub cloned the commit, its git saw the run token (the trace keeps headers in
	// full) and never the credential: not in its environment, its git traffic, its clone's
	// config, nor any ACP line or HTTP answer it received.
	recs, raw := stubLog(t, stubLogPath)
	clones := stubEvents(recs, "clone")
	if len(clones) != 1 || clones[0]["ok"] != true {
		t.Fatalf("stub clone records = %v", clones)
	}
	files, _ := clones[0]["files"].(map[string]any)
	if files["README.md"] != marker {
		t.Fatalf("cloned README = %v, want the seeded marker", files["README.md"])
	}
	if trace := clones[0].str("trace"); !strings.Contains(trace, "Authorization: Bearer "+runToken) {
		t.Fatal("the git trace shows no run token header; the absence checks below would prove nothing")
	}
	for _, secret := range []string{gitSecret, basicCred, strings.TrimPrefix(basicCred, "Basic ")} {
		if strings.Contains(raw, secret) {
			t.Fatal("the stub saw the vault credential")
		}
	}
	// The start's model reached the agent as session/set_config_option.
	if sets := stubEvents(recs, "set_config"); len(sets) != 1 || sets[0].str("config_id") != "model" || sets[0].str("value") != e2eModel {
		t.Fatalf("set_config events = %+v, want one model=%s", sets, e2eModel)
	}
	if auths := stubEvents(recs, "authenticate"); len(auths) != 1 || auths[0].str("base_url") != ts.URL+"/v1" || auths[0].str("method_id") != "gateway" {
		t.Fatalf("authenticate = %v", auths)
	}
	if news := stubEvents(recs, "session_new"); len(news) != 1 || news[0].str("cwd") != "/workspace/repo" || news[0].str("mcp_url") != ts.URL+"/mcp" {
		t.Fatalf("session/new = %v", news)
	}

	// ---- 2. a prompt streams over SSE, the permission card is answered over the API ----
	sseCtx, stopSSE := context.WithCancel(ctx)
	defer stopSSE()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/api/portal/chats/"+chat.ID+"/events", nil)
	sseReq.AddCookie(env.owner)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("chat events = %d", sseResp.StatusCode)
	}
	frames := e2eSSE(t, sseResp.Body)
	e2eFrame(t, frames, "snapshot", `"state":"ready"`)
	startRun("please use tools", map[string]any{})
	e2eFrame(t, frames, "agent_update", "echo: please use tools")
	e2eFrame(t, frames, "agent_state", `"awaiting_permission"`)
	perm := e2eFrame(t, frames, "agent_permission", "allow_once")
	var p struct {
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal([]byte(perm.data), &p); err != nil || p.RequestID == "" {
		t.Fatalf("permission event %s", perm.data)
	}
	decision, _ := json.Marshal(map[string]any{"decisions": []map[string]string{{"call_id": p.RequestID, "option_id": "allow"}}})
	if rec := doJSON(t, srv, env.owner, http.MethodPost, "/api/portal/chats/"+chat.ID+"/approvals", string(decision)); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body.String())
	}
	e2eFrame(t, frames, "agent_permission_resolved", p.RequestID)
	e2eFrame(t, frames, "agent_update", "tools: permission=allow v1=200 mcp=200")
	e2eFrame(t, frames, "agent_turn_end", "end_turn")
	stopSSE()
	recs, _ = stubLog(t, stubLogPath)
	if perms := stubEvents(recs, "permission"); len(perms) != 1 || perms[0].str("outcome") != "selected" || perms[0].str("option_id") != "allow" {
		t.Fatalf("the stub's permission outcome = %v", perms)
	}
	waitTurn("tools: permission=allow v1=200 mcp=200")

	// ---- 3. the stub's /v1 and /mcp calls are attributed to the session ----
	var usageRows int
	e2eWaitFor(t, "the usage event of the stub's chat completion", func() bool {
		usageRows = 0
		for _, e := range srv.Usage.All() {
			if e.AgentSessionID == sessID {
				usageRows++
				if e.TokenID != "tok_agent_owner" || e.UserID != "usr_owner" || e.SessionSource != "agent" || e.Model != e2eModel {
					t.Fatalf("usage event %+v", e)
				}
			}
		}
		return usageRows > 0
	})
	if usageRows != 1 {
		t.Fatalf("usage events of the session = %d, want 1", usageRows)
	}
	calls, err := srv.Routes.McpToolCallsByToken(ctx, "tok_agent_owner", 10)
	if err != nil {
		t.Fatal(err)
	}
	stubCalls := stubEvents(recs, "mcp_call")
	if len(stubCalls) != 1 || stubCalls[0]["status"] != float64(http.StatusOK) {
		t.Fatalf("the stub's tools/call = %v", stubCalls)
	}
	if len(calls) != 1 || calls[0].AgentSessionID != sessID || "e2e_"+calls[0].Tool != stubCalls[0].str("tool") {
		t.Fatalf("mcp tool calls = %+v, want the stub's call with the session", calls)
	}

	// ---- 4. an external ACP client loads the same session and prompts ----
	client := startE2EACPClient(t, opACP, ts.URL+"/acp/e2e", "own-secret")
	client.call("initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}})
	_, replay := client.call("session/load", map[string]any{"sessionId": sessID, "cwd": "/home/editor/project", "mcpServers": []any{}})
	if got := e2eUpdateTexts(replay); !containsAll(got,
		"user_message_chunk:hello stub", "agent_message_chunk:echo: hello stub",
		"user_message_chunk:please use tools", "agent_message_chunk:echo: please use tools\ntools: permission=allow v1=200 mcp=200") {
		t.Fatalf("session/load replay = %v", got)
	}
	res, live := client.call("session/prompt", map[string]any{"sessionId": sessID, "prompt": []any{map[string]string{"type": "text", "text": "from the editor"}}})
	var stop struct {
		StopReason string `json:"stopReason"`
	}
	if err := json.Unmarshal(res.Result, &stop); err != nil || stop.StopReason != "end_turn" {
		t.Fatalf("external prompt result %s", res.Result)
	}
	if got := e2eUpdateTexts(live); !containsAll(got, "agent_message_chunk:echo: from the editor") {
		t.Fatalf("external prompt updates = %v", got)
	}
	recs, _ = stubLog(t, stubLogPath)
	var prompts []string
	for _, r := range stubEvents(recs, "prompt") {
		prompts = append(prompts, r.str("text"))
	}
	if strings.Join(prompts, "|") != "hello stub|please use tools|from the editor" {
		t.Fatalf("prompts the stub got = %v", prompts)
	}
	if err := client.stdin.Close(); err != nil {
		t.Fatal(err)
	}
	if err := client.cmd.Wait(); err != nil {
		t.Fatalf("op-acp exit: %v; stderr: %s", err, client.stderr.String())
	}

	// ---- 4b. an on-demand release is masked on the instance before the stub receives it ----
	startRun("release:e2e-token", map[string]any{})
	waitTurn("release: e2e-token=200")
	masks := router.maskPosts()
	if len(masks) != 1 || masks[0].name != "e2e-token" || masks[0].value != releaseSecret ||
		masks[0].path != "/c/"+tpl.ContainerID+"/u/"+sess.InstanceKey {
		t.Fatalf("router mask posts = %+v, want the one released value for the session's instance", masks)
	}
	// The router and the stub append to one log file, so the line order is the real order:
	// the router recorded the mask before the stub logged the release answer.
	recs, _ = stubLog(t, stubLogPath)
	maskAt, releaseAt := -1, -1
	for i, r := range recs {
		switch {
		case r.str("event") == "router_mask" && r.str("value") == releaseSecret && maskAt < 0:
			maskAt = i
		case r.str("event") == "release" && r.str("name") == "e2e-token" && releaseAt < 0:
			releaseAt = i
			if r["status"] != float64(http.StatusOK) || r.str("value") != releaseSecret {
				t.Fatalf("the stub's release record = %v", r)
			}
		}
	}
	if maskAt < 0 || releaseAt < 0 || maskAt > releaseAt {
		t.Fatalf("router_mask at line %d, stub release at line %d; want the mask first", maskAt, releaseAt)
	}
	if rows, err := srv.Routes.VaultAccessByEntry(ctx, secretEntry.ID, 50); err != nil || len(rows) != 1 ||
		rows[0].Kind != routing.VaultAccessReleaseOnDemand || rows[0].Outcome != "ok" {
		t.Fatalf("vault access rows of the released secret = %+v, %v", rows, err)
	}

	// ---- 5. stop: the instance DELETE reaches the router, the run token is refused ----
	tokenProbe := func() int {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/models", nil)
		req.Header.Set("Authorization", "Bearer "+runToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	if code := tokenProbe(); code != http.StatusOK {
		t.Fatalf("run token before the stop = %d", code)
	}
	if rec := doJSON(t, srv, env.owner, http.MethodPost, "/api/portal/agents/sessions/"+sessID+"/stop", ""); rec.Code >= 300 {
		t.Fatalf("stop = %d %s", rec.Code, rec.Body.String())
	}
	deletes, _, _ := router.snapshot()
	wantDelete := "/c/" + tpl.ContainerID + "/u/" + sess.InstanceKey
	if len(deletes) != 1 || deletes[0] != wantDelete || sess.InstanceKey == "" {
		t.Fatalf("router deletes = %v, want [%s]", deletes, wantDelete)
	}
	e2eWaitFor(t, "the stub process to end", func() bool { return router.running() == 0 })
	ended, err := srv.Routes.AgentSessionByID(ctx, sessID)
	if err != nil {
		t.Fatal(err)
	}
	if ended.State != routing.AgentStateEnded || ended.EndReason != routing.AgentEndUserStopped {
		t.Fatalf("session after the stop = %s / %s", ended.State, ended.EndReason)
	}
	if code := tokenProbe(); code != http.StatusUnauthorized {
		t.Fatalf("run token after the stop = %d, want 401", code)
	}
	gitReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/git/"+e2eGitHost+"/org/repo.git/info/refs?service=git-upload-pack", nil)
	gitReq.Header.Set("Authorization", "Bearer "+runToken)
	gitResp, err := http.DefaultClient.Do(gitReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = gitResp.Body.Close()
	if gitResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("git broker after the stop = %d, want 401", gitResp.StatusCode)
	}

	// ---- 6. a crashed instance ends its session instance_crashed with its last stderr line ----
	crashChat := doJSON(t, srv, env.owner, http.MethodPost, "/api/portal/chats", `{"title":"","content":{"messages":[]}}`)
	if crashChat.Code != http.StatusCreated {
		t.Fatalf("create second chat = %d %s", crashChat.Code, crashChat.Body.String())
	}
	_ = json.Unmarshal(crashChat.Body.Bytes(), &chat)
	// Every instance clones into the one AGENT_REPO_DIR of the router's base environment (a
	// container of its own would give each an empty one): clear the first instance's clone.
	if err := os.RemoveAll(filepath.Join(tmp, "workspace")); err != nil {
		t.Fatal(err)
	}
	startRun("hello again", map[string]any{
		"agent_template_id": tpl.ID, "run_as_token_id": "tok_agent_owner", "vault_entry_ids": []string{entry.ID},
	})
	waitTurn("echo: hello again")
	crashSettings, err := svc.AgentChatSettings(ctx, e2eOwner, chat.ID)
	if err != nil || crashSettings.AgentSessionID == "" || crashSettings.AgentSessionID == sessID {
		t.Fatalf("second chat settings = %+v, %v; want a new session", crashSettings, err)
	}
	crashCtx, stopCrashSSE := context.WithCancel(ctx)
	defer stopCrashSSE()
	crashReq, _ := http.NewRequestWithContext(crashCtx, http.MethodGet, ts.URL+"/api/portal/chats/"+chat.ID+"/events", nil)
	crashReq.AddCookie(env.owner)
	crashResp, err := http.DefaultClient.Do(crashReq)
	if err != nil {
		t.Fatal(err)
	}
	defer crashResp.Body.Close()
	crashFrames := e2eSSE(t, crashResp.Body)
	e2eFrame(t, crashFrames, "snapshot", `"state":"ready"`)
	startRun("crash now", map[string]any{})
	ended2 := e2eFrame(t, crashFrames, "agent_state", `"end_reason":"instance_crashed"`)
	var endState struct {
		State     string `json:"state"`
		EndReason string `json:"end_reason"`
		Detail    string `json:"detail"`
	}
	if err := json.Unmarshal([]byte(ended2.data), &endState); err != nil ||
		endState.EndReason != routing.AgentEndInstanceCrashed || endState.Detail != "fatal: e2e crash" {
		t.Fatalf("the chat's end event = %s (%v), want instance_crashed with the stub's last stderr line", ended2.data, err)
	}
	crashed, err := srv.Routes.AgentSessionByID(ctx, crashSettings.AgentSessionID)
	if err != nil {
		t.Fatal(err)
	}
	if crashed.EndReason != routing.AgentEndInstanceCrashed {
		t.Fatalf("second session = %s / %s, want ended instance_crashed", crashed.State, crashed.EndReason)
	}
}
