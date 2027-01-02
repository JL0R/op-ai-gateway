// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"op-ai-server-agent/internal/ocipull"
	"op-ai-server-agent/internal/vmproto"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const testImageRef = "registry.example/app@sha256:00000000000000000000000000000000000000000000000000000000000000aa"

// fakeSource serves prepared rootfs images from a map.
type fakeSource struct {
	mu     sync.Mutex
	images map[string]Rootfs
}

func (s *fakeSource) Resolve(_ context.Context, ref, _ string) (Rootfs, error) {
	if r, ok := s.Lookup(ref); ok {
		return r, nil
	}
	return Rootfs{}, &Error{Reason: ReasonImagePullFailed}
}

func (s *fakeSource) Lookup(ref string) (Rootfs, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.images[ref]
	return r, ok
}

// fakePids is the process table of leftovers known only by pid: their
// cmdlines, and the signals sent to them. SIGKILL and SIGTERM end a pid
// unless it is listed in ignoreTerm (SIGTERM only).
type fakePids struct {
	mu         sync.Mutex
	cmd        map[int]string
	ignoreTerm map[int]bool
	sigs       []string
	// onSignal, when set, runs on every signal before it is applied.
	onSignal func(pid int, sig os.Signal)
}

func newFakePids() *fakePids {
	return &fakePids{cmd: map[int]string{}, ignoreTerm: map[int]bool{}}
}

func (f *fakePids) set(pid int, cmdline string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cmd[pid] = cmdline
}

func (f *fakePids) cmdline(pid int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.cmd[pid]
	if !ok {
		return "", os.ErrNotExist
	}
	return c, nil
}

func (f *fakePids) signal(pid int, sig os.Signal) error {
	f.mu.Lock()
	on := f.onSignal
	f.mu.Unlock()
	if on != nil {
		on(pid, sig)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sigs = append(f.sigs, fmt.Sprintf("%d:%s", pid, sig))
	if sig == os.Kill || (sig == syscall.SIGTERM && !f.ignoreTerm[pid]) {
		delete(f.cmd, pid)
	}
	return nil
}

func (f *fakePids) signals() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.sigs...)
}

type vmHarness struct {
	dir  string
	b    *Backend
	l    *fakeLauncher
	g    *fakeGuest
	clk  *fakeClock
	src  *fakeSource
	pids *fakePids
	img  Rootfs
}

// newVMHarness builds a Backend on fakes. The dir is under /tmp: the
// fake QMP server listens on a unix socket inside it.
func newVMHarness(t *testing.T) *vmHarness {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "vmb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	g := newFakeGuest()
	h := &vmHarness{
		dir: dir, g: g, l: &fakeLauncher{guest: g, sigs: make(chan string, 256)}, clk: newFakeClock(),
		pids: newFakePids(),
		img: Rootfs{
			Path: filepath.Join(dir, "rootfs", strings.Repeat("a", 64)+".img"), Digest: "sha256:" + strings.Repeat("a", 64),
			Config: ImageConfig{Entrypoint: []string{"/e"}, Cmd: []string{"c"}, User: "1000:1000", WorkingDir: "/srv"},
		},
	}
	h.src = &fakeSource{images: map[string]Rootfs{testImageRef: h.img}}
	h.b, err = New(Options{
		Dir:    dir,
		Host:   func(context.Context) (Tools, string) { return fakeTools(), "" },
		Source: h.src, ScratchMB: 512, RootfsMaxMB: 64, AgentVersion: "0.42.0",
		launcher: h.l, dial: g.dial, clock: h.clk,
		procStat: func(int) (uint64, uint64, error) { return 0, 0, nil },
		cmdline:  h.pids.cmdline, signal: h.pids.signal,
	})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func testSpec(rid string, mounts ...Mount) InstanceSpec {
	return InstanceSpec{
		RuntimeID: rid, Image: testImageRef, SpecHash: "hash-" + rid,
		Env: []string{"A=1"}, MemoryMB: 256, VCPUs: 2, Port: 8080,
		Mounts: mounts, Labels: map[string]string{"op.workload": "1"},
	}
}

// createStart creates and starts one instance.
func (h *vmHarness) createStart(t *testing.T, s InstanceSpec) string {
	t.Helper()
	id, err := h.b.Create(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.b.Start(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (h *vmHarness) inst(t *testing.T, id string) *instance {
	t.Helper()
	h.b.mu.Lock()
	defer h.b.mu.Unlock()
	in := h.b.instances[id]
	if in == nil {
		t.Fatalf("no instance %s", id)
	}
	return in
}

func (h *vmHarness) cidOf(t *testing.T, id string) uint32 {
	t.Helper()
	in := h.inst(t, id)
	h.b.mu.Lock()
	defer h.b.mu.Unlock()
	return in.cid
}

// waitSig waits for the launcher's next signal event ev.
func (h *vmHarness) waitSig(t *testing.T, ev string) {
	t.Helper()
	for {
		select {
		case got := <-h.l.sigs:
			if got == ev {
				return
			}
		case <-time.After(testWait):
			t.Fatalf("signal %s never sent", ev)
		}
	}
}

// noSig fails if any signal is sent within a short real-time window: the
// "not yet" side of a timeout boundary on the fake clock.
func (h *vmHarness) noSig(t *testing.T) {
	t.Helper()
	select {
	case got := <-h.l.sigs:
		t.Fatalf("signal %s sent before its timeout", got)
	case <-time.After(50 * time.Millisecond):
	}
}

func goAsync(f func() error) <-chan error {
	ch := make(chan error, 1)
	go func() { ch <- f() }()
	return ch
}

func waitErr(t *testing.T, ch <-chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(testWait):
		t.Fatal("call never returned")
		return nil
	}
}

func assertNotReturned(t *testing.T, ch <-chan error) {
	t.Helper()
	select {
	case err := <-ch:
		t.Fatalf("returned early: %v", err)
	default:
	}
}

func TestCreateWithoutRootfsIsNotFound(t *testing.T) {
	h := newVMHarness(t)
	s := testSpec("ctr_a")
	s.Image = "registry.example/other@sha256:" + strings.Repeat("b", 64)
	_, err := h.b.Create(context.Background(), s)
	assertReason(t, err, ReasonNotFound)
	if m, _ := filepath.Glob(filepath.Join(h.dir, "run", "*")); len(m) != 0 {
		t.Fatalf("run dirs left: %v", m)
	}
	if cid, err := h.b.cids.Reserve(nil); err != nil || cid != cidBase {
		t.Fatalf("Reserve = %d, %v; a CID stayed held", cid, err)
	}
}

func TestNewNeedsPullerOrSource(t *testing.T) {
	dir := t.TempDir()
	host := func(context.Context) (Tools, string) { return fakeTools(), "" }
	if _, err := New(Options{Dir: dir, Host: host}); err == nil {
		t.Fatal("New without Puller and Source must fail")
	}
	p := ocipull.New(ocipull.Options{Dir: dir})
	b, err := New(Options{Dir: dir, Host: host, Puller: p, RootfsMaxMB: 64})
	if err != nil {
		t.Fatal(err)
	}
	disk, ok := b.src.(*diskSource)
	if !ok {
		t.Fatalf("source = %#v, want the disk source around the OCI source", b.src)
	}
	src := disk.oci
	if src.puller != p || src.cache != b.cache || b.cache.puller != p {
		t.Fatalf("source = %#v, want the OCI source on the Puller and the backend's cache", src)
	}
}

func TestStartRunsHelpersThenQEMU(t *testing.T) {
	h := newVMHarness(t)
	mounts := []Mount{{Source: "/host/vol0", Target: "/data"}, {Source: "/host/ro", Target: "/cfg", ReadOnly: true}}
	id := h.createStart(t, testSpec("ctr_a", mounts...))
	cid := h.cidOf(t, id)
	var paths []string
	for _, p := range h.l.procs {
		paths = append(paths, p.cmd.Path)
	}
	if want := []string{"passt", "virtiofsd", "virtiofsd", "qemu"}; !slices.Equal(paths, want) {
		t.Fatalf("launch order %v, want %v", paths, want)
	}
	passt, vfs, qemu := h.l.procs[0], h.l.procs[1:3], h.l.procs[3]
	if !slices.Equal(passt.cmd.Args, passtArgs(netSocket(h.dir, cid), passtPidfile(h.dir, cid))) {
		t.Errorf("passt args %q", passt.cmd.Args)
	}
	for i, m := range mounts {
		if want := virtiofsdArgs(shareSocket(h.dir, cid, i), m.Source, m.ReadOnly); !slices.Equal(vfs[i].cmd.Args, want) {
			t.Errorf("virtiofsd %d args %q, want %q", i, vfs[i].cmd.Args, want)
		}
	}
	if !slices.Contains(vfs[1].cmd.Args, "--readonly") || slices.Contains(vfs[0].cmd.Args, "--readonly") {
		t.Errorf("--readonly only on the read-only mount: %q / %q", vfs[0].cmd.Args, vfs[1].cmd.Args)
	}
	want := qemuArgs(fakeTools(), MachineSpec{
		MemoryMB: 256, VCPUs: 2, Mode: "run",
		Disks:  []Disk{{Path: h.img.Path, ReadOnly: true}},
		Shares: []Share{{Tag: "m0", Socket: shareSocket(h.dir, cid, 0)}, {Tag: "m1", Socket: shareSocket(h.dir, cid, 1)}},
		CID:    cid, NetSocket: netSocket(h.dir, cid), QMPSocket: qmpSocket(h.dir, cid),
	})
	if !slices.Equal(qemu.cmd.Args, want) {
		t.Errorf("qemu args\n got %q\nwant %q", qemu.cmd.Args, want)
	}
	// The shared per-digest rootfs is attached read-only: the guest's
	// devtmpfs exposes /dev/vda to a root workload.
	if !slices.Contains(qemu.cmd.Args, "file="+h.img.Path+",format=raw,if=none,id=d0,readonly=on") {
		t.Errorf("rootfs drive not readonly=on: %q", qemu.cmd.Args)
	}
	// No process writes into a pipe the agent reads: they outlive an agent
	// crash. Helpers get /dev/null, qemu's stderr is a file in the run dir.
	for _, p := range h.l.procs[:3] {
		if p.cmd.Stdout != nil || p.cmd.Stderr != nil {
			t.Errorf("%s has stdout/stderr writers", p.cmd.Path)
		}
	}
	f, ok := qemu.cmd.Stderr.(*os.File)
	if !ok || filepath.Dir(f.Name()) != runDir(h.dir, id) || qemu.cmd.Stdout != nil {
		t.Errorf("qemu stdout %v stderr %v, want nil and a file in the run dir", qemu.cmd.Stdout, qemu.cmd.Stderr)
	}
	if info, err := h.b.Inspect(context.Background(), id); err != nil || !info.Running || info.State != "running" {
		t.Fatalf("Inspect = %+v, %v", info, err)
	}
}

func TestStartSendsStartConfig(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		argv []string
	}{
		{"image cmd", nil, []string{"/e", "c"}},
		{"spec args", []string{"x"}, []string{"/e", "x"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newVMHarness(t)
			s := testSpec("ctr_a", Mount{Source: "/host/v", Target: "/data"}, Mount{Source: "/host/r", Target: "/r", ReadOnly: true})
			s.Args, s.Stdio = tc.args, true
			h.createStart(t, s)
			got := h.g.waitStart(t).cfg
			want := vmproto.StartConfig{
				Argv: tc.argv, Env: []string{"A=1"}, WorkingDir: "/srv", User: "1000:1000",
				Port: 8080, Stdio: true, ScratchMB: 512,
				Mounts: []vmproto.GuestMount{{Tag: "m0", Target: "/data"}, {Tag: "m1", Target: "/r", ReadOnly: true}},
				Net:    vmproto.NetConfig{Address: "10.0.2.15", Prefix: 24, Gateway: "10.0.2.2", DNS: "10.0.2.3"},
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("start config\n got %+v\nwant %+v", got, want)
			}
		})
	}
}

func TestStartRetriesCIDInUse(t *testing.T) {
	h := newVMHarness(t)
	var calls int
	h.l.onQEMU = func(p *fakeProc) bool {
		calls++
		if calls > 1 {
			return true
		}
		_, _ = io.WriteString(p.cmd.Stderr, "qemu-system-x86_64: -device vhost-vsock-pci,guest-cid=100000: vhost-vsock: unable to set guest cid: Address already in use\n")
		p.exit(1)
		return false
	}
	id, err := h.b.Create(context.Background(), testSpec("ctr_a", Mount{Source: "/host/v", Target: "/data"}))
	if err != nil {
		t.Fatal(err)
	}
	first := h.cidOf(t, id)
	if err := h.b.Start(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	qemus := h.l.started("qemu")
	if len(qemus) != 2 {
		t.Fatalf("%d qemus, want 2", len(qemus))
	}
	second := qemuCID(qemus[1].cmd.Args)
	if qemuCID(qemus[0].cmd.Args) != first || second == first || h.cidOf(t, id) != second {
		t.Fatalf("CIDs: first %d, second %d, instance %d", first, second, h.cidOf(t, id))
	}
	st, err := readState(runDir(h.dir, id))
	if err != nil || st.CID != second || st.PIDs.QEMU != qemus[1].pid {
		t.Fatalf("state %+v, %v; want CID %d", st, err, second)
	}
	if !h.b.cids.taboo[first] {
		t.Fatalf("CID %d is not taboo", first)
	}
	assertKilled(t, h.l.started("passt")[0], h.l.started("virtiofsd")[0])
	if exists(sockDir(h.dir, first)) {
		t.Error("the first attempt's sock dir is left")
	}
}

func TestStartHelloVersionMismatch(t *testing.T) {
	h := newVMHarness(t)
	h.g.helloProto = vmproto.Version + 1
	id, err := h.b.Create(context.Background(), testSpec("ctr_a", Mount{Source: "/host/v", Target: "/data"}))
	if err != nil {
		t.Fatal(err)
	}
	err = h.b.Start(context.Background(), id)
	assertReason(t, err, ReasonGuestMismatch)
	assertKilled(t, h.l.procs...)
	if n := len(h.l.started("qemu")); n != 1 {
		t.Fatalf("%d qemus, want 1 (no retry)", n)
	}
	if info, err := h.b.Inspect(context.Background(), id); err != nil || info.Running || info.State != "exited" {
		t.Fatalf("Inspect = %+v, %v", info, err)
	}
}

func TestStartQEMUExitsEarly(t *testing.T) {
	h := newVMHarness(t)
	h.l.onQEMU = func(p *fakeProc) bool {
		_, _ = io.WriteString(p.cmd.Stderr, "qemu-system-x86_64: Could not access KVM kernel module\n")
		p.exit(1)
		return false
	}
	id, err := h.b.Create(context.Background(), testSpec("ctr_a"))
	if err != nil {
		t.Fatal(err)
	}
	err = h.b.Start(context.Background(), id)
	assertReason(t, err, ReasonExited)
	if n := len(h.l.started("qemu")); n != 1 {
		t.Fatalf("%d qemus, want 1 (no retry)", n)
	}
	assertKilled(t, h.l.started("passt")...)
	info, err := h.b.Inspect(context.Background(), id)
	if err != nil || info.Running || info.ExitCode != 1 || info.State != "exited" {
		t.Fatalf("Inspect = %+v, %v; want exited with qemu's code 1", info, err)
	}
}

func TestStartHelloTimeout(t *testing.T) {
	h := newVMHarness(t)
	launched := make(chan struct{})
	h.l.onQEMU = func(*fakeProc) bool { close(launched); return false } // never boots, never exits
	id, err := h.b.Create(context.Background(), testSpec("ctr_a"))
	if err != nil {
		t.Fatal(err)
	}
	ch := goAsync(func() error { return h.b.Start(context.Background(), id) })
	select {
	case <-launched:
	case <-time.After(testWait):
		t.Fatal("qemu never launched")
	}
	h.clk.Advance(startTimeout - time.Millisecond)
	assertNotReturned(t, ch)
	h.clk.Advance(time.Millisecond)
	assertReason(t, waitErr(t, ch), ReasonStartTimeout)
	assertKilled(t, h.l.procs...)
}

func TestStopOrderTermGraceQuitKill(t *testing.T) {
	h := newVMHarness(t)
	h.l.qmp = newFakeQMP(true)
	h.l.helpersIgnoreTerm = true
	h.g.onStop = func(*guestSession, *vmproto.Stop) {} // the workload ignores SIGTERM
	id := h.createStart(t, testSpec("ctr_a", Mount{Source: "/host/v", Target: "/data"}))
	qemu, passt, vfs := h.l.started("qemu")[0], h.l.started("passt")[0], h.l.started("virtiofsd")[0]

	ch := goAsync(func() error { return h.b.Stop(context.Background(), id, 10*time.Second) })
	if ev := h.g.waitStop(t); ev.graceMS != 10000 {
		t.Fatalf("stop grace %d ms, want 10000", ev.graceMS)
	}
	h.clk.Advance(10*time.Second + stopReplySlack - time.Millisecond)
	select {
	case c := <-h.l.qmp.cmds:
		t.Fatalf("QMP %s before the grace and reply slack ran out", c)
	default:
	}
	h.clk.Advance(time.Millisecond)
	h.l.qmp.waitCmd(t, "quit")
	// quitTimeout pinned: 1 ms short of it qemu is not killed, at it it is.
	h.clk.Advance(quitTimeout - time.Millisecond)
	h.noSig(t)
	if qemu.killed() {
		t.Fatal("qemu SIGKILLed before quitTimeout")
	}
	h.clk.Advance(time.Millisecond)
	h.waitSig(t, "qemu:killed")
	h.waitSig(t, "passt:terminated")
	h.waitSig(t, "virtiofsd:terminated")
	// helperStopTimeout pinned the same way.
	h.clk.Advance(helperStopTimeout - time.Millisecond)
	h.noSig(t)
	if passt.killed() || vfs.killed() {
		t.Fatal("helpers SIGKILLed before helperStopTimeout")
	}
	assertNotReturned(t, ch)
	h.clk.Advance(time.Millisecond)
	if err := waitErr(t, ch); err != nil {
		t.Fatal(err)
	}
	want := []string{"qemu:killed", "passt:terminated", "virtiofsd:terminated", "passt:killed", "virtiofsd:killed"}
	if got := h.l.signalEvents(); !slices.Equal(got, want) {
		t.Fatalf("signals %v, want %v", got, want)
	}
	if info, err := h.b.Inspect(context.Background(), id); err != nil || info.Running || info.State != "exited" {
		t.Fatalf("Inspect = %+v, %v", info, err)
	}
}

func TestStopGracefulGuestExit(t *testing.T) {
	h := newVMHarness(t)
	h.l.qmp = newFakeQMP(false)
	id := h.createStart(t, testSpec("ctr_a", Mount{Source: "/host/v", Target: "/data"}))
	if err := h.b.Stop(context.Background(), id, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	h.l.qmp.waitCmd(t, "quit")
	want := []string{"passt:terminated", "virtiofsd:terminated"}
	if got := h.l.signalEvents(); !slices.Equal(got, want) {
		t.Fatalf("signals %v, want %v (qemu quit by QMP, never killed)", got, want)
	}
	info, err := h.b.Inspect(context.Background(), id)
	if err != nil || info.Running || info.ExitCode != 0 || !info.FinishedAt.Equal(h.clk.Now()) {
		t.Fatalf("Inspect = %+v, %v", info, err)
	}
}

func TestMaxStopDuration(t *testing.T) {
	if got := MaxStopDuration(10 * time.Second); got != 19*time.Second {
		t.Fatalf("MaxStopDuration(10 s) = %v, want 19 s", got)
	}
}

func TestCrashReportedByInspect(t *testing.T) {
	h := newVMHarness(t)
	id := h.createStart(t, testSpec("ctr_a"))
	run := h.inst(t, id).run
	h.g.session(h.cidOf(t, id)).send(vmproto.Msg{Type: "exited", Exited: &vmproto.Exited{Code: 3}})
	select {
	case <-run.exitCh:
	case <-time.After(testWait):
		t.Fatal("the guest's exited was never recorded")
	}
	info, err := h.b.Inspect(context.Background(), id)
	if err != nil || info.Running || info.ExitCode != 3 || info.State != "exited" {
		t.Fatalf("Inspect = %+v, %v; want exited with code 3", info, err)
	}
}

func TestQEMUDeathIsCrash(t *testing.T) {
	h := newVMHarness(t)
	id := h.createStart(t, testSpec("ctr_a"))
	h.l.started("qemu")[0].exit(0)
	select {
	case <-h.inst(t, id).run.qemu.done: // the backend has seen the exit
	case <-time.After(testWait):
		t.Fatal("qemu's exit never observed")
	}
	info, err := h.b.Inspect(context.Background(), id)
	if err != nil || info.Running || info.State != "exited" || info.ExitCode != -1 {
		t.Fatalf("Inspect = %+v, %v; want a crash with an unknown code", info, err)
	}
}

func TestRemoveFreesCIDAndDirs(t *testing.T) {
	h := newVMHarness(t)
	id := h.createStart(t, testSpec("ctr_a", Mount{Source: "/host/v", Target: "/data"}))
	cid := h.cidOf(t, id)
	if err := h.b.Remove(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	assertKilled(t, h.l.procs...)
	if exists(runDir(h.dir, id)) || exists(sockDir(h.dir, cid)) {
		t.Fatal("run or sock dir left")
	}
	if got, err := h.b.cids.Reserve(func() map[uint32]bool { return nil }); err != nil || got != cid {
		t.Fatalf("Reserve = %d, %v; want the freed CID %d", got, err, cid)
	}
	_, err := h.b.Inspect(context.Background(), id)
	assertReason(t, err, ReasonNotFound)
	assertReason(t, h.b.Remove(context.Background(), id), ReasonNotFound)
}

func TestInstanceStateWrittenForReattach(t *testing.T) {
	h := newVMHarness(t)
	id := h.createStart(t, testSpec("ctr_a", Mount{Source: "/host/v", Target: "/data"}, Mount{Source: "/host/w", Target: "/w"}))
	cid := h.cidOf(t, id)
	st, err := readState(runDir(h.dir, id))
	if err != nil {
		t.Fatal(err)
	}
	vfs := h.l.started("virtiofsd")
	want := InstanceState{
		Format: stateFormat, Kind: KindInstance, RuntimeID: "ctr_a", SpecHash: "hash-ctr_a", CID: cid,
		PIDs: PIDs{
			QEMU: h.l.started("qemu")[0].pid, Virtiofsd: []int{vfs[0].pid, vfs[1].pid},
			Passt: h.l.started("passt")[0].pid,
		},
		QMPSocket: qmpSocket(h.dir, cid), Proto: vmproto.Version, Shares: []string{"/host/v", "/host/w"},
		StartedAt: h.clk.Now(), AgentVersion: "0.42.0",
	}
	if !reflect.DeepEqual(st, want) {
		t.Fatalf("state\n got %+v\nwant %+v", st, want)
	}
	infos, err := h.b.List(context.Background())
	if err != nil || len(infos) != 1 || infos[0].ID != id || !infos[0].Running || infos[0].Labels["op.workload"] != "1" {
		t.Fatalf("List = %+v, %v", infos, err)
	}
	info, _ := h.b.Inspect(context.Background(), id)
	if info.User != "1000:1000" || info.ImageDigest != h.img.Digest || info.Port != 8080 || !info.StartedAt.Equal(h.clk.Now()) {
		t.Fatalf("Inspect = %+v", info)
	}
}

func TestInspectCreatedCarriesImageUser(t *testing.T) {
	h := newVMHarness(t)
	id, err := h.b.Create(context.Background(), testSpec("ctr_a"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(id, "vm-") || len(id) != 3+16 {
		t.Fatalf("id %q, want vm-<16 hex>", id)
	}
	info, err := h.b.Inspect(context.Background(), id)
	if err != nil || info.State != "created" || info.Running || info.User != "1000:1000" {
		t.Fatalf("Inspect = %+v, %v", info, err)
	}
	st, err := readState(runDir(h.dir, id))
	if err != nil || st.Kind != KindInstance || st.CID != h.cidOf(t, id) {
		t.Fatalf("state %+v, %v", st, err)
	}
}

func TestCloseAllStopsInParallelWithinBound(t *testing.T) {
	h := newVMHarness(t)
	h.l.qmp = newFakeQMP(false)
	h.g.onStop = func(s *guestSession, _ *vmproto.Stop) {
		h.clk.AfterFunc(2*time.Second, func() {
			s.send(vmproto.Msg{Type: "exited", Exited: &vmproto.Exited{Code: 0}})
		})
	}
	for _, rid := range []string{"ctr_a", "ctr_b", "ctr_c"} {
		h.createStart(t, testSpec(rid, Mount{Source: "/host/" + rid, Target: "/data"}))
	}
	done := make(chan struct{})
	go func() {
		h.b.CloseAll(context.Background())
		close(done)
	}()
	for range 3 {
		h.g.waitStop(t)
	}
	select {
	case <-done:
		t.Fatal("CloseAll returned before the guests exited")
	default:
	}
	h.clk.Advance(2 * time.Second)
	select {
	case <-done:
	case <-time.After(testWait):
		t.Fatal("CloseAll did not return after one Advance(2 s)")
	}
	for _, p := range h.l.started("qemu") {
		if !p.exited() || p.killed() {
			t.Errorf("qemu %d: exited %v killed %v, want quit by QMP", p.pid, p.exited(), p.killed())
		}
	}
	for _, p := range h.l.procs {
		if !p.exited() {
			t.Errorf("%s %d still running", p.cmd.Path, p.pid)
		}
	}
}

func TestCloseAllKillsLeftoversOnCtxExpiry(t *testing.T) {
	h := newVMHarness(t)
	h.l.qmp = newFakeQMP(true)
	h.l.helpersIgnoreTerm = true
	h.g.onStop = func(*guestSession, *vmproto.Stop) {}
	h.createStart(t, testSpec("ctr_a", Mount{Source: "/host/v", Target: "/data"}))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		h.b.CloseAll(ctx)
		close(done)
	}()
	h.g.waitStop(t)
	cancel()
	select {
	case <-done:
	case <-time.After(testWait):
		t.Fatal("CloseAll did not return after its ctx expired")
	}
	assertKilled(t, h.l.procs...)
}

// A Stop that never gets the instance (another operation holds it) gives up
// on CloseAll's ctx; CloseAll then SIGKILLs what is still alive itself.
func TestCloseAllKillsInstancesItCouldNotStop(t *testing.T) {
	h := newVMHarness(t)
	id := h.createStart(t, testSpec("ctr_a", Mount{Source: "/host/v", Target: "/data"}))
	in := h.inst(t, id)
	if err := in.lock(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer in.unlock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		h.b.CloseAll(ctx)
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("CloseAll returned while its Stop waited for the instance")
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	select {
	case <-done:
	case <-time.After(testWait):
		t.Fatal("CloseAll did not return after its ctx expired")
	}
	for _, p := range h.l.procs {
		if !p.killed() {
			t.Errorf("%s (pid %d) not SIGKILLed", p.cmd.Path, p.pid)
		}
	}
}

func TestAgentStopActionIsStop(t *testing.T) {
	if agentStopAction(&instance{}) != actionStop {
		t.Fatal("agent stop must stop every instance in this step")
	}
}

func TestVCPUsAndArgv(t *testing.T) {
	for n, want := range map[int64]int{0: 1, -5: 1, 5e8: 1, 1e9: 1, 1.5e9: 2, 2e9: 2, 2e9 + 1: 3} {
		if got := VCPUs(n); got != want {
			t.Errorf("VCPUs(%d) = %d, want %d", n, got, want)
		}
	}
	cfg := ImageConfig{Entrypoint: []string{"/e"}, Cmd: []string{"c"}}
	if got := argv(cfg, nil); !slices.Equal(got, []string{"/e", "c"}) {
		t.Errorf("argv(nil) = %q", got)
	}
	if got := argv(cfg, []string{"x"}); !slices.Equal(got, []string{"/e", "x"}) {
		t.Errorf("argv(x) = %q", got)
	}
	if got := argv(ImageConfig{Cmd: []string{"c"}}, nil); !slices.Equal(got, []string{"c"}) {
		t.Errorf("argv(no entrypoint) = %q", got)
	}
}

func TestStartUnknownIsNotFound(t *testing.T) {
	h := newVMHarness(t)
	ctx := context.Background()
	assertReason(t, h.b.Start(ctx, "vm-0000000000000000"), ReasonNotFound)
	assertReason(t, h.b.Stop(ctx, "vm-0000000000000000", time.Second), ReasonNotFound)
	assertReason(t, h.b.Kill(ctx, "vm-0000000000000000"), ReasonNotFound)
	if err := h.b.Prepare(ctx, testImageRef, ""); err != nil {
		t.Fatalf("Prepare = %v", err)
	}
	var e *Error
	if err := h.b.Prepare(ctx, "registry.example/x@sha256:"+strings.Repeat("c", 64), ""); !errors.As(err, &e) {
		t.Fatalf("Prepare of a missing image = %v, want an *Error", err)
	}
	if r := h.b.Usable(); r != "" {
		t.Fatalf("Usable = %q", r)
	}
}
