// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/wlrt/docker"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---- fake attach: a stdio process per Docker container ----

// fakeAttach is one Attach of the fake daemon: an echo process that writes
// every line it reads on stdin back to stdout.
type fakeAttach struct {
	dockerID string
	stdinR   *io.PipeReader
	stdinW   *io.PipeWriter
	stdoutR  *io.PipeReader
	stdoutW  *io.PipeWriter
}

func (f *fakeDocker) Attach(_ context.Context, id string) (*docker.AttachedStream, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("attach " + id)
	if c := f.ctrs[id]; c == nil || !c.running {
		return nil, &docker.Error{Reason: docker.ReasonNotFound}
	}
	a := &fakeAttach{dockerID: id}
	a.stdinR, a.stdinW = io.Pipe()
	a.stdoutR, a.stdoutW = io.Pipe()
	f.attached = append(f.attached, a)
	go func() {
		sc := bufio.NewScanner(a.stdinR)
		for sc.Scan() {
			if _, err := a.stdoutW.Write(append(sc.Bytes(), '\n')); err != nil {
				return
			}
		}
	}()
	var once sync.Once
	closeFn := func() error {
		once.Do(func() {
			_ = a.stdinR.Close()
			_ = a.stdoutR.Close()
		})
		return nil
	}
	return &docker.AttachedStream{Stdin: a.stdinW, Stdout: a.stdoutR, Close: closeFn}, nil
}

func (f *fakeDocker) Restart(_ context.Context, id string, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("restart " + id)
	if f.ctrs[id] == nil {
		return &docker.Error{Reason: docker.ReasonNotFound}
	}
	return nil
}

// exitProcess makes the stdio process of Docker container id exit: the
// container stops and every attach of it sees the end of stdout.
func (f *fakeDocker) exitProcess(id string, code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c := f.ctrs[id]; c != nil {
		c.running, c.exit = false, code
	}
	for _, a := range f.attached {
		if a.dockerID == id {
			_ = a.stdoutW.Close()
		}
	}
}

// ---- harness ----

func stdioSpec(id string) ContainerSpec {
	s := wspec(id, modeOnDemand)
	s.Port, s.HealthPath = nil, ""
	s.WorkloadType, s.Transport = WorkloadTypeMCP, TransportStdio
	return s
}

// stdioRouter serves the real router over h's runtime.
func stdioRouter(t *testing.T, h *harness) string {
	t.Helper()
	srv := httptest.NewServer(newRouter(h.r, func() string { return testToken }, h.r.upgraded.track))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

type stdioConn struct {
	net.Conn
	br *bufio.Reader
}

// openStdio sends a relay request on a raw connection and returns the
// response with the connection (for a 101, the relay).
func openStdio(t *testing.T, host, path string, hdr map[string]string) (*http.Response, *stdioConn) {
	t.Helper()
	conn, err := net.Dial("tcp", host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	req, _ := http.NewRequest(http.MethodGet, "http://"+host+path, nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	for k, v := range hdr {
		if v == "" {
			req.Header.Del(k)
			continue
		}
		req.Header.Set(k, v)
	}
	if err := req.Write(conn); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		t.Fatal(err)
	}
	return resp, &stdioConn{Conn: conn, br: br}
}

var upgradeHdr = map[string]string{"Connection": "Upgrade", "Upgrade": "op-mcp-stdio"}

func mustRelay(t *testing.T, host, path string, extra map[string]string) *stdioConn {
	t.Helper()
	hdr := map[string]string{}
	for k, v := range upgradeHdr {
		hdr[k] = v
	}
	for k, v := range extra {
		hdr[k] = v
	}
	resp, c := openStdio(t, host, path, hdr)
	if resp.StatusCode != http.StatusSwitchingProtocols {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("relay %s: status %d %s", path, resp.StatusCode, b)
	}
	if !strings.EqualFold(resp.Header.Get("Upgrade"), "op-mcp-stdio") {
		t.Fatalf("Upgrade %q", resp.Header.Get("Upgrade"))
	}
	return c
}

// roundTrip writes one JSON-RPC line and reads the echoed line.
func (c *stdioConn) roundTrip(t *testing.T, line string) {
	t.Helper()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(c, line+"\n"); err != nil {
		t.Fatal(err)
	}
	got, err := c.br.ReadString('\n')
	if err != nil {
		t.Fatalf("read echo: %v", err)
	}
	if got != line+"\n" {
		t.Fatalf("echo %q, want %q", got, line)
	}
}

// ended reports that the relay connection was closed by the agent.
func (c *stdioConn) ended(t *testing.T) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.br.ReadByte(); !errors.Is(err, io.EOF) {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			t.Fatal("relay connection stays open")
		}
	}
}

func (h *harness) pinsOf(id string) int {
	n := -1
	h.r.call(func() {
		if c := h.r.ctrs[id]; c != nil {
			n = c.pins
		}
	})
	return n
}

// runningDockerID waits until runtime entry id runs and returns its Docker
// container (instances are not separate status entries).
func (h *harness) runningDockerID(id string) string {
	h.t.Helper()
	var got string
	h.waitFor(id+" running", func() bool {
		h.r.call(func() {
			if c := h.r.ctrs[id]; c != nil && c.state == StateRunning {
				got = c.dockerID
			}
		})
		return got != ""
	})
	return got
}

func (h *harness) has(id string) bool {
	ok := false
	h.r.call(func() { ok = h.r.ctrs[id] != nil })
	return ok
}

// ---- tests ----

func TestStdioCreateConfig(t *testing.T) {
	s := stdioSpec("a")
	port := 8080
	s.Port = &port // even a port the definition should not have is never published
	cfg := BuildCreateConfig(s, "op-wl-a", 0)
	if !cfg.OpenStdin || !cfg.AttachStdin || !cfg.AttachStdout || cfg.AttachStderr || cfg.StdinOnce || cfg.Tty {
		t.Fatalf("stdio flags %+v", cfg)
	}
	if len(cfg.HostConfig.PortBindings) != 0 || len(cfg.ExposedPorts) != 0 {
		t.Fatalf("stdio container publishes %v %v", cfg.HostConfig.PortBindings, cfg.ExposedPorts)
	}
	b, _ := json.Marshal(cfg)
	for _, want := range []string{`"OpenStdin":true`, `"AttachStdin":true`, `"AttachStdout":true`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("create body lacks %s: %s", want, b)
		}
	}
	// A generic container keeps its port and gets none of the stdin flags.
	g := BuildCreateConfig(wspec("g", modeOnDemand), "op-wl-g", 0)
	if g.OpenStdin || g.AttachStdin || g.AttachStdout || len(g.HostConfig.PortBindings) != 1 {
		t.Fatalf("generic config %+v", g)
	}
	if gb, _ := json.Marshal(g); strings.Contains(string(gb), "Stdin") || strings.Contains(string(gb), "Attach") || strings.Contains(string(gb), "Tty") {
		t.Fatalf("generic create body changed: %s", gb)
	}
}

func TestStdioRelayRoundTrip(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(stdioSpec("a")))
	host := stdioRouter(t, h)

	c := mustRelay(t, host, "/c/a/stdio", nil)
	st := h.waitState("a", StateRunning)
	c.roundTrip(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	c.roundTrip(t, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if got := fd.callsWith("attach "); len(got) != 1 || got[0] != "attach "+st.DockerID {
		t.Fatalf("attaches %v", got)
	}
	if got := fd.callsWith("restart "); len(got) != 0 {
		t.Fatalf("a fresh process was restarted: %v", got)
	}
	// The relay pins the container for its whole life.
	if p := h.pinsOf("a"); p < 1 {
		t.Fatalf("pins while the relay is open = %d", p)
	}
	_ = c.Close()
	h.waitFor("pins released", func() bool { return h.pinsOf("a") == 0 })
}

func TestNewRelayClosesOldAndRestarts(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(stdioSpec("a")))
	host := stdioRouter(t, h)

	first := mustRelay(t, host, "/c/a/stdio", nil)
	st := h.waitState("a", StateRunning)
	first.roundTrip(t, `{"jsonrpc":"2.0","id":1,"method":"initialize"}`)

	second := mustRelay(t, host, "/c/a/stdio", nil)
	first.ended(t)
	second.roundTrip(t, `{"jsonrpc":"2.0","id":1,"method":"initialize"}`)

	if got := fd.callsWith("restart "); len(got) != 1 || got[0] != "restart "+st.DockerID {
		t.Fatalf("restarts %v, want exactly one of %s", got, st.DockerID)
	}
	// The restart comes before the second attach: the new relay meets a
	// fresh process.
	var order []string
	for _, c := range fd.allCalls() {
		if strings.HasPrefix(c, "restart ") || strings.HasPrefix(c, "attach ") {
			order = append(order, strings.Fields(c)[0])
		}
	}
	if strings.Join(order, ",") != "attach,restart,attach" {
		t.Fatalf("order %v", order)
	}
	// The relay restart is no crash: the container keeps running, same id.
	if s, _ := h.status("a"); s.State != StateRunning || s.DockerID != st.DockerID || s.Restarts != 0 {
		t.Fatalf("status after relay restart %+v", s)
	}
}

func TestStdioRelayNeedsUpgrade(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(stdioSpec("a")))
	host := stdioRouter(t, h)

	cases := []struct {
		name, path string
		hdr        map[string]string
		code       string
	}{
		{"no upgrade", "/c/a/stdio", nil, "router.upgrade_required"},
		{"websocket upgrade", "/c/a/stdio", map[string]string{"Connection": "Upgrade", "Upgrade": "websocket"}, "router.upgrade_required"},
		{"upgrade without connection token", "/c/a/stdio", map[string]string{"Upgrade": "op-mcp-stdio"}, "router.upgrade_required"},
		{"http path", "/c/a/mcp", nil, "router.stdio_only"},
		{"http path with upgrade", "/c/a/", upgradeHdr, "router.stdio_only"},
	}
	for _, tc := range cases {
		resp, _ := openStdio(t, host, tc.path, tc.hdr)
		var body map[string]string
		_ = json.NewDecoder(resp.Body).Decode(&body)
		if resp.StatusCode != http.StatusBadRequest || body["code"] != tc.code || resp.Header.Get(RouterErrorHeader) != "1" {
			t.Errorf("%s: status %d body %v", tc.name, resp.StatusCode, body)
		}
	}
	h.settled()
	if got := fd.callsWith("create "); len(got) != 0 {
		t.Fatalf("a refused request started the container: %v", got)
	}
}

func TestStdioExitEndsInstance(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	def := stdioSpec("m")
	def.PerUser, def.MaxInstances = true, 5
	h.r.Apply(docOf(def))
	host := stdioRouter(t, h)
	key := ikey(1)
	iid := InstanceID("m", key)
	env := map[string]string{HeaderInstanceEnv: encodeEnv(t, map[string]string{"OP_USER_ID": "u1"})}

	c := mustRelay(t, host, "/c/m/u/"+key+"/stdio", env)
	first := h.runningDockerID(iid)
	c.roundTrip(t, `{"jsonrpc":"2.0","id":1,"method":"initialize"}`)

	fd.exitProcess(first, 0)
	c.ended(t)
	h.waitFor("instance gone", func() bool { return !h.has(iid) })

	// The next request meets no instance: without the environment it is
	// asked for it, with it a new instance (a new process) starts.
	resp, _ := openStdio(t, host, "/c/m/u/"+key+"/stdio", upgradeHdr)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("after exit without env: %d", resp.StatusCode)
	}
	c2 := mustRelay(t, host, "/c/m/u/"+key+"/stdio", env)
	if h.runningDockerID(iid) == first {
		t.Fatal("the exited process was reused")
	}
	c2.roundTrip(t, `{"jsonrpc":"2.0","id":1,"method":"initialize"}`)
	if got := fd.callsWith("restart "); len(got) != 0 {
		t.Fatalf("a new instance is a fresh process, no restart: %v", got)
	}
}

func TestStdioLogFollowerSkipsStdout(t *testing.T) {
	fd := newFakeDocker()
	// The daemon would send no stdout for stdout=0; this one does anyway,
	// and the follower still drops it.
	fd.logStream = mux(muxFrame(1, "tool result with a credential\n"), muxFrame(2, "server warning\n"))
	h := newHarness(t, fd, nil)
	s := stdioSpec("a")
	s.Mode = modePinned
	h.r.Apply(docOf(s))
	h.waitState("a", StateRunning)
	h.waitFor("stdio follower", func() bool { return len(fd.logFlags()) >= 1 })
	if f := fd.logFlags(); f[0] {
		t.Fatalf("stdio follower requested stdout: %v", f)
	}
	h.waitFor("stderr line", func() bool { return h.retained("a", "server warning") })
	if h.retained("a", "credential") {
		t.Fatal("stdout of a stdio container reached the log hub")
	}

	// A generic container still follows both streams.
	fd2 := newFakeDocker()
	fd2.logStream = mux(muxFrame(1, "plain stdout\n"))
	h2 := newHarness(t, fd2, nil)
	h2.r.Apply(docOf(wspec("g", modePinned)))
	h2.waitState("g", StateRunning)
	h2.waitFor("generic follower", func() bool { return len(fd2.logFlags()) >= 1 })
	if f := fd2.logFlags(); !f[0] {
		t.Fatalf("generic follower skipped stdout: %v", f)
	}
	h2.waitFor("stdout line", func() bool { return h2.retained("g", "plain stdout") })
}

// A stdio container is not proxied for a container of another type: only
// an MCP container whose transport is stdio has the relay.
func TestRouterStdioPathOfHTTPContainerIsAnOrdinaryPath(t *testing.T) {
	up := newRecordingUpstream(t)
	fe := &fakeEnsurer{addr: hostOf(up.Server), wtype: "mcp", shared: true, transport: "http"}
	srv := routerServer(t, fe)
	resp := authedGet(t, srv.URL+"/c/abc/stdio", nil)
	if resp.StatusCode != http.StatusOK || up.last().URL.Path != "/stdio" {
		t.Fatalf("status %d", resp.StatusCode)
	}
}
