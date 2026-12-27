// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"op-ai-server-agent/internal/vmproto"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// frame is one demultiplexed stdcopy frame.
type frame struct {
	stream byte
	data   string
}

// readFrame reads one stdcopy frame: an 8-byte header [stream,0,0,0,len
// BE32] and the payload.
func readFrame(t *testing.T, r io.Reader) (frame, error) {
	t.Helper()
	var hdr [8]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return frame{}, err
	}
	if hdr[1] != 0 || hdr[2] != 0 || hdr[3] != 0 {
		t.Fatalf("header %v: bytes 1-3 not zero", hdr)
	}
	p := make([]byte, binary.BigEndian.Uint32(hdr[4:]))
	if _, err := io.ReadFull(r, p); err != nil {
		t.Fatalf("payload: %v", err)
	}
	return frame{stream: hdr[0], data: string(p)}, nil
}

// readFrames reads frames until the stream ends cleanly.
func readFrames(t *testing.T, r io.Reader) []frame {
	t.Helper()
	var out []frame
	for {
		f, err := readFrame(t, r)
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		out = append(out, f)
	}
}

func logMsg(stream, line string) vmproto.Msg {
	return vmproto.Msg{Type: "log", Log: &vmproto.Log{Stream: stream, Line: []byte(line)}}
}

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

func TestLogsStdcopyFraming(t *testing.T) {
	h := newVMHarness(t)
	id := h.createStart(t, testSpec("ctr_a"))
	ctx := context.Background()
	gs := h.g.session(h.cidOf(t, id))

	follow, err := h.b.Logs(ctx, id, time.Time{}, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = follow.Close() }()
	gs.send(logMsg("stderr", "old\n"))
	if f, err := readFrame(t, follow); err != nil || f != (frame{2, "old\n"}) {
		t.Fatalf("first frame = %+v, %v", f, err)
	}
	h.clk.Advance(time.Second)
	since := h.clk.Now()
	gs.send(logMsg("stdout", "out\n"))
	gs.send(logMsg("stderr", "err\n"))
	for _, want := range []frame{{1, "out\n"}, {2, "err\n"}} {
		if f, err := readFrame(t, follow); err != nil || f != want {
			t.Fatalf("frame = %+v, %v; want %+v", f, err, want)
		}
	}
	gs.send(exitedMsg(0))
	if rest := readFrames(t, follow); len(rest) != 0 {
		t.Fatalf("frames after the exit: %+v", rest)
	}

	rc, err := h.b.Logs(ctx, id, since, true)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	want := append([]byte{1, 0, 0, 0, 0, 0, 0, 4}, "out\n"...)
	want = append(want, 2, 0, 0, 0, 0, 0, 0, 4)
	want = append(want, "err\n"...)
	if !bytes.Equal(raw, want) {
		t.Fatalf("Logs since = %v, want %v", raw, want)
	}
	_, err = h.b.Logs(ctx, "vm-unknown", since, true)
	assertReason(t, err, ReasonNotFound)
}

func TestLogsStdoutFalseIsStderrOnly(t *testing.T) {
	h := newVMHarness(t)
	id := h.createStart(t, testSpec("ctr_a"))
	gs := h.g.session(h.cidOf(t, id))
	gs.send(logMsg("stdout", "secret\n"))
	gs.send(logMsg("stderr", "err\n"))
	gs.send(logMsg("other", "dropped\n"))
	gs.send(exitedMsg(0))
	h.waitExited(t, id)
	rc, err := h.b.Logs(context.Background(), id, time.Time{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := readFrames(t, rc); !reflect.DeepEqual(got, []frame{{2, "err\n"}}) {
		t.Fatalf("frames = %+v, want only the stderr line", got)
	}
}

func TestLogsCancelledCtxEndsStream(t *testing.T) {
	h := newVMHarness(t)
	id := h.createStart(t, testSpec("ctr_a"))
	ctx, cancel := context.WithCancel(context.Background())
	rc, err := h.b.Logs(ctx, id, time.Time{}, true)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := readFrame(t, rc); !errors.Is(err, context.Canceled) {
		t.Fatalf("read after cancel: %v, want context.Canceled", err)
	}
}

func TestAttachStderrBeforeStart(t *testing.T) {
	h := newVMHarness(t)
	id, err := h.b.Create(context.Background(), testSpec("ctr_a"))
	if err != nil {
		t.Fatal(err)
	}
	rc, err := h.b.AttachStderr(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	h.g.onStart = func(s *guestSession, _ vmproto.StartConfig) {
		s.send(logMsg("stderr", "early\n"))
		s.send(vmproto.Msg{Type: "started"})
		s.send(logMsg("stdout", "out\n"))
		s.send(logMsg("stderr", "late\n"))
		s.send(exitedMsg(0))
	}
	if err := h.b.Start(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if got := readFrames(t, rc); !reflect.DeepEqual(got, []frame{{2, "early\n"}, {2, "late\n"}}) {
		t.Fatalf("frames = %+v", got)
	}
}

func TestAttachStderrSurvivesFailedBoot(t *testing.T) {
	h := newVMHarness(t)
	id, err := h.b.Create(context.Background(), testSpec("ctr_a"))
	if err != nil {
		t.Fatal(err)
	}
	rc, err := h.b.AttachStderr(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	h.g.onStart = func(s *guestSession, _ vmproto.StartConfig) {
		s.send(vmproto.Msg{Type: "error", Error: &vmproto.Error{Code: "user_unknown"}})
	}
	assertReason(t, h.b.Start(context.Background(), id), ReasonStartFailed)
	h.g.mu.Lock()
	h.g.onStart = func(s *guestSession, _ vmproto.StartConfig) {
		s.send(vmproto.Msg{Type: "started"})
		s.send(logMsg("stderr", "second boot\n"))
		s.send(exitedMsg(0))
	}
	h.g.mu.Unlock()
	if err := h.b.Start(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if got := readFrames(t, rc); !reflect.DeepEqual(got, []frame{{2, "second boot\n"}}) {
		t.Fatalf("frames = %+v", got)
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

func TestRemoveEndsLogStreams(t *testing.T) {
	h := newVMHarness(t)
	id, err := h.b.Create(context.Background(), testSpec("ctr_a"))
	if err != nil {
		t.Fatal(err)
	}
	rc, err := h.b.AttachStderr(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.b.Remove(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if got := readFrames(t, rc); len(got) != 0 {
		t.Fatalf("frames = %+v", got)
	}
}
