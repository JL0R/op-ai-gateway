package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net"
	"op-ai-server-agent/internal/agent"
	"op-ai-server-agent/internal/config"
	"op-ai-server-agent/internal/vmguest"
	"op-ai-server-agent/internal/vmproto"
	"op-ai-server-agent/internal/wlrt"
	"op-ai-server-agent/internal/workload"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	runtimectl "op-ai-server-agent/internal/runtime"
)

type recordingHostInfo struct{ got []int }

func (r *recordingHostInfo) SetHostInfo(hi runtimectl.HostInfo) {
	r.got = append(r.got, hi.MemAvailableMB)
}

func TestNewWorkloadRuntimeTeesHostInfo(t *testing.T) {
	next := &recordingHostInfo{}
	deps := agent.Deps{HostInfo: next}
	rt := newWorkloadRuntime(config.Config{WorkloadAllowDocker: true}, &deps, "windows", nil, nil, nil)
	defer rt.Close()
	deps.HostInfo.SetHostInfo(runtimectl.HostInfo{MemAvailableMB: 4096})
	if len(next.got) != 1 || next.got[0] != 4096 {
		t.Fatalf("model runtime got %v", next.got)
	}
	rt.Apply(wlrt.Document{Containers: []wlrt.ContainerSpec{{ID: "a", Mode: "pinned", SpecHash: "h"}}})
	st := rt.Status()
	if len(st) != 1 || st[0].State != wlrt.StateNotPermitted || st[0].Reason != wlrt.ReasonUnsupportedOS {
		t.Fatalf("status on windows = %+v", st)
	}
}

// lockedBuffer is a log sink safe for the router's goroutines.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func captureWarnLogs(t *testing.T) *lockedBuffer {
	t.Helper()
	buf := &lockedBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

// A workload document whose router port is the storage listener's port never
// makes the router bind (the storage listener keeps the port, no retry loop);
// the operator is warned at most every workloadRouterCollisionWarnEvery,
// naming both ports.
func TestWorkloadRouterApplierLeavesTheStoragePortToStorage(t *testing.T) {
	storageLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = storageLn.Close() }()
	storagePort := storageLn.Addr().(*net.TCPAddr).Port
	logs := captureWarnLogs(t)

	rt := newWorkloadRuntime(config.Config{WorkloadAllowDocker: true}, &agent.Deps{}, "windows", nil, nil, nil)
	defer rt.Close()
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	a := &workloadRouterApplier{Runtime: rt, host: "127.0.0.1", storagePort: storagePort, now: func() time.Time { return now }}
	// Record what the router is asked to bind and what binding answered.
	var asked []int
	var bindErrs []error
	a.startRouter = func(host string, port int, getCert func(*tls.ClientHelloInfo) (*tls.Certificate, error)) error {
		err := rt.StartRouter(host, port, getCert)
		asked, bindErrs = append(asked, port), append(bindErrs, err)
		return err
	}

	a.Apply(wlrt.Document{RouterPort: storagePort, RouterToken: "one"})
	a.Apply(wlrt.Document{RouterPort: storagePort, RouterToken: "two"})
	// The router was told not to listen (port 0), so no bind was attempted
	// and none failed: no retry loop exists to hammer the storage port.
	if len(asked) != 2 || asked[0] != 0 || asked[1] != 0 || bindErrs[0] != nil || bindErrs[1] != nil {
		t.Fatalf("router asked to bind %v (errors %v), want [0 0] without errors", asked, bindErrs)
	}
	// The storage listener still owns and serves the port.
	accepted := make(chan error, 1)
	go func() {
		conn, err := storageLn.Accept()
		if err == nil {
			_ = conn.Close()
		}
		accepted <- err
	}()
	dc, err := net.DialTimeout("tcp", storageLn.Addr().String(), time.Second)
	if err != nil {
		t.Fatalf("storage port not reachable: %v", err)
	}
	_ = dc.Close()
	select {
	case err := <-accepted:
		if err != nil {
			t.Fatalf("storage listener accept: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the storage listener did not get the connection")
	}
	out := logs.String()
	if strings.Contains(out, "retrying with backoff") {
		t.Fatalf("the router tried to bind the storage port:\n%s", out)
	}
	want := fmt.Sprintf("router_port=%d storage_listen_port=%d", storagePort, storagePort)
	if n := strings.Count(out, want); n != 1 {
		t.Fatalf("collision warnings = %d, want 1 (rate-limited):\n%s", n, out)
	}
	if !strings.Contains(out, "portal") {
		t.Fatalf("the warning does not tell the operator what to change:\n%s", out)
	}
	now = now.Add(workloadRouterCollisionWarnEvery)
	a.Apply(wlrt.Document{RouterPort: storagePort, RouterToken: "three"})
	if n := strings.Count(logs.String(), want); n != 2 {
		t.Fatalf("collision warnings after the window = %d, want 2", n)
	}

	// Any other port is bound as usual.
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	routerPort := free.Addr().(*net.TCPAddr).Port
	_ = free.Close()
	a.Apply(wlrt.Document{RouterPort: routerPort, RouterToken: "three"})
	if last := asked[len(asked)-1]; last != routerPort || bindErrs[len(bindErrs)-1] != nil {
		t.Fatalf("free port: router asked to bind %d (error %v), want %d", last, bindErrs[len(bindErrs)-1], routerPort)
	}
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(routerPort)), time.Second)
	if err != nil {
		t.Fatalf("router on a free port not listening: %v", err)
	}
	_ = c.Close()
}

func TestNewWorkloadRouterApplierKnowsTheStoragePort(t *testing.T) {
	rt := newWorkloadRuntime(config.Config{WorkloadAllowDocker: true}, &agent.Deps{}, "windows", nil, nil, nil)
	defer rt.Close()
	if a := newWorkloadRouterApplier(config.Config{StorageListenPort: 8700}, rt); a.storagePort != 0 {
		t.Fatalf("storage not configured: storagePort = %d, want 0", a.storagePort)
	}
	if a := newWorkloadRouterApplier(config.Config{StorageModelsDir: "/srv/models", StorageListenPort: 8700}, rt); a.storagePort != 8700 {
		t.Fatalf("storage configured: storagePort = %d, want 8700", a.storagePort)
	}
}

func TestNewWorkloadRuntimeNoDockerClientWithoutOptIn(t *testing.T) {
	qemuOnly := config.Config{WorkloadAllowQEMU: true, WorkloadRequireVM: true, WorkloadVMOverheadMB: 77, WorkloadVMDir: t.TempDir()}
	o := workloadRuntimeOptions(qemuOnly, &agent.Deps{}, "linux", nil, nil, nil)
	if o.Docker != nil {
		t.Fatal("allow_qemu only built a Docker client")
	}
	if !o.RequireVM || o.VMOverheadMB != 77 {
		t.Fatalf("RequireVM/VMOverheadMB = %v/%d, want true/77", o.RequireVM, o.VMOverheadMB)
	}
	if o := workloadRuntimeOptions(config.Config{WorkloadAllowDocker: true}, &agent.Deps{}, "linux", nil, nil, nil); o.Docker == nil {
		t.Fatal("allow_docker on linux built no Docker client")
	}
	if o := workloadRuntimeOptions(config.Config{WorkloadAllowDocker: true}, &agent.Deps{}, "windows", nil, nil, nil); o.Docker != nil {
		t.Fatal("allow_docker on windows built a Docker client")
	}
}

func TestNewWorkloadRuntimeBuildsVMBackendOnLinux(t *testing.T) {
	cfg := config.Config{WorkloadAllowQEMU: true, WorkloadVMDir: t.TempDir(), WorkloadVMScratchMB: 512, WorkloadVMRootfsMaxMB: 8192}
	prober := workload.New(workload.Options{AllowQEMU: true, GOOS: "darwin", GOARCH: "amd64"})
	o := workloadRuntimeOptions(cfg, &agent.Deps{}, "linux", nil, prober, nil)
	if o.VM == nil {
		t.Fatal("allow_qemu on linux built no vm backend")
	}
	if k := o.VM.Kind(); k != wlrt.IsolationVM {
		t.Fatalf("vm backend kind %q, want vm", k)
	}
	// The backend's Usable is the probe's vm kind reason (this probe runs
	// as on a non-Linux host).
	if got := o.VM.Usable(); got != workload.ReasonUnsupportedOS {
		t.Fatalf("Usable = %q, want the probe's %q", got, workload.ReasonUnsupportedOS)
	}
	if o := workloadRuntimeOptions(cfg, &agent.Deps{}, "darwin", nil, prober, nil); o.VM != nil {
		t.Fatal("allow_qemu on darwin built a vm backend")
	}
	if o := workloadRuntimeOptions(config.Config{WorkloadAllowDocker: true, WorkloadVMDir: t.TempDir()}, &agent.Deps{}, "linux", nil, prober, nil); o.VM != nil {
		t.Fatal("a vm backend without the allow_qemu opt-in")
	}
	// Without a prober the vm kind is not allowed.
	tools, reason := hostFromProber(nil, nil)(context.Background())
	if reason != workload.ReasonNotAllowed || tools.QEMU != "" {
		t.Fatalf("hostFromProber(nil, nil) = %+v, %q", tools, reason)
	}
}

func TestHostFromProberAddsBundlePaths(t *testing.T) {
	dir := t.TempDir()
	sum := func(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
	manifest := []byte(fmt.Sprintf(`{"version":"0.42.0","proto":%d,"arch":"amd64"}`, vmproto.Version))
	for name, b := range map[string][]byte{"vmlinuz": []byte("k"), "initramfs": []byte("i"), "guest.json": manifest} {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	hashes := sum([]byte("k")) + ":" + sum([]byte("i")) + ":" + sum(manifest)
	prober := workload.New(workload.Options{AllowQEMU: true, GOOS: "darwin", GOARCH: "amd64"})

	ok := vmguest.NewCheckerWithHashes(dir, "0.42.0", "amd64", hashes)
	tools, _ := hostFromProber(prober, ok)(context.Background())
	if tools.Kernel != filepath.Join(dir, "vmlinuz") || tools.Initramfs != filepath.Join(dir, "initramfs") {
		t.Fatalf("tools %+v, want the bundle paths", tools)
	}

	// The probe's vm kind reason carries the bundle check: with the
	// checker as GuestCheck, a missing bundle reads guest_missing.
	missing := vmguest.NewChecker(t.TempDir(), "0.42.0", "amd64")
	tools, _ = hostFromProber(prober, missing)(context.Background())
	if tools.Kernel != "" || tools.Initramfs != "" {
		t.Fatalf("missing bundle: tools %+v, want no paths", tools)
	}
	if _, r := missing.Check(); r != workload.ReasonGuestMissing {
		t.Fatalf("missing bundle reason %q, want %q", r, workload.ReasonGuestMissing)
	}
	_, reason := hostFromProber(workload.New(workload.Options{
		AllowQEMU: true, GOOS: "linux", GOARCH: "amd64",
		GuestCheck: func(context.Context) string { _, r := missing.Check(); return r },
	}), missing)(context.Background())
	if reason == "" {
		t.Fatal("a missing bundle left the vm kind usable")
	}
}

// TestHostFromBundleBrokenAfterProbe pins that a guest bundle that breaks
// after the last (cached) probe reads the checker's reason, not a usable host
// without a kernel.
func TestHostFromBundleBrokenAfterProbe(t *testing.T) {
	usable := func(context.Context) (workload.VMHost, string) {
		return workload.VMHost{QEMU: "/usr/bin/qemu-system-x86_64"}, ""
	}
	missing := vmguest.NewChecker(t.TempDir(), "0.42.0", "amd64")
	tools, reason := hostFrom(usable, missing)(context.Background())
	if reason != workload.ReasonGuestMissing || tools.Kernel != "" {
		t.Fatalf("broken bundle: tools %+v, reason %q; want guest_missing", tools, reason)
	}
	tools, reason = hostFrom(usable, nil)(context.Background())
	if reason != workload.ReasonGuestMissing || tools.Kernel != "" {
		t.Fatalf("nil checker: tools %+v, reason %q; want guest_missing", tools, reason)
	}
	// The probe's own reason wins when it has one.
	unusable := func(context.Context) (workload.VMHost, string) { return workload.VMHost{}, workload.ReasonKVMMissing }
	if _, reason := hostFrom(unusable, missing)(context.Background()); reason != workload.ReasonKVMMissing {
		t.Fatalf("reason %q, want the probe's kvm_missing", reason)
	}
}
