// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build kvm_e2e && linux

package vm_test

// The KVM end-to-end suite: real qemu, virtiofsd and passt, the real guest
// bundle, an image from an in-process registry (e2eimage_test.go). Run it
// with `make test-vm-e2e` on a KVM host after `make guest-bundle`: the
// target passes the bundle dir in OP_VM_E2E_BUNDLE and compiles the
// bundle's hashes into the test binary, as the agent build does. Without
// /dev/kvm or OP_VM_E2E_BUNDLE every test skips; with both, an unusable
// host or bundle fails the test with its reason. CI only compiles it.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/agent"
	"op-ai-server-agent/internal/ocipull"
	"op-ai-server-agent/internal/vmguest"
	"op-ai-server-agent/internal/wlrt/vm"
	"op-ai-server-agent/internal/workload"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

const (
	bundleEnv = "OP_VM_E2E_BUNDLE"
	// The owner process of TestKVMLeftoverSweepAfterKill: its vm dir and
	// image.
	ownerDirEnv   = "OP_VM_E2E_OWNER_DIR"
	ownerImageEnv = "OP_VM_E2E_OWNER_IMAGE"
	ownerReady    = "OP-VM-E2E-OWNER-READY"

	httpPort   = 8080
	instanceMB = 256
	// stopGrace is the agent's own stop grace (wlrt's stopGrace).
	stopGrace = 10 * time.Second
	// closeTimeout is wlrt's vmCloseTimeout: MaxStopDuration(stopGrace) + 5 s.
	closeTimeout = 24 * time.Second
)

var httpCmd = []string{"http", strconv.Itoa(httpPort)}

// requireKVM skips the test without /dev/kvm or OP_VM_E2E_BUNDLE and
// returns the bundle dir.
func requireKVM(t *testing.T) string {
	t.Helper()
	if _, err := os.Stat("/dev/kvm"); err != nil {
		t.Skip("no /dev/kvm: the kvm_e2e suite needs a KVM host")
	}
	bundle := os.Getenv(bundleEnv)
	if bundle == "" {
		t.Skip(bundleEnv + " is not set (make test-vm-e2e sets it)")
	}
	return bundle
}

// hostTools resolves the host's VM tools as the agent does: the workload
// probe for qemu, virtiofsd and passt, the guest checker (with the hashes
// compiled into this test binary) for kernel and initramfs. Any reason
// fails the test.
func hostTools(t *testing.T, bundle string) func(context.Context) (vm.Tools, string) {
	t.Helper()
	checker := vmguest.NewChecker(bundle, agent.Version, runtime.GOARCH)
	g, reason := checker.Check()
	if reason != "" {
		t.Fatalf("guest bundle %s: %s (built for agent %s and this GOARCH, hashes compiled in by make test-vm-e2e?)", bundle, reason, agent.Version)
	}
	prober := workload.New(workload.Options{
		AllowQEMU: true, GOOS: "linux", GOARCH: runtime.GOARCH,
		GuestCheck: func(context.Context) string { _, r := checker.Check(); return r },
	})
	h, reason := prober.VMHost(context.Background())
	if reason != "" {
		t.Fatalf("the vm kind is unusable on this host: %s", reason)
	}
	tools := vm.Tools{
		QEMU: h.QEMU, Virtiofsd: h.Virtiofsd, Passt: h.Passt, Machine: h.Machine, Arch: h.Arch,
		Kernel: g.Kernel, Initramfs: g.Initramfs,
	}
	return func(context.Context) (vm.Tools, string) { return tools, "" }
}

func newBackend(t *testing.T, dir string, host func(context.Context) (vm.Tools, string)) *vm.Backend {
	t.Helper()
	b, err := vm.New(vm.Options{
		Dir: dir, Host: host, Puller: ocipull.New(ocipull.Options{Dir: dir}),
		ScratchMB: 64, RootfsMaxMB: 1024, AgentVersion: agent.Version,
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// e2e is one test's VM setup: a vm dir below /tmp (short socket paths), a
// backend on it, a registry and the probe binary.
type e2e struct {
	t     *testing.T
	dir   string
	host  func(context.Context) (vm.Tools, string)
	b     *vm.Backend
	reg   *testRegistry
	probe []byte
}

// newE2E sets up a test. Its cleanup logs qemu's stderr and serial console
// when the test failed, closes every VM, kills what is left under the vm
// dir and removes it.
func newE2E(t *testing.T) *e2e {
	t.Helper()
	bundle := requireKVM(t)
	host := hostTools(t, bundle)
	dir, err := os.MkdirTemp("", "vme2e-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { removeVMDir(t, dir) })
	e := &e2e{t: t, dir: dir, host: host, b: newBackend(t, dir, host), reg: newTestRegistry(t), probe: buildProbe(t)}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
		defer cancel()
		e.b.CloseAll(ctx)
		killVMProcs(dir)
	})
	t.Cleanup(func() {
		if t.Failed() {
			e.diagnostics()
		}
	})
	return e
}

// removeVMDir removes dir, making read-only entries (the rootfs cache)
// writable first when a plain removal fails.
func removeVMDir(t *testing.T, dir string) {
	if os.RemoveAll(dir) == nil {
		return
	}
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
	if err := os.RemoveAll(dir); err != nil {
		t.Logf("removing %s: %v", dir, err)
	}
}

// diagnostics logs, per VM state dir, qemu's stderr and the serial console
// ring (QMP ringbuf-read, while qemu runs).
func (e *e2e) diagnostics() {
	runs, _ := filepath.Glob(filepath.Join(e.dir, "run", "*"))
	for _, rd := range runs {
		if b, err := os.ReadFile(filepath.Join(rd, "qemu.stderr")); err == nil && len(b) > 0 {
			e.t.Logf("%s qemu stderr:\n%s", filepath.Base(rd), b)
		}
		st, err := readState(rd)
		if err != nil || st.QMPSocket == "" {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		console, err := serialConsole(ctx, st.QMPSocket)
		cancel()
		if err == nil {
			e.t.Logf("%s serial console:\n%s", filepath.Base(rd), console)
		}
	}
}

func readState(rd string) (vm.InstanceState, error) {
	var st vm.InstanceState
	b, err := os.ReadFile(filepath.Join(rd, "instance.json"))
	if err == nil {
		err = json.Unmarshal(b, &st)
	}
	return st, err
}

// serialConsole reads the VM's serial console ring (chardev ser0).
func serialConsole(ctx context.Context, qmpPath string) (string, error) {
	q, err := vm.DialQMP(ctx, qmpPath)
	if err != nil {
		return "", err
	}
	defer func() { _ = q.Close() }()
	raw, err := q.Execute(ctx, "ringbuf-read", map[string]any{"device": "ser0", "size": 64 << 10, "format": "utf8"})
	if err != nil {
		return "", err
	}
	var s string
	err = json.Unmarshal(raw, &s)
	return s, err
}

// vmProc is a live process whose cmdline names the vm dir (every qemu,
// virtiofsd and passt of it does, through its socket paths).
type vmProc struct {
	pid  int
	name string // base name of argv[0]
}

func vmProcs(dir string) []vmProc {
	entries, _ := os.ReadDir("/proc")
	var out []vmProc
	for _, en := range entries {
		pid, err := strconv.Atoi(en.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		b, err := os.ReadFile(filepath.Join("/proc", en.Name(), "cmdline"))
		if err != nil || !strings.Contains(string(b), dir+string(filepath.Separator)) {
			continue
		}
		argv0, _, _ := strings.Cut(string(b), "\x00")
		out = append(out, vmProc{pid: pid, name: filepath.Base(argv0)})
	}
	return out
}

func killVMProcs(dir string) {
	for _, p := range vmProcs(dir) {
		_ = syscall.Kill(p.pid, syscall.SIGKILL)
	}
}

// requireVMProcs fails unless a qemu, a passt and (want virtiofsd) a
// virtiofsd of dir are alive.
func requireVMProcs(t *testing.T, dir string, virtiofsd bool) {
	t.Helper()
	procs := vmProcs(dir)
	for _, want := range []string{"qemu", "passt", "virtiofsd"} {
		if want == "virtiofsd" && !virtiofsd {
			continue
		}
		found := false
		for _, p := range procs {
			found = found || strings.Contains(p.name, want)
		}
		if !found {
			t.Fatalf("no %s process of the vm dir is alive: %v", want, procs)
		}
	}
}

// requireNoVMProcs fails while a process of dir is alive after a short
// settle (a process the stop just killed may still be in /proc).
func requireNoVMProcs(t *testing.T, dir string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		procs := vmProcs(dir)
		if len(procs) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("processes of the vm dir are still alive: %v", procs)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// requireEmptyDir fails unless dir is absent or empty.
func requireEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if len(entries) > 0 {
		var names []string
		for _, en := range entries {
			names = append(names, en.Name())
		}
		t.Fatalf("%s is not empty: %v", dir, names)
	}
}

// image pushes a one-layer image (the probe, a minimal /etc and extra)
// running cmd.
func (e *e2e) image(repo string, cmd []string, extra ...layerFile) string {
	return e.reg.push(e.t, repo, cmd, baseLayer(e.t, e.probe, extra...))
}

// prepare pulls ref and prepares its rootfs in a preparation VM.
func (e *e2e) prepare(ref string) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), vm.PrepTimeout+time.Minute)
	defer cancel()
	if err := e.b.Prepare(ctx, ref, ""); err != nil {
		e.t.Fatalf("Prepare: %v", err)
	}
}

// start creates and boots an instance of s (MemoryMB and VCPUs default to
// instanceMB and 1).
func (e *e2e) start(s vm.InstanceSpec) string {
	e.t.Helper()
	if s.MemoryMB == 0 {
		s.MemoryMB = instanceMB
	}
	if s.VCPUs == 0 {
		s.VCPUs = 1
	}
	if s.SpecHash == "" {
		s.SpecHash = "e2e"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	id, err := e.b.Create(ctx, s)
	if err != nil {
		e.t.Fatalf("Create: %v", err)
	}
	if err := e.b.Start(ctx, id); err != nil {
		e.t.Fatalf("Start: %v", err)
	}
	return id
}

// startHTTP prepares an image of the probe's HTTP server (extra in its
// layer), boots an instance with mounts and waits until it answers.
func (e *e2e) startHTTP(rid string, mounts []vm.Mount, extra ...layerFile) string {
	e.t.Helper()
	ref := e.image("e2e/http", httpCmd, extra...)
	e.prepare(ref)
	id := e.start(vm.InstanceSpec{RuntimeID: rid, Image: ref, Port: httpPort, Mounts: mounts})
	e.waitReady(id)
	return id
}

// client is an HTTP client to port httpPort in instance id's guest, over
// Dial (the vsock data connection), as the workload router reaches it.
func (e *e2e) client(id string, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return e.b.Dial(ctx, fmt.Sprintf("%s.vsock:%d", id, httpPort))
			},
		},
	}
}

func (e *e2e) get(id, path string, timeout time.Duration) (int, string, error) {
	resp, err := e.client(id, timeout).Get("http://guest" + path)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(b)), err
}

// waitReady waits up to 30 s for GET / to answer 200 "ok" through Dial.
func (e *e2e) waitReady(id string) {
	e.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		code, body, err := e.get(id, "/", 5*time.Second)
		if err == nil && code == http.StatusOK && body == "ok" {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("instance not ready: GET / = %d %q, %v", code, body, err)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// probeHolds runs probe args in instance id's guest (over HTTP) and
// returns whether it holds and its message.
func (e *e2e) probeHolds(id string, args ...string) (bool, string) {
	e.t.Helper()
	q := url.Values{"a": args}
	code, body, err := e.get(id, "/probe?"+q.Encode(), 30*time.Second)
	if err != nil {
		e.t.Fatalf("probe %v: %v", args, err)
	}
	return code == http.StatusOK, body
}

func (e *e2e) requireProbe(id string, args ...string) {
	e.t.Helper()
	if ok, msg := e.probeHolds(id, args...); !ok {
		e.t.Fatalf("in-guest probe %v failed: %s", args, msg)
	}
}

func (e *e2e) requireProbeFails(id string, args ...string) {
	e.t.Helper()
	if ok, msg := e.probeHolds(id, args...); ok {
		e.t.Fatalf("in-guest probe %v held but must fail: %s", args, msg)
	}
}

// TestKVMHTTPWorkloadEndToEnd: pull → prepare → start → readiness via Dial
// → GET 200 → Stats → graceful Stop within 12 s. That the instance starts
// at all also pins that qemu takes the pinned argv: -nodefaults
// -nographic with the serial console on a ringbuf chardev (read here over
// QMP).
func TestKVMHTTPWorkloadEndToEnd(t *testing.T) {
	e := newE2E(t)
	id := e.startHTTP("e2e-http", nil)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	info, err := e.b.Inspect(ctx, id)
	if err != nil || !info.Running || info.State != "running" {
		t.Fatalf("Inspect = %+v, %v; want running", info, err)
	}
	st, err := readState(filepath.Join(e.dir, "run", id))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := serialConsole(ctx, st.QMPSocket); err != nil {
		t.Fatalf("serial console ring: %v", err)
	}

	// The rootfs drive is read-only inside the guest (the block device's ro
	// flag, and a write to it fails). Run as an exec, which covers Exec too.
	if _, code, err := e.b.Exec(ctx, id, []string{"/e2e", "probe", "rootro"}); err != nil || code != 0 {
		_, msg := e.probeHolds(id, "rootro")
		t.Fatalf("rootro exec = %d, %v: %s", code, err, msg)
	}

	stats, err := e.b.Stats(ctx, id)
	if err != nil || stats.CPUNanos == 0 || stats.MemoryBytes == 0 {
		t.Fatalf("Stats = %+v, %v; want CPU time and memory", stats, err)
	}

	began := time.Now()
	if err := e.b.Stop(ctx, id, stopGrace); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if took := time.Since(began); took > 12*time.Second {
		t.Fatalf("Stop took %v, want a graceful stop within 12 s", took)
	}
	info, err = e.b.Inspect(ctx, id)
	if err != nil || info.Running || info.ExitCode != 0 {
		t.Fatalf("Inspect after Stop = %+v, %v; want exited with code 0 (the workload's own SIGTERM exit)", info, err)
	}
	requireNoVMProcs(t, e.dir)
}

// echo attaches to stdio instance id, sends line and returns the nonce of
// the "echo <nonce> <line>" answer; the attachment is closed again.
func (e *e2e) echo(id, line string) string {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	stdin, stdout, closeFn, err := e.b.Attach(ctx, id)
	if err != nil {
		e.t.Fatalf("Attach: %v", err)
	}
	defer func() { _ = closeFn() }()
	stop := context.AfterFunc(ctx, func() { _ = closeFn() })
	defer stop()
	if _, err := io.WriteString(stdin, line+"\n"); err != nil {
		e.t.Fatalf("stdin: %v", err)
	}
	got, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		e.t.Fatalf("stdout: %q, %v", got, err)
	}
	f := strings.Fields(got)
	if len(f) != 3 || f[0] != "echo" || f[2] != line {
		e.t.Fatalf("stdout = %q, want \"echo <nonce> %s\"", got, line)
	}
	return f[1]
}

// TestKVMStdioWorkload: Attach and an echo round trip, Restart, and a round
// trip with the restarted process.
func TestKVMStdioWorkload(t *testing.T) {
	e := newE2E(t)
	ref := e.image("e2e/stdio", []string{"stdio"})
	e.prepare(ref)
	id := e.start(vm.InstanceSpec{RuntimeID: "e2e-stdio", Image: ref, Stdio: true})

	first := e.echo(id, "ping-1")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := e.b.Restart(ctx, id, stopGrace); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	if info, err := e.b.Inspect(ctx, id); err != nil || !info.Running {
		t.Fatalf("Inspect after Restart = %+v, %v; want running", info, err)
	}
	if second := e.echo(id, "ping-2"); second == first {
		t.Fatalf("the same process answered after Restart (nonce %s)", first)
	}
}

// TestKVMGuestCannotReachHostLoopback: neither a host listener on every
// address nor one bound to 127.0.0.1 only is reached through the gateway
// address (passt --no-map-gw: with it the gateway mapping, the only passt
// path to the host's loopback, is off). The positive control, a dial to the
// workload's own port on the guest's 127.0.0.1, must hold, so a failing dial
// means a refused path and not a broken probe. An outbound public address is
// reachable when the host itself reaches it.
func TestKVMGuestCannotReachHostLoopback(t *testing.T) {
	e := newE2E(t)
	var accepted atomic.Int32
	listen := func(addr string) string {
		ln, err := net.Listen("tcp4", addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				accepted.Add(1)
				_ = c.Close()
			}
		}()
		return strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	}
	anyPort := listen("0.0.0.0:0")
	loopbackPort := listen("127.0.0.1:0")

	id := e.startHTTP("e2e-net", nil)
	e.requireProbe(id, "dial", "127.0.0.1:"+strconv.Itoa(httpPort))
	e.requireProbeFails(id, "dial", "10.0.2.2:"+anyPort)
	e.requireProbeFails(id, "dial", "10.0.2.2:"+loopbackPort)
	if n := accepted.Load(); n != 0 {
		t.Fatalf("the host listeners accepted %d connections from the guest", n)
	}

	const public = "1.1.1.1:443"
	c, err := net.DialTimeout("tcp4", public, 5*time.Second)
	if err != nil {
		t.Logf("the host does not reach %s (%v): outbound check skipped", public, err)
		return
	}
	_ = c.Close()
	e.requireProbe(id, "dial", public)
}

// TestKVMDNSViaHostStubResolver: on a host whose resolv.conf names the
// systemd-resolved stub (127.0.0.53), the guest resolves a name through
// passt's DNS forward (10.0.2.3).
func TestKVMDNSViaHostStubResolver(t *testing.T) {
	requireKVM(t)
	rc, err := os.ReadFile("/etc/resolv.conf")
	if err != nil {
		t.Skipf("no /etc/resolv.conf: %v", err)
	}
	stub := false
	for line := range strings.SplitSeq(string(rc), "\n") {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == "nameserver" && f[1] == "127.0.0.53" {
			stub = true
		}
	}
	if !stub {
		t.Skip("the host's resolv.conf does not name 127.0.0.53")
	}
	const name = "example.com"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := net.DefaultResolver.LookupHost(ctx, name); err != nil {
		t.Skipf("the host cannot resolve %s: %v", name, err)
	}
	e := newE2E(t)
	id := e.startHTTP("e2e-dns", nil)
	e.requireProbe(id, "resolve", name)
}

// TestKVMWhiteoutImage: a second layer's whiteout deletes /etc/x of the
// first in the prepared rootfs; the rest of both layers is there. With the
// volume test it pins the bundle's module set: virtio, vsock, ext4 (with
// crc32c for its checksums) and overlay in the preparation and instance
// VMs, virtiofs for the share.
func TestKVMWhiteoutImage(t *testing.T) {
	e := newE2E(t)
	lower := baseLayer(t, e.probe,
		layerFile{Name: "etc/x", Mode: 0o644, Body: []byte("deleted above\n")},
		layerFile{Name: "etc/keep", Mode: 0o644, Body: []byte("kept\n")})
	upper := gzipLayer(t,
		layerFile{Name: "etc/", Mode: 0o755},
		layerFile{Name: "etc/.wh.x", Mode: 0o644},
		layerFile{Name: "etc/upper", Mode: 0o644, Body: []byte("added above\n")})
	ref := e.reg.push(t, "e2e/whiteout", httpCmd, lower, upper)
	e.prepare(ref)
	id := e.start(vm.InstanceSpec{RuntimeID: "e2e-whiteout", Image: ref, Port: httpPort})
	e.waitReady(id)
	e.requireProbe(id, "absent", "/etc/x")
	e.requireProbe(id, "absent", "/etc/.wh.x")
	e.requireProbe(id, "present", "/etc/keep")
	e.requireProbe(id, "present", "/etc/upper")
}

// TestKVMVolumeSnapshotPause: a file the guest writes (closed, not synced)
// on a virtiofs share is complete on the host while the VM is paused, the
// paused guest answers nothing, and it goes on after Unpause.
func TestKVMVolumeSnapshotPause(t *testing.T) {
	e := newE2E(t)
	share := t.TempDir()
	id := e.startHTTP("e2e-volume", []vm.Mount{{Source: share, Target: "/data"}})
	const size = 4 << 20
	e.requireProbe(id, "write", "/data/blob", strconv.Itoa(size))

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := e.b.Pause(ctx, id); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if code, body, err := e.get(id, "/", 3*time.Second); err == nil {
		t.Fatalf("the paused guest answered GET / = %d %q", code, body)
	}
	got, err := os.ReadFile(filepath.Join(share, "blob"))
	if err != nil {
		t.Fatal(err)
	}
	if want := probePattern(size); len(got) != size || string(got) != string(want) {
		t.Fatalf("host copy of the guest's file: %d bytes, want the complete %d-byte pattern", len(got), size)
	}
	if err := e.b.Unpause(ctx, id); err != nil {
		t.Fatalf("Unpause: %v", err)
	}
	e.waitReady(id)
	e.requireProbe(id, "present", "/data/blob")
}

// TestKVMCloseStopsVMs: CloseAll (the agent's stop) leaves no qemu,
// virtiofsd or passt alive within wlrt's close bound. CloseAll keeps the
// state dirs (the record the next agent's Sweep works from); that next
// Sweep removes them.
func TestKVMCloseStopsVMs(t *testing.T) {
	e := newE2E(t)
	e.startHTTP("e2e-close-http", []vm.Mount{{Source: t.TempDir(), Target: "/data"}})
	ref := e.image("e2e/stdio", []string{"stdio"})
	e.prepare(ref)
	e.start(vm.InstanceSpec{RuntimeID: "e2e-close-stdio", Image: ref, Stdio: true})
	requireVMProcs(t, e.dir, true)

	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	e.b.CloseAll(ctx)
	if ctx.Err() != nil {
		t.Fatalf("CloseAll ran into its %v bound", closeTimeout)
	}
	requireNoVMProcs(t, e.dir)

	sctx, scancel := context.WithTimeout(context.Background(), time.Minute)
	defer scancel()
	if err := newBackend(t, e.dir, e.host).Sweep(sctx, nil); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	requireEmptyDir(t, filepath.Join(e.dir, "run"))
	requireEmptyDir(t, filepath.Join(e.dir, "sock"))
}

// TestKVMLeftoverSweepAfterKill: a VM whose owner (a child process running
// this test in owner mode) is SIGKILLed outlives it; a new Backend's Sweep
// kills its qemu and helpers and removes its dirs.
func TestKVMLeftoverSweepAfterKill(t *testing.T) {
	if dir := os.Getenv(ownerDirEnv); dir != "" {
		runOwner(t, dir, os.Getenv(ownerImageEnv))
		return
	}
	e := newE2E(t)
	ref := e.image("e2e/http", httpCmd)
	e.prepare(ref) // the rootfs is cached in the shared vm dir for the owner

	owner := exec.Command(os.Args[0], "-test.run=^TestKVMLeftoverSweepAfterKill$", "-test.v", "-test.timeout=15m")
	owner.Env = append(os.Environ(), ownerDirEnv+"="+e.dir, ownerImageEnv+"="+ref)
	stdout, err := owner.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	owner.Stderr = owner.Stdout
	if err := owner.Start(); err != nil {
		t.Fatal(err)
	}
	ready, scanned := make(chan struct{}), make(chan struct{})
	var out strings.Builder // read only once scanned is closed
	go func() {
		defer close(scanned)
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			if sc.Text() == ownerReady {
				close(ready)
			}
			out.WriteString(sc.Text() + "\n")
		}
	}()
	// kill SIGKILLs the owner and reaps it once its output is read (the
	// VM's processes do not hold the pipe: their stdout is /dev/null).
	kill := sync.OnceValue(func() error {
		err := owner.Process.Kill()
		<-scanned
		_ = owner.Wait()
		return err
	})
	t.Cleanup(func() { _ = kill() })
	select {
	case <-ready:
	case <-scanned:
		_ = kill()
		t.Fatalf("the owner ended before its VM ran:\n%s", out.String())
	case <-time.After(vm.PrepTimeout):
		_ = kill()
		t.Fatalf("the owner did not start its VM:\n%s", out.String())
	}
	requireVMProcs(t, e.dir, true)

	if err := kill(); err != nil {
		t.Fatal(err)
	}
	requireVMProcs(t, e.dir, true) // the VM outlives its owner

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := newBackend(t, e.dir, e.host).Sweep(ctx, nil); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	requireNoVMProcs(t, e.dir)
	requireEmptyDir(t, filepath.Join(e.dir, "run"))
	requireEmptyDir(t, filepath.Join(e.dir, "sock"))
}

// runOwner is the owner process: it boots one instance of ref (with a
// share, so a virtiofsd runs too) on dir, reports ready and waits to be
// killed.
func runOwner(t *testing.T, dir, ref string) {
	host := hostTools(t, requireKVM(t))
	b := newBackend(t, dir, host)
	ctx, cancel := context.WithTimeout(context.Background(), vm.PrepTimeout+time.Minute)
	defer cancel()
	if err := b.Prepare(ctx, ref, ""); err != nil {
		t.Fatalf("owner Prepare: %v", err)
	}
	share := filepath.Join(dir, "share")
	if err := os.MkdirAll(share, 0o700); err != nil {
		t.Fatal(err)
	}
	id, err := b.Create(ctx, vm.InstanceSpec{
		RuntimeID: "e2e-owner", Image: ref, SpecHash: "e2e", MemoryMB: instanceMB, VCPUs: 1, Port: httpPort,
		Mounts: []vm.Mount{{Source: share, Target: "/data"}},
	})
	if err != nil {
		t.Fatalf("owner Create: %v", err)
	}
	if err := b.Start(ctx, id); err != nil {
		t.Fatalf("owner Start: %v", err)
	}
	fmt.Println(ownerReady)
	time.Sleep(10 * time.Minute)
	t.Fatal("the owner was not killed")
}
