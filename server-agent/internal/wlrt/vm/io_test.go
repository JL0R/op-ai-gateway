// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"op-ai-server-agent/internal/vmproto"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func exitedMsg(code int) vmproto.Msg {
	return vmproto.Msg{Type: "exited", Exited: &vmproto.Exited{Code: code}}
}

// waitExited waits until the backend has recorded the end of id's run.
func (h *vmHarness) waitExited(t *testing.T, id string) {
	t.Helper()
	r := h.b.runOf(h.inst(t, id))
	select {
	case <-r.exitCh:
	case <-time.After(testWait):
		t.Fatal("the run never ended")
	}
}

func recvString(t *testing.T, ch <-chan string, what string) string {
	t.Helper()
	select {
	case s := <-ch:
		return s
	case <-time.After(testWait):
		t.Fatalf("never got %s", what)
		return ""
	}
}

func TestDialTCPHeader(t *testing.T) {
	h := newVMHarness(t)
	id := h.createStart(t, testSpec("ctr_a"))
	conn, err := h.b.Dial(context.Background(), id+".vsock:8080")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if hdr := recvString(t, h.g.dataHeaders, "a data header"); hdr != "tcp 8080\n" {
		t.Fatalf("header = %q, want %q", hdr, "tcp 8080\n")
	}
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 4)
	if _, err := io.ReadFull(conn, got); err != nil || string(got) != "ping" {
		t.Fatalf("echo = %q, %v", got, err)
	}
}

func TestDialUnknownInstance(t *testing.T) {
	h := newVMHarness(t)
	_, err := h.b.Dial(context.Background(), "vm-0000000000000000.vsock:8080")
	assertReason(t, err, ReasonNotFound)
	for _, addr := range []string{"vm-1.vsock", "127.0.0.1:8080", "vm-1.vsock:0", "vm-1.vsock:70000", "vm-1.vsock:x"} {
		_, err := h.b.Dial(context.Background(), addr)
		assertReason(t, err, ReasonDialFailed)
	}
	id, err := h.b.Create(context.Background(), testSpec("ctr_a"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.b.Dial(context.Background(), id+".vsock:8080")
	assertReason(t, err, ReasonNotRunning)
}

func TestAttachStdioSingle(t *testing.T) {
	h := newVMHarness(t)
	s := testSpec("ctr_a")
	s.Stdio = true
	id := h.createStart(t, s)
	ctx := context.Background()

	stdin, stdout, closeFn, err := h.b.Attach(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if hdr := recvString(t, h.g.dataHeaders, "a data header"); hdr != "stdio\n" {
		t.Fatalf("header = %q, want stdio", hdr)
	}
	if _, err := stdin.Write([]byte("hi\n")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 3)
	if _, err := io.ReadFull(stdout, got); err != nil || string(got) != "hi\n" {
		t.Fatalf("stdout = %q, %v", got, err)
	}

	_, _, _, err = h.b.Attach(ctx, id)
	assertReason(t, err, ReasonAttachBusy)

	if err := closeFn(); err != nil {
		t.Fatal(err)
	}
	if err := closeFn(); err != nil {
		t.Fatalf("second close: %v", err)
	}
	if _, err := stdout.Read(got); err == nil {
		t.Fatal("stdout reads after close")
	}
	h.g.waitStdioFree(t)

	stdin, _, _, err = h.b.Attach(ctx, id)
	if err != nil {
		t.Fatalf("attach after the first ended: %v", err)
	}
	// Closing stdin ends the whole attachment (no half-close).
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	h.g.waitStdioFree(t)
}

// waitStdioFree waits until the guest's stdio attachment ended.
func (g *fakeGuest) waitStdioFree(t *testing.T) {
	t.Helper()
	select {
	case <-g.stdioFree:
	case <-time.After(testWait):
		t.Fatal("the stdio attachment never ended")
	}
}

func TestPauseUnpauseQMP(t *testing.T) {
	h := newVMHarness(t)
	h.l.qmp = newFakeQMP(false)
	ctx := context.Background()
	created, err := h.b.Create(ctx, testSpec("ctr_b"))
	if err != nil {
		t.Fatal(err)
	}
	assertReason(t, h.b.Pause(ctx, created), ReasonNotRunning)
	if err := h.b.Unpause(ctx, created); err != nil {
		t.Fatalf("Unpause of a created instance: %v", err)
	}
	assertReason(t, h.b.Pause(ctx, "vm-unknown"), ReasonNotFound)

	id := h.createStart(t, testSpec("ctr_a"))
	if err := h.b.Pause(ctx, id); err != nil {
		t.Fatal(err)
	}
	h.l.qmp.waitCmd(t, "stop")
	if err := h.b.Unpause(ctx, id); err != nil {
		t.Fatal(err)
	}
	h.l.qmp.waitCmd(t, "cont")
	if err := h.b.Unpause(ctx, id); err != nil {
		t.Fatalf("Unpause of a running instance: %v", err)
	}
	select {
	case c := <-h.l.qmp.cmds:
		t.Fatalf("Unpause of an instance not paused sent QMP %s", c)
	default:
	}
}

func TestStopResumesPausedVM(t *testing.T) {
	h := newVMHarness(t)
	h.l.qmp = newFakeQMP(false)
	id := h.createStart(t, testSpec("ctr_a"))
	if err := h.b.Pause(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	h.l.qmp.waitCmd(t, "stop")
	ch := goAsync(func() error { return h.b.Stop(context.Background(), id, time.Second) })
	h.l.qmp.waitCmd(t, "cont")
	h.g.waitStop(t)
	if err := waitErr(t, ch); err != nil {
		t.Fatal(err)
	}
}

// expiringCtx is a context whose deadline the test expires.
type expiringCtx struct {
	context.Context
	done chan struct{}
	once sync.Once
}

func newExpiringCtx() *expiringCtx {
	return &expiringCtx{Context: context.Background(), done: make(chan struct{})}
}

func (c *expiringCtx) Done() <-chan struct{} { return c.done }

func (c *expiringCtx) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func (c *expiringCtx) expire() { c.once.Do(func() { close(c.done) }) }

type execOutcome struct {
	id   string
	code int
	err  error
}

func TestExecResultAndRunning(t *testing.T) {
	h := newVMHarness(t)
	id := h.createStart(t, testSpec("ctr_a"))
	ctx := context.Background()

	h.g.mu.Lock()
	h.g.execCode = 3
	h.g.mu.Unlock()
	execID, code, err := h.b.Exec(ctx, id, []string{"/bin/sync", "-f"})
	if err != nil || code != 3 || execID == "" {
		t.Fatalf("Exec = %q, %d, %v; want an id, 3, nil", execID, code, err)
	}
	if req := <-h.g.execReqs; req.ID != execID || !reflect.DeepEqual(req.Argv, []string{"/bin/sync", "-f"}) {
		t.Fatalf("guest got %+v", req)
	}
	<-h.g.statusReqs // the barrier after the exec

	h.g.mu.Lock()
	h.g.execHold = true
	h.g.mu.Unlock()
	dctx := newExpiringCtx()
	ch := make(chan execOutcome, 1)
	go func() {
		id, code, err := h.b.Exec(dctx, id, []string{"/bin/slow"})
		ch <- execOutcome{id, code, err}
	}()
	var req vmproto.Exec
	select {
	case req = <-h.g.execReqs:
	case <-time.After(testWait):
		t.Fatal("the guest never got the exec")
	}
	if got := recvString(t, h.g.statusReqs, "the barrier"); got != req.ID {
		t.Fatalf("barrier exec_status for %q, want %q", got, req.ID)
	}
	dctx.expire()
	var out execOutcome
	select {
	case out = <-ch:
	case <-time.After(testWait):
		t.Fatal("Exec ignored its deadline")
	}
	if out.id != req.ID || !errors.Is(out.err, context.DeadlineExceeded) {
		t.Fatalf("Exec = %+v; want id %s and DeadlineExceeded", out, req.ID)
	}

	running, err := h.b.ExecRunning(ctx, out.id)
	if err != nil || !running {
		t.Fatalf("ExecRunning = %v, %v; want true", running, err)
	}
	if got := recvString(t, h.g.statusReqs, "an exec_status"); got != out.id {
		t.Fatalf("exec_status for %q, want %q", got, out.id)
	}
	h.g.finishExec(t, out.id, 0)
	running, err = h.b.ExecRunning(ctx, out.id)
	if err != nil || running {
		t.Fatalf("ExecRunning after the result = %v, %v; want false", running, err)
	}
	if running, err := h.b.ExecRunning(ctx, "vx-unknown"); err != nil || running {
		t.Fatalf("ExecRunning of an unknown id = %v, %v; want false", running, err)
	}
}

func TestExecRefusedIsReasonOnly(t *testing.T) {
	h := newVMHarness(t)
	id := h.createStart(t, testSpec("ctr_a"))
	ctx := context.Background()
	h.g.mu.Lock()
	h.g.execRefuse = "user_unknown"
	h.g.mu.Unlock()
	execID, _, err := h.b.Exec(ctx, id, []string{"/x"})
	assertReason(t, err, ReasonExecFailed)
	if execID != "" || strings.Contains(err.Error(), "user_unknown") {
		t.Fatalf("Exec = %q, %v; want no id and no guest text", execID, err)
	}
	// The refusal's barrier reply was consumed: the next exec gets its own.
	h.g.mu.Lock()
	h.g.execRefuse, h.g.execCode = "", 7
	h.g.mu.Unlock()
	if _, code, err := h.b.Exec(ctx, id, []string{"/y"}); err != nil || code != 7 {
		t.Fatalf("next Exec = %d, %v; want 7", code, err)
	}
	_, _, err = h.b.Exec(ctx, id, nil)
	assertReason(t, err, ReasonExecFailed)
	created, err := h.b.Create(ctx, testSpec("ctr_b"))
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = h.b.Exec(ctx, created, []string{"/x"})
	assertReason(t, err, ReasonNotRunning)
}

func TestStatsSumsHelpers(t *testing.T) {
	h := newVMHarness(t)
	id := h.createStart(t, testSpec("ctr_a", Mount{Source: "/srv/a", Target: "/a"}))
	per := map[int][2]uint64{}
	for path, v := range map[string][2]uint64{"qemu": {100, 1000}, "passt": {20, 200}, "virtiofsd": {3, 30}} {
		procs := h.l.started(path)
		if len(procs) != 1 {
			t.Fatalf("%d %s processes", len(procs), path)
		}
		per[procs[0].pid] = v
	}
	h.b.procStat = func(pid int) (uint64, uint64, error) {
		v, ok := per[pid]
		if !ok {
			return 0, 0, os.ErrNotExist
		}
		return v[0], v[1], nil
	}
	st, err := h.b.Stats(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if st != (Stats{CPUNanos: 123, MemoryBytes: 1230}) {
		t.Fatalf("Stats = %+v, want {123 1230}", st)
	}
	h.b.procStat = func(int) (uint64, uint64, error) { return 0, 0, os.ErrNotExist }
	_, err = h.b.Stats(context.Background(), id)
	assertReason(t, err, ReasonStatsUnavailable)
}

func TestRestartWaitsForStarted(t *testing.T) {
	h := newVMHarness(t)
	h.g.onRestart = func(*guestSession, *vmproto.Stop) {} // answered by the test
	id := h.createStart(t, testSpec("ctr_a"))
	ch := goAsync(func() error { return h.b.Restart(context.Background(), id, 5*time.Second) })
	var ev restartEvent
	select {
	case ev = <-h.g.restarts:
	case <-time.After(testWait):
		t.Fatal("the guest never got restart")
	}
	if ev.graceMS != 5000 {
		t.Fatalf("restart grace = %d ms, want 5000", ev.graceMS)
	}
	assertNotReturned(t, ch)
	h.clk.Advance(time.Second)
	assertNotReturned(t, ch)
	ev.s.send(vmproto.Msg{Type: "started"})
	if err := waitErr(t, ch); err != nil {
		t.Fatal(err)
	}
	info, err := h.b.Inspect(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Running || !info.StartedAt.Equal(h.clk.Now()) {
		t.Fatalf("after restart: %+v, want running since %v", info, h.clk.Now())
	}
	if n := len(h.l.started("qemu")); n != 1 {
		t.Fatalf("restart booted %d qemus, want the one", n)
	}
}

func TestRestartTimeoutKillsVM(t *testing.T) {
	h := newVMHarness(t)
	h.g.onRestart = func(*guestSession, *vmproto.Stop) {} // never answered
	id := h.createStart(t, testSpec("ctr_a"))
	ch := goAsync(func() error { return h.b.Restart(context.Background(), id, time.Second) })
	<-h.g.restarts
	h.clk.Advance(time.Second + stopReplySlack + startTimeout - time.Millisecond)
	assertNotReturned(t, ch)
	h.clk.Advance(time.Millisecond)
	assertReason(t, waitErr(t, ch), ReasonStartTimeout)
	assertKilled(t, h.l.procs...)
}

func TestRestartBootsAnExitedInstance(t *testing.T) {
	h := newVMHarness(t)
	id := h.createStart(t, testSpec("ctr_a"))
	h.g.session(h.cidOf(t, id)).send(exitedMsg(1))
	h.waitExited(t, id)
	if err := h.b.Restart(context.Background(), id, time.Second); err != nil {
		t.Fatal(err)
	}
	if n := len(h.l.started("qemu")); n != 2 {
		t.Fatalf("%d qemus, want a second boot", n)
	}
	if info, _ := h.b.Inspect(context.Background(), id); !info.Running {
		t.Fatalf("after restart: %+v", info)
	}
}

// writeRootfs puts a prepared image and its meta for digest in dir.
func writeRootfs(t *testing.T, dir, digest string) (img, meta string) {
	t.Helper()
	hex, _ := digestHex(digest)
	rd := filepath.Join(dir, "rootfs")
	if err := os.MkdirAll(rd, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(rootfsMeta{Format: metaFormat, Digest: digest})
	if err != nil {
		t.Fatal(err)
	}
	img, meta = filepath.Join(rd, hex+imgSuffix), filepath.Join(rd, hex+metaSuffix)
	for p, b := range map[string][]byte{img: nil, meta: data} {
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return img, meta
}

func TestRemoveImageKeepsImagesInUse(t *testing.T) {
	h := newVMHarness(t)
	ctx := context.Background()
	other := "sha256:" + strings.Repeat("b", 64)
	usedImg, usedMeta := writeRootfs(t, h.dir, h.img.Digest)
	otherImg, otherMeta := writeRootfs(t, h.dir, other)
	otherRef := "registry.example/other@" + other
	h.src.mu.Lock()
	h.src.images[otherRef] = Rootfs{Path: otherImg, Digest: other}
	h.src.mu.Unlock()
	id, err := h.b.Create(ctx, testSpec("ctr_a"))
	if err != nil {
		t.Fatal(err)
	}
	if got := h.b.InUseImages(); !reflect.DeepEqual(got, map[string]bool{h.img.Digest: true}) {
		t.Fatalf("InUseImages = %v", got)
	}
	assertReason(t, h.b.RemoveImage(ctx, testImageRef), ReasonImageInUse)
	if err := h.b.RemoveImage(ctx, otherRef); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{usedImg, usedMeta} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("RemoveImage removed %s of an image in use", filepath.Base(p))
		}
	}
	for _, p := range []string{otherImg, otherMeta} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("RemoveImage left %s", filepath.Base(p))
		}
	}
	if err := h.b.Remove(ctx, id); err != nil {
		t.Fatal(err)
	}
	if got := h.b.InUseImages(); len(got) != 0 {
		t.Fatalf("InUseImages after Remove = %v", got)
	}
	if err := h.b.RemoveImage(ctx, testImageRef); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(usedImg); err == nil {
		t.Error("RemoveImage left the image once nothing used it")
	}
	assertReason(t, h.b.RemoveImage(ctx, "registry.example/app:latest"), ReasonNotFound)
	if n := h.b.PreparingMB(); n != 0 {
		t.Fatalf("PreparingMB = %d, want 0", n)
	}
}

// writeHookConn is the agent's end of a control connection whose writes
// the test steers: after a write that carries an exec frame it runs
// onExec; a write that carries only exec_status first waits until a past
// write deadline is in force (the expired-ctx abort has taken hold).
type writeHookConn struct {
	net.Conn
	mu     sync.Mutex
	onExec func()
	past   bool
	pastCh chan struct{}
}

func newWriteHookConn(c net.Conn) *writeHookConn {
	return &writeHookConn{Conn: c, pastCh: make(chan struct{})}
}

func (c *writeHookConn) setOnExec(f func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onExec = f
}

func (c *writeHookConn) SetWriteDeadline(t time.Time) error {
	err := c.Conn.SetWriteDeadline(t)
	c.mu.Lock()
	defer c.mu.Unlock()
	past := !t.IsZero() && t.Before(time.Now())
	switch {
	case past && !c.past:
		close(c.pastCh)
	case !past && c.past:
		c.pastCh = make(chan struct{})
	}
	c.past = past
	return err
}

func (c *writeHookConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	onExec := c.onExec
	c.mu.Unlock()
	switch {
	case onExec != nil && bytes.Contains(p, []byte(`"type":"exec",`)):
		n, err := c.Conn.Write(p)
		onExec()
		return n, err
	case onExec != nil && bytes.Contains(p, []byte(`"type":"exec_status"`)):
		for {
			c.mu.Lock()
			past, ch := c.past, c.pastCh
			c.mu.Unlock()
			if past {
				break
			}
			select {
			case <-ch:
			case <-time.After(testWait):
				return 0, errors.New("test: the write deadline never expired")
			}
		}
	}
	return c.Conn.Write(p)
}

func TestExecDeadlineAfterFirstFrameKeepsControl(t *testing.T) {
	h := newVMHarness(t)
	var hook *writeHookConn
	h.b.dial = func(ctx context.Context, cid, port uint32) (net.Conn, error) {
		c, err := h.g.dial(ctx, cid, port)
		if err != nil || port != vmproto.ControlPort {
			return c, err
		}
		hook = newWriteHookConn(c)
		return hook, nil
	}
	id := h.createStart(t, testSpec("ctr_a"))
	h.g.mu.Lock()
	h.g.execHold = true
	h.g.mu.Unlock()
	dctx := newExpiringCtx()
	hook.setOnExec(dctx.expire) // the deadline passes right after the exec frame went out

	execID, _, err := h.b.Exec(dctx, id, []string{"/bin/slow"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Exec err = %v, want DeadlineExceeded", err)
	}
	hook.setOnExec(nil)
	r := h.b.runOf(h.inst(t, id))
	h.b.mu.Lock()
	ctl := r.ctl
	h.b.mu.Unlock()
	if isClosed(ctl.closed) {
		t.Fatal("an exec deadline closed the guest's control connection")
	}
	if req := <-h.g.execReqs; req.ID != execID {
		t.Fatalf("guest exec %q, want %q", req.ID, execID)
	}
	<-h.g.statusReqs // the barrier
	running, err := h.b.ExecRunning(context.Background(), execID)
	if err != nil || !running {
		t.Fatalf("ExecRunning = %v, %v; want true", running, err)
	}
	if got := recvString(t, h.g.statusReqs, "an exec_status"); got != execID {
		t.Fatalf("exec_status for %q, want %q", got, execID)
	}
}

func TestControlSendExpiredCtxKeepsConn(t *testing.T) {
	a, b := net.Pipe()
	defer func() { _ = b.Close() }()
	ctl := newControl(a)
	defer ctl.close()
	ctx, cancel := context.WithCancel(context.Background())
	ch := goAsync(func() error { return ctl.send(ctx, vmproto.Msg{Type: "started"}) })
	cancel() // before or during the write: the peer reads nothing, so nothing is written
	if err := waitErr(t, ch); !errors.Is(err, context.Canceled) {
		t.Fatalf("send err = %v, want context.Canceled", err)
	}
	if isClosed(ctl.closed) {
		t.Fatal("a send that wrote nothing closed the connection")
	}
	ch = goAsync(func() error { return ctl.send(context.Background(), vmproto.Msg{Type: "restart"}) })
	m, err := vmproto.ReadMsg(b)
	if err != nil || m.Type != "restart" {
		t.Fatalf("next frame = %+v, %v; want restart", m, err)
	}
	if err := waitErr(t, ch); err != nil {
		t.Fatal(err)
	}
}
