// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package opguest

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"op-ai-server-agent/internal/vmproto"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// ioDeadline only keeps a broken test from hanging; no test waits on it to
// make progress.
const ioDeadline = 20 * time.Second

// fakeProc is a workload or exec process. Its output pipes are io.Pipes, so
// a write blocks until the guest reads it (back-pressure is real).
type fakeProc struct {
	pid   int
	argv  []string
	env   []string
	dir   string
	cred  Cred
	stdio bool

	stdinR       *io.PipeReader
	stdinW       *io.PipeWriter
	outR, errR   *io.PipeReader
	outW, errW   *io.PipeWriter
	sigs         chan os.Signal
	exitCh       chan [2]any
	exitOnce     sync.Once
	waitOnce     sync.Once
	code         int
	signalString string
}

func (p *fakeProc) Pid() int { return p.pid }

func (p *fakeProc) Wait() (int, string) {
	p.waitOnce.Do(func() {
		st := <-p.exitCh
		p.code, p.signalString = st[0].(int), st[1].(string)
	})
	return p.code, p.signalString
}

func (p *fakeProc) Signal(s os.Signal) error {
	p.sigs <- s
	return nil
}

func (p *fakeProc) Stdin() io.WriteCloser {
	if p.stdinW == nil {
		return nil
	}
	return p.stdinW
}

func (p *fakeProc) Stdout() io.Reader { return p.outR }
func (p *fakeProc) Stderr() io.Reader { return p.errR }

// exit ends the process: its output pipes close, then Wait returns.
func (p *fakeProc) exit(code int, sig string) {
	p.exitOnce.Do(func() {
		_ = p.outW.Close()
		_ = p.errW.Close()
		p.exitCh <- [2]any{code, sig}
	})
}

func (p *fakeProc) noSignal(t *testing.T) {
	t.Helper()
	select {
	case s := <-p.sigs:
		t.Fatalf("unexpected signal %v", s)
	default:
	}
}

func (p *fakeProc) wantSignal(t *testing.T, want os.Signal) {
	t.Helper()
	select {
	case s := <-p.sigs:
		if s != want {
			t.Fatalf("signal = %v, want %v", s, want)
		}
	case <-time.After(ioDeadline):
		t.Fatalf("no signal, want %v", want)
	}
}

type fakeStarter struct {
	mu      sync.Mutex
	nextPID int
	err     error
	started chan *fakeProc
}

func newFakeStarter() *fakeStarter {
	return &fakeStarter{nextPID: 100, started: make(chan *fakeProc, 16)}
}

func (s *fakeStarter) Start(argv, env []string, dir string, cred Cred, stdio bool) (Proc, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return nil, s.err
	}
	s.nextPID++
	p := &fakeProc{
		pid: s.nextPID, argv: argv, env: env, dir: dir, cred: cred, stdio: stdio,
		sigs: make(chan os.Signal, 16), exitCh: make(chan [2]any, 1),
	}
	p.outR, p.outW = io.Pipe()
	p.errR, p.errW = io.Pipe()
	if stdio {
		p.stdinR, p.stdinW = io.Pipe()
	}
	s.started <- p
	return p, nil
}

func (s *fakeStarter) next(t *testing.T) *fakeProc {
	t.Helper()
	select {
	case p := <-s.started:
		return p
	case <-time.After(ioDeadline):
		t.Fatal("no process started")
		return nil
	}
}

func (s *fakeStarter) noneStarted(t *testing.T) {
	t.Helper()
	select {
	case p := <-s.started:
		t.Fatalf("unexpected process %v", p.argv)
	default:
	}
}

type testGuest struct {
	g        *Guest
	starter  *fakeStarter
	clk      *fakeClock
	ctrlAddr string
	dataAddr string
}

func loopbackListener(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// startGuest serves a Guest on loopback listeners until the test ends.
func startGuest(t *testing.T, mutate func(*GuestOptions)) *testGuest {
	t.Helper()
	tg := &testGuest{starter: newFakeStarter(), clk: newFakeClock()}
	o := GuestOptions{Starter: tg.starter, clock: tg.clk, console: io.Discard}
	if mutate != nil {
		mutate(&o)
	}
	tg.g = NewGuest(o)
	ctrl, data := loopbackListener(t), loopbackListener(t)
	tg.ctrlAddr, tg.dataAddr = ctrl.Addr().String(), data.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 2)
	go func() { errc <- tg.g.ServeControl(ctx, ctrl) }()
	go func() { errc <- tg.g.ServeData(ctx, data) }()
	t.Cleanup(func() {
		cancel()
		for range 2 {
			if err := <-errc; err != nil {
				t.Errorf("serve: %v", err)
			}
		}
	})
	return tg
}

func dial(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.SetDeadline(time.Now().Add(ioDeadline))
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func send(t *testing.T, c net.Conn, m vmproto.Msg) {
	t.Helper()
	if err := vmproto.WriteMsg(c, m); err != nil {
		t.Fatalf("write %s: %v", m.Type, err)
	}
}

func next(t *testing.T, c net.Conn) vmproto.Msg {
	t.Helper()
	m, err := vmproto.ReadMsg(c)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return m
}

func wantType(t *testing.T, c net.Conn, typ string) vmproto.Msg {
	t.Helper()
	m := next(t, c)
	if m.Type != typ {
		t.Fatalf("got %s (%+v), want %s", m.Type, m, typ)
	}
	return m
}

func wantError(t *testing.T, c net.Conn, code string) {
	t.Helper()
	m := wantType(t, c, "error")
	if m.Error == nil || m.Error.Code != code {
		t.Fatalf("error = %+v, want code %q", m.Error, code)
	}
}

func wantLog(t *testing.T, c net.Conn, stream, line string) {
	t.Helper()
	m := wantType(t, c, "log")
	if m.Log.Stream != stream || string(m.Log.Line) != line {
		t.Fatalf("log = %s %q, want %s %q", m.Log.Stream, m.Log.Line, stream, line)
	}
}

func (tg *testGuest) hello(t *testing.T) net.Conn {
	t.Helper()
	c := dial(t, tg.ctrlAddr)
	send(t, c, vmproto.Msg{Type: "hello", Hello: &vmproto.Hello{Proto: vmproto.Version, InstanceID: "vm-0123456789abcdef"}})
	wantType(t, c, "hello_ok")
	return c
}

// drop closes c and waits until the guest has noticed that it is gone.
func (tg *testGuest) drop(t *testing.T, c net.Conn) {
	t.Helper()
	tg.g.mu.Lock()
	idle := tg.g.idle
	tg.g.mu.Unlock()
	_ = c.Close()
	select {
	case <-idle:
	case <-time.After(ioDeadline):
		t.Fatal("guest did not notice the dropped control connection")
	}
}

// waitWorkloadExit waits until the guest has recorded the current
// workload's exit (and queued its exited frame).
func (tg *testGuest) waitWorkloadExit(t *testing.T) {
	t.Helper()
	tg.g.mu.Lock()
	done := tg.g.wl.done
	tg.g.mu.Unlock()
	select {
	case <-done:
	case <-time.After(ioDeadline):
		t.Fatal("workload exit not recorded")
	}
}

func (tg *testGuest) start(t *testing.T, c net.Conn, cfg vmproto.StartConfig) *fakeProc {
	t.Helper()
	send(t, c, vmproto.Msg{Type: "start", Start: &cfg})
	wantType(t, c, "started")
	return tg.starter.next(t)
}

func writeAll(t *testing.T, w io.Writer, s string) {
	t.Helper()
	if _, err := io.WriteString(w, s); err != nil {
		t.Fatalf("write %q: %v", s, err)
	}
}

func TestHelloWrongVersionRejected(t *testing.T) {
	tg := startGuest(t, nil)
	c := dial(t, tg.ctrlAddr)
	send(t, c, vmproto.Msg{Type: "hello", Hello: &vmproto.Hello{Proto: 2, InstanceID: "vm-x"}})
	wantError(t, c, "guest_mismatch")
	if _, err := vmproto.ReadMsg(c); !errors.Is(err, io.EOF) {
		t.Fatalf("after guest_mismatch: %v, want EOF (conn closed)", err)
	}
}

func TestHelloRequiredFirst(t *testing.T) {
	tg := startGuest(t, nil)
	c := dial(t, tg.ctrlAddr)
	send(t, c, vmproto.Msg{Type: "start", Start: &vmproto.StartConfig{Argv: []string{"/x"}}})
	wantError(t, c, "hello_required")
	if _, err := vmproto.ReadMsg(c); !errors.Is(err, io.EOF) {
		t.Fatalf("after hello_required: %v, want EOF", err)
	}
	tg.starter.noneStarted(t)
}

func TestControlReconnectKeepsWorkload(t *testing.T) {
	tg := startGuest(t, nil)
	c := tg.hello(t)
	p := tg.start(t, c, vmproto.StartConfig{Argv: []string{"/bin/app"}})
	writeAll(t, p.outW, "one\n")
	wantLog(t, c, "stdout", "one\n")

	tg.drop(t, c)
	// Order holds within a stream; stdout and stderr are read separately.
	writeAll(t, p.outW, "two\n")
	writeAll(t, p.outW, "three\n")
	writeAll(t, p.outW, "four\n")

	c2 := tg.hello(t)
	wantLog(t, c2, "stdout", "two\n")
	wantLog(t, c2, "stdout", "three\n")
	wantLog(t, c2, "stdout", "four\n")
	tg.starter.noneStarted(t)
	// The same workload is still running and supervised.
	send(t, c2, vmproto.Msg{Type: "signal", Signal: &vmproto.Signal{Name: "HUP"}})
	p.wantSignal(t, syscall.SIGHUP)
	p.exit(0, "")
	wantType(t, c2, "exited")
}

func TestNewHelloReplacesConnection(t *testing.T) {
	tg := startGuest(t, nil)
	c := tg.hello(t)
	p := tg.start(t, c, vmproto.StartConfig{Argv: []string{"/bin/app"}})
	c2 := tg.hello(t)
	if _, err := vmproto.ReadMsg(c); err == nil {
		t.Fatal("replaced connection still open")
	}
	writeAll(t, p.outW, "x\n")
	wantLog(t, c2, "stdout", "x\n")
}

func TestExitedWhileDisconnectedDeliveredOnReconnect(t *testing.T) {
	tg := startGuest(t, nil)
	c := tg.hello(t)
	p := tg.start(t, c, vmproto.StartConfig{Argv: []string{"/bin/app"}})
	tg.drop(t, c)
	writeAll(t, p.outW, "last\n")
	p.exit(2, "")
	tg.waitWorkloadExit(t)
	c2 := tg.hello(t)
	wantLog(t, c2, "stdout", "last\n")
	if m := wantType(t, c2, "exited"); m.Exited.Code != 2 {
		t.Fatalf("exited = %+v", m.Exited)
	}
}

func TestLogRingBoundedWhileDisconnected(t *testing.T) {
	tg := startGuest(t, nil)
	c := tg.hello(t)
	p := tg.start(t, c, vmproto.StartConfig{Argv: []string{"/bin/app"}})
	tg.drop(t, c)

	const lineBytes, lines = 1024, 300 // 300 KiB > guestLogRingBytes (256 KiB)
	line := func(i int) string {
		s := fmt.Sprintf("%04d", i)
		return s + strings.Repeat("x", lineBytes-len(s)-1) + "\n"
	}
	for i := range lines {
		writeAll(t, p.outW, line(i))
	}
	p.exit(0, "")
	tg.waitWorkloadExit(t)

	kept := guestLogRingBytes / lineBytes
	dropped := lines - kept
	c2 := tg.hello(t)
	m := wantType(t, c2, "log")
	if m.Log.Stream != "stderr" || !strings.Contains(string(m.Log.Line), fmt.Sprintf("dropped %d log lines", dropped)) {
		t.Fatalf("first frame = %s %q, want the dropped-count notice", m.Log.Stream, m.Log.Line)
	}
	for i := dropped; i < lines; i++ {
		wantLog(t, c2, "stdout", line(i))
	}
	wantType(t, c2, "exited")
}

func TestUnknownTypeIsError(t *testing.T) {
	tg := startGuest(t, nil)
	c := tg.hello(t)
	send(t, c, vmproto.Msg{Type: "bogus"})
	wantError(t, c, "unknown_type")
	send(t, c, vmproto.Msg{Type: "prepare", Prepare: &vmproto.PrepareConfig{}})
	wantError(t, c, "not_prepare_mode")
}

func TestPrepareRepliesPreparedThenPowersOff(t *testing.T) {
	after := make(chan struct{})
	var got vmproto.PrepareConfig
	tg := startGuest(t, func(o *GuestOptions) {
		o.prepare = func(cfg vmproto.PrepareConfig) (int64, error) {
			got = cfg
			return 4096, nil
		}
		o.afterPrepared = func(net.Conn) { close(after) }
	})
	c := tg.hello(t)
	layers := []vmproto.PrepLayer{{Digest: "sha256:" + strings.Repeat("a", 64), MediaType: mediaTypeOCILayer}}
	send(t, c, vmproto.Msg{Type: "prepare", Prepare: &vmproto.PrepareConfig{Layers: layers}})
	if m := wantType(t, c, "prepared"); m.Prepared.Bytes != 4096 {
		t.Fatalf("prepared = %+v", m.Prepared)
	}
	<-after
	if len(got.Layers) != 1 || got.Layers[0] != layers[0] {
		t.Fatalf("prepare got %+v", got)
	}
}

func TestPrepareFailureSendsOnlyTheCode(t *testing.T) {
	powered := false
	var console syncBuffer
	tg := startGuest(t, func(o *GuestOptions) {
		o.console = &console
		o.prepare = func(vmproto.PrepareConfig) (int64, error) {
			return 0, fmt.Errorf("opguest: layer 0: %w", fmt.Errorf("%w: %q", ErrEscape, "../../etc/shadow"))
		}
		o.afterPrepared = func(net.Conn) { powered = true }
	})
	c := tg.hello(t)
	send(t, c, vmproto.Msg{Type: "prepare", Prepare: &vmproto.PrepareConfig{}})
	m := wantType(t, c, "error")
	if *m.Error != (vmproto.Error{Code: "layer_invalid"}) {
		t.Fatalf("error = %+v", m.Error)
	}
	if powered {
		t.Fatal("powered off after a failed preparation")
	}
	if !strings.Contains(console.String(), "../../etc/shadow") {
		t.Fatalf("console = %q, want the failure detail there", console.String())
	}
}

// syncBuffer is a console a test can read while the guest writes to it.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func writeFile(t *testing.T, root, name, body string) {
	t.Helper()
	p := root + "/" + name
	if err := os.MkdirAll(p[:strings.LastIndex(p, "/")], 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// readReply reads a data-channel target reply.
func readReply(t *testing.T, br *bufio.Reader) error {
	t.Helper()
	return vmproto.ReadTargetReply(br)
}

// TestPrepareFailureCodes pins the finer prepare codes the agent logs: a full
// rootfs, a malformed or escaping layer, and the fallback for the rest.
func TestPrepareFailureCodes(t *testing.T) {
	for want, err := range map[string]error{
		"rootfs_no_space":       fmt.Errorf("opguest: layer 2: entry %q: %w", "x", &fs.PathError{Op: "write", Path: "/mnt/out/x", Err: syscall.ENOSPC}),
		"layer_invalid":         fmt.Errorf("opguest: layer 0: %w", fmt.Errorf("%w: unsupported tar entry type", ErrLayerInvalid)),
		"rootfs_prepare_failed": errors.New("mke2fs: exit status 1"),
	} {
		t.Run(want, func(t *testing.T) {
			tg := startGuest(t, func(o *GuestOptions) {
				o.prepare = func(vmproto.PrepareConfig) (int64, error) { return 0, err }
			})
			c := tg.hello(t)
			send(t, c, vmproto.Msg{Type: "prepare", Prepare: &vmproto.PrepareConfig{}})
			if m := wantType(t, c, "error"); m.Error.Code != want {
				t.Fatalf("code = %q, want %q", m.Error.Code, want)
			}
		})
	}
}
