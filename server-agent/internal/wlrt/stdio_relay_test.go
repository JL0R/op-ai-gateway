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

// Restart stops the process (the container is not running while the
// restart is held at restartGate, and its stderr attaches end, as dockerd's
// do), then starts it again.
func (f *fakeDocker) Restart(_ context.Context, id string, _ time.Duration) error {
	f.mu.Lock()
	f.record("restart " + id)
	c := f.ctrs[id]
	if c == nil {
		f.mu.Unlock()
		return &docker.Error{Reason: docker.ReasonNotFound}
	}
	c.running = false
	f.endStderrLocked(id)
	gate := f.restartGate
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-time.After(5 * time.Second):
		}
	}
	f.mu.Lock()
	c.running = true
	f.mu.Unlock()
	return nil
}

// fakeStderr is one stderr attach stream a test writes frames to.
type fakeStderr struct {
	pr *io.PipeReader
	pw *io.PipeWriter
}

// queueStderr queues n stderr attach streams, handed out one per
// AttachStderr call.
func (f *fakeDocker) queueStderr(n int) []*fakeStderr {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*fakeStderr, n)
	for i := range out {
		pr, pw := io.Pipe()
		out[i] = &fakeStderr{pr: pr, pw: pw}
		f.stderrQueue = append(f.stderrQueue, out[i])
	}
	return out
}

// write feeds one frame to the stream's reader (the follower), failing
// the test when nobody reads it.
func (fs *fakeStderr) write(t *testing.T, b []byte) {
	t.Helper()
	done := make(chan error, 1)
	go func() { _, err := fs.pw.Write(b); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("stderr write: %v", err)
		}
	case <-time.After(5 * time.Second):
		_ = fs.pw.Close()
		t.Fatal("nobody reads the stderr attach")
	}
}

func (f *fakeDocker) AttachStderr(_ context.Context, id string) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("attach-stderr " + id)
	if f.ctrs[id] == nil {
		return nil, &docker.Error{Reason: docker.ReasonNotFound}
	}
	if len(f.stderrQueue) == 0 {
		return io.NopCloser(strings.NewReader("")), nil
	}
	fs := f.stderrQueue[0]
	f.stderrQueue = f.stderrQueue[1:]
	if f.stderrOf == nil {
		f.stderrOf = map[string][]*fakeStderr{}
	}
	f.stderrOf[id] = append(f.stderrOf[id], fs)
	return fs.pr, nil
}

// endStderrLocked ends the stderr attaches of Docker container id (its
// process stopped).
func (f *fakeDocker) endStderrLocked(id string) {
	for _, fs := range f.stderrOf[id] {
		_ = fs.pw.Close()
	}
	delete(f.stderrOf, id)
}

func (f *fakeDocker) setGates(restart, inspect chan struct{}) {
	f.mu.Lock()
	f.restartGate, f.inspectHold = restart, inspect
	f.mu.Unlock()
}

func (f *fakeDocker) heldInspects() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.inspectsHeld
}

// exitProcess makes the stdio process of Docker container id exit: the
// container stops and every attach of it sees the end of stdout.
func (f *fakeDocker) exitProcess(id string, code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c := f.ctrs[id]; c != nil {
		c.running, c.exit = false, code
	}
	f.endStderrLocked(id)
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

// ended asserts that the agent closed the relay connection: EOF (or a
// reset), never data and never a connection that stays open.
func (c *stdioConn) ended(t *testing.T) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	b, err := c.br.ReadByte()
	switch {
	case err == nil:
		t.Fatalf("relay connection delivered %q instead of ending", b)
	case errors.Is(err, io.EOF):
	default:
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
	cfg := BuildCreateConfig(s, "op-wl-a", 0, nil)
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
	g := BuildCreateConfig(wspec("g", modeOnDemand), "op-wl-g", 0, nil)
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
	streams := fd.queueStderr(1)
	h := newHarness(t, fd, nil)
	s := stdioSpec("a")
	s.Mode = modePinned
	h.r.Apply(docOf(s))
	st := h.waitState("a", StateRunning)
	// The stderr attach is made before the start, so nothing is missed.
	var order []string
	for _, c := range fd.allCalls() {
		if strings.HasPrefix(c, "attach-stderr ") || strings.HasPrefix(c, "start ") {
			order = append(order, c)
		}
	}
	if len(order) < 2 || order[0] != "attach-stderr "+st.DockerID || order[1] != "start "+st.DockerID {
		t.Fatalf("calls %v, want the stderr attach before the start", order)
	}
	// The daemon sends no stdout on a stderr-only attach; this one does
	// anyway, and the follower still drops it.
	streams[0].write(t, muxFrame(1, "tool result with a credential\n"))
	streams[0].write(t, muxFrame(2, "server warning\n"))
	h.waitFor("stderr line", func() bool { return h.retained("a", "server warning") })
	if h.retained("a", "credential") {
		t.Fatal("stdout of a stdio container reached the log hub")
	}
	if f := fd.logFlags(); len(f) != 0 {
		t.Fatalf("a stdio container was followed through GET /logs: %v", f)
	}

	// A generic container still follows both streams through GET /logs.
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
	if got := fd2.callsWith("attach-stderr "); len(got) != 0 {
		t.Fatalf("generic container attached: %v", got)
	}
}

// The log driver of a stdio container is none: dockerd writes nothing of
// its stdout to disk. A generic container keeps the daemon's driver.
func TestStdioCreateConfigDisablesTheLogDriver(t *testing.T) {
	cfg := BuildCreateConfig(stdioSpec("a"), "op-wl-a", 0, nil)
	if cfg.HostConfig.LogConfig == nil || cfg.HostConfig.LogConfig.Type != "none" {
		t.Fatalf("stdio LogConfig %+v", cfg.HostConfig.LogConfig)
	}
	if g := BuildCreateConfig(wspec("g", modeOnDemand), "op-wl-g", 0, nil); g.HostConfig.LogConfig != nil {
		t.Fatalf("generic LogConfig %+v", g.HostConfig.LogConfig)
	}
}

// eventsOf lists the lifecycle events in container id's log ring.
func (h *harness) eventsOf(id string) []string {
	hub := h.r.logs
	hub.mu.Lock()
	defer hub.mu.Unlock()
	var out []string
	if l := hub.logs[id]; l != nil {
		for _, e := range l.ring.items() {
			if e.Event != "" {
				out = append(out, e.Event)
			}
		}
	}
	return out
}

// Stderr keeps flowing across a relay restart (the follower re-attaches to
// the new process at once), and the restart is marked in the log.
func TestStdioStderrFollowsRelayRestart(t *testing.T) {
	fd := newFakeDocker()
	streams := fd.queueStderr(2)
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(stdioSpec("a")))
	host := stdioRouter(t, h)

	first := mustRelay(t, host, "/c/a/stdio", nil)
	h.waitState("a", StateRunning)
	first.roundTrip(t, `{"jsonrpc":"2.0","id":1,"method":"initialize"}`)
	streams[0].write(t, muxFrame(2, "first process\n"))
	h.waitFor("first stderr", func() bool { return h.retained("a", "first process") })

	second := mustRelay(t, host, "/c/a/stdio", nil)
	first.ended(t)
	second.roundTrip(t, `{"jsonrpc":"2.0","id":1,"method":"initialize"}`)
	streams[1].write(t, muxFrame(2, "second process\n"))
	h.waitFor("second stderr", func() bool { return h.retained("a", "second process") })
	if ev := strings.Join(h.eventsOf("a"), ","); ev != "started,stopped,started" {
		t.Fatalf("events %q, want the relay restart marked as stopped,started", ev)
	}
}

// A monitor reading taken while a relay restart holds the process stopped
// is not an exit (M2), and neither is one dockerd answered during the stop
// but that reaches the owner after the restart is over (M1).
func TestRelayRestartIgnoresTheBriefStop(t *testing.T) {
	for _, held := range []bool{false, true} {
		name := "reading during the restart"
		if held {
			name = "stale reading after the restart"
		}
		t.Run(name, func(t *testing.T) {
			fd := newFakeDocker()
			h := newHarness(t, fd, nil)
			h.r.Apply(docOf(stdioSpec("a")))
			host := stdioRouter(t, h)
			first := mustRelay(t, host, "/c/a/stdio", nil)
			st := h.waitState("a", StateRunning)
			first.roundTrip(t, `{"jsonrpc":"2.0","id":1}`)

			gate, hold := make(chan struct{}), make(chan struct{})
			if held {
				fd.setGates(gate, hold)
			} else {
				fd.setGates(gate, nil)
			}
			got := make(chan *stdioConn, 1)
			go func() { got <- mustRelay(t, host, "/c/a/stdio", nil) }()
			h.waitFor("restart under way", func() bool { return len(fd.callsWith("restart ")) == 1 })
			h.adv(monitorInterval)
			if held {
				h.waitFor("inspect answered during the stop", func() bool { return fd.heldInspects() == 1 })
			} else {
				h.settled()
			}
			close(gate)
			var second *stdioConn
			select {
			case second = <-got:
			case <-time.After(5 * time.Second):
				t.Fatal("relay did not open")
			}
			if held {
				fd.setGates(nil, nil)
				close(hold) // the "not running" reading arrives now
			}
			h.settled()
			h.settled()
			if s, _ := h.status("a"); s.State != StateRunning || s.DockerID != st.DockerID {
				t.Fatalf("the relay restart was taken for an exit: %+v", s)
			}
			second.roundTrip(t, `{"jsonrpc":"2.0","id":2}`)
		})
	}
}

// A second relay to a running per-user instance restarts that instance's
// process (the instance fast path), and only that one.
func TestSecondRelayToRunningInstanceRestarts(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	def := stdioSpec("m")
	def.PerUser, def.MaxInstances = true, 5
	h.r.Apply(docOf(def))
	host := stdioRouter(t, h)
	key := ikey(1)
	env := map[string]string{HeaderInstanceEnv: encodeEnv(t, map[string]string{"OP_USER_ID": "u1"})}
	first := mustRelay(t, host, "/c/m/u/"+key+"/stdio", env)
	id := h.runningDockerID(InstanceID("m", key))
	first.roundTrip(t, `{"jsonrpc":"2.0","id":1}`)

	// The second request brings no environment: the instance exists.
	second := mustRelay(t, host, "/c/m/u/"+key+"/stdio", nil)
	first.ended(t)
	second.roundTrip(t, `{"jsonrpc":"2.0","id":1}`)
	if got := fd.callsWith("restart "); len(got) != 1 || got[0] != "restart "+id {
		t.Fatalf("restarts %v, want one of %s", got, id)
	}
	if got := fd.callsWith("start "); len(got) != 1 {
		t.Fatalf("starts %v, want the one instance", got)
	}
}

// An adopted stdio container may have met an initialize under the previous
// agent: its first relay restarts it.
func TestFirstRelayToAdoptedContainerRestarts(t *testing.T) {
	fd := newFakeDocker()
	s := stdioSpec("a")
	fd.seed(&fakeCtr{
		id: "kept", name: "op-wl-a", image: testImage, network: "op-wl-a", running: true,
		labels: map[string]string{"op.workload": "1", "op.workload.container": "a", "op.workload.spec": s.SpecHash},
	})
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(s))
	h.waitState("a", StateRunning)
	h.waitFor("stderr follower of the adopted container", func() bool { return len(fd.callsWith("attach-stderr kept")) >= 1 })
	host := stdioRouter(t, h)
	c := mustRelay(t, host, "/c/a/stdio", nil)
	c.roundTrip(t, `{"jsonrpc":"2.0","id":1}`)
	if got := fd.callsWith("restart "); len(got) != 1 || got[0] != "restart kept" {
		t.Fatalf("restarts %v, want one of the adopted container", got)
	}
	if got := fd.callsWith("create "); len(got) != 0 {
		t.Fatalf("the adopted container was replaced: %v", got)
	}
}

// A force stop closes a live relay.
func TestForceStopClosesTheRelay(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	s := stdioSpec("a")
	h.r.Apply(docOf(s))
	host := stdioRouter(t, h)
	c := mustRelay(t, host, "/c/a/stdio", nil)
	h.waitState("a", StateRunning)
	c.roundTrip(t, `{"jsonrpc":"2.0","id":1}`)
	s.AdminState = adminForceStop
	h.r.Apply(docOf(s))
	c.ended(t)
	h.waitState("a", StateStopped)
}

// A shared stdio container whose process exits takes the crash path: it
// backs off, and the next relay starts a new process after the backoff.
func TestSharedStdioExitBacksOff(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(stdioSpec("a")))
	host := stdioRouter(t, h)
	c := mustRelay(t, host, "/c/a/stdio", nil)
	st := h.waitState("a", StateRunning)
	c.roundTrip(t, `{"jsonrpc":"2.0","id":1}`)

	fd.exitProcess(st.DockerID, 0)
	c.ended(t)
	h.waitState("a", StateBackoff)

	got := make(chan *stdioConn, 1)
	go func() { got <- mustRelay(t, host, "/c/a/stdio", nil) }()
	waitWaiters(h, "a", 1)
	h.adv(backoffBase)
	var next *stdioConn
	select {
	case next = <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("relay after the backoff did not open")
	}
	next.roundTrip(t, `{"jsonrpc":"2.0","id":1}`)
	if s, _ := h.status("a"); s.DockerID == st.DockerID {
		t.Fatal("the exited process was reused")
	}
}

// A connection that cannot be hijacked is refused before anything starts,
// with a code that names the cause.
func TestStdioRelayNeedsAHijackableConnection(t *testing.T) {
	fe := &fakeEnsurer{addr: "127.0.0.1:1", wtype: "mcp", shared: true, transport: TransportStdio}
	rt := newRouter(fe, func() string { return testToken }, nil)
	req := httptest.NewRequest(http.MethodGet, "/c/abc/stdio", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "op-mcp-stdio")
	rec := httptest.NewRecorder() // not a Hijacker
	rt.ServeHTTP(rec, req)
	var body map[string]string
	_ = json.NewDecoder(rec.Body).Decode(&body)
	if rec.Code != http.StatusHTTPVersionNotSupported || body["code"] != "router.http1_required" {
		t.Fatalf("status %d body %v", rec.Code, body)
	}
	if fe.gotID.Load() != nil {
		t.Fatal("the container was ensured for a relay that cannot open")
	}
}

// /stdio is an ordinary, proxied path for an MCP container whose transport
// is http: only a stdio MCP container has the relay.
func TestRouterStdioPathOfHTTPContainerIsAnOrdinaryPath(t *testing.T) {
	up := newRecordingUpstream(t)
	fe := &fakeEnsurer{addr: hostOf(up.Server), wtype: "mcp", shared: true, transport: "http"}
	srv := routerServer(t, fe)
	resp := authedGet(t, srv.URL+"/c/abc/stdio", nil)
	if resp.StatusCode != http.StatusOK || up.last().URL.Path != "/stdio" {
		t.Fatalf("status %d", resp.StatusCode)
	}
}
