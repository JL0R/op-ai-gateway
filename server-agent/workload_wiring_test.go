package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"op-ai-server-agent/internal/agent"
	"op-ai-server-agent/internal/config"
	"op-ai-server-agent/internal/install"
	"op-ai-server-agent/internal/transfer"
	"op-ai-server-agent/internal/vmguest"
	"op-ai-server-agent/internal/wlrt"
	"op-ai-server-agent/internal/wlrt/images"
	"op-ai-server-agent/internal/wlrt/vm"
	"op-ai-server-agent/internal/workload"
	"path/filepath"
	"slices"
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
	rt := newWorkloadRuntime(config.Config{WorkloadAllowDocker: true}, &deps, "windows", nil, workloadBackends{}, nil)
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

	rt := newWorkloadRuntime(config.Config{WorkloadAllowDocker: true}, &agent.Deps{}, "windows", nil, workloadBackends{}, nil)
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
	rt := newWorkloadRuntime(config.Config{WorkloadAllowDocker: true}, &agent.Deps{}, "windows", nil, workloadBackends{}, nil)
	defer rt.Close()
	if a := newWorkloadRouterApplier(config.Config{StorageListenPort: 8700}, rt, nil); a.storagePort != 0 {
		t.Fatalf("storage not configured: storagePort = %d, want 0", a.storagePort)
	}
	if a := newWorkloadRouterApplier(config.Config{StorageModelsDir: "/srv/models", StorageListenPort: 8700}, rt, nil); a.storagePort != 8700 {
		t.Fatalf("storage configured: storagePort = %d, want 8700", a.storagePort)
	}
}

func TestNewWorkloadRuntimeNoDockerClientWithoutOptIn(t *testing.T) {
	qemuOnly := config.Config{WorkloadAllowQEMU: true, WorkloadRequireVM: true, WorkloadVMOverheadMB: 77, WorkloadVMDir: t.TempDir()}
	o := workloadRuntimeOptions(qemuOnly, &agent.Deps{}, "linux", nil, newWorkloadBackends(qemuOnly, "linux", nil, nil), nil)
	if o.Docker != nil {
		t.Fatal("allow_qemu only built a Docker client")
	}
	if !o.RequireVM || o.VMOverheadMB != 77 {
		t.Fatalf("RequireVM/VMOverheadMB = %v/%d, want true/77", o.RequireVM, o.VMOverheadMB)
	}
	if o := workloadRuntimeOptions(config.Config{WorkloadAllowDocker: true}, &agent.Deps{}, "linux", nil, newWorkloadBackends(config.Config{WorkloadAllowDocker: true}, "linux", nil, nil), nil); o.Docker == nil {
		t.Fatal("allow_docker on linux built no Docker client")
	}
	if o := workloadRuntimeOptions(config.Config{WorkloadAllowDocker: true}, &agent.Deps{}, "windows", nil, newWorkloadBackends(config.Config{WorkloadAllowDocker: true}, "windows", nil, nil), nil); o.Docker != nil {
		t.Fatal("allow_docker on windows built a Docker client")
	}
}

func TestNewWorkloadRuntimeBuildsVMBackendOnLinux(t *testing.T) {
	cfg := config.Config{WorkloadAllowQEMU: true, WorkloadVMDir: t.TempDir(), WorkloadVMScratchMB: 512, WorkloadVMRootfsMaxMB: 8192}
	prober := workload.New(workload.Options{AllowQEMU: true, GOOS: "darwin", GOARCH: "amd64"})
	o := workloadRuntimeOptions(cfg, &agent.Deps{}, "linux", nil, newWorkloadBackends(cfg, "linux", prober, nil), nil)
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
	if o := workloadRuntimeOptions(cfg, &agent.Deps{}, "darwin", nil, newWorkloadBackends(cfg, "darwin", prober, nil), nil); o.VM != nil {
		t.Fatal("allow_qemu on darwin built a vm backend")
	}
	if o := workloadRuntimeOptions(config.Config{WorkloadAllowDocker: true, WorkloadVMDir: t.TempDir()}, &agent.Deps{}, "linux", nil, newWorkloadBackends(config.Config{WorkloadAllowDocker: true, WorkloadVMDir: t.TempDir()}, "linux", prober, nil), nil); o.VM != nil {
		t.Fatal("a vm backend without the allow_qemu opt-in")
	}
	// Without a prober the vm kind is not allowed.
	tools, reason := hostFromProber(nil, nil)(context.Background())
	if reason != workload.ReasonNotAllowed || tools.QEMU != "" {
		t.Fatalf("hostFromProber(nil, nil) = %+v, %q", tools, reason)
	}
}

// fakeBundle is a guest bundle check with a fixed answer.
type fakeBundle struct {
	b      vmguest.Bundle
	reason string
}

func (f fakeBundle) Check() (vmguest.Bundle, string) { return f.b, f.reason }

func TestHostFromProberAddsBundlePaths(t *testing.T) {
	prober := workload.New(workload.Options{AllowQEMU: true, GOOS: "darwin", GOARCH: "amd64"})
	ok := fakeBundle{b: vmguest.Bundle{Kernel: "/g/vmlinuz", Initramfs: "/g/initramfs"}}
	tools, _ := hostFrom(prober.VMHost, ok)(context.Background())
	if tools.Kernel != "/g/vmlinuz" || tools.Initramfs != "/g/initramfs" {
		t.Fatalf("tools %+v, want the bundle paths", tools)
	}

	// A missing bundle gives no paths; its reason on an otherwise usable
	// host is TestHostFromBundleBrokenAfterProbe's, and the probe's own
	// guest check order is pinned in the workload package.
	missing := vmguest.NewChecker(t.TempDir(), "0.42.0", "amd64")
	tools, _ = hostFromProber(prober, missing)(context.Background())
	if tools.Kernel != "" || tools.Initramfs != "" {
		t.Fatalf("missing bundle: tools %+v, want no paths", tools)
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
	tools, reason = hostFrom(usable, (*vmguest.Checker)(nil))(context.Background())
	if reason != workload.ReasonGuestMissing || tools.Kernel != "" {
		t.Fatalf("nil checker: tools %+v, reason %q; want guest_missing", tools, reason)
	}
	// The probe's own reason wins when it has one.
	unusable := func(context.Context) (workload.VMHost, string) { return workload.VMHost{}, workload.ReasonKVMMissing }
	if _, reason := hostFrom(unusable, missing)(context.Background()); reason != workload.ReasonKVMMissing {
		t.Fatalf("reason %q, want the probe's kvm_missing", reason)
	}
}

const testIndexDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

func imageJob(name, platform string) transfer.CopyJob {
	return transfer.CopyJob{
		JobID:   "job-1",
		Package: transfer.PackageSpec{Kind: "image", Name: name, Version: "1.0.0", Platform: platform},
		Image:   &transfer.ImageCopy{IndexDigest: testIndexDigest, Platform: platform},
	}
}

func codeOf(err error) string {
	var c interface{ ErrorCode() string }
	if errors.As(err, &c) {
		return c.ErrorCode()
	}
	return ""
}

// TestImageCheck: an image copy the agent's allowlist refuses is
// image.not_allowed, one for another platform than the host's
// image.no_platform, and one without the Docker or QEMU opt-in
// copy.kind_not_configured; an allowed image for the host's platform is
// admitted. No error quotes the image or the allowlist.
func TestImageCheck(t *testing.T) {
	allow := config.Config{WorkloadAllowDocker: true, WorkloadDockerAllowedImages: []string{"op-images.invalid/agent-codex"}}
	cases := []struct {
		name string
		cfg  config.Config
		job  transfer.CopyJob
		want string
	}{
		{"allowed", allow, imageJob("agent-codex", "linux/amd64"), ""},
		{"allowed with gateway images", config.Config{WorkloadAllowQEMU: true, WorkloadDockerAllowGatewayImages: true}, imageJob("other", "linux/amd64"), ""},
		{"not in the allowlist", allow, imageJob("other", "linux/amd64"), install.CodeImageNotAllowed},
		{"empty allowlist", config.Config{WorkloadAllowDocker: true}, imageJob("agent-codex", "linux/amd64"), install.CodeImageNotAllowed},
		{"another platform", allow, imageJob("agent-codex", "linux/arm64"), install.CodeImageNoPlatform},
		{"no image fields", allow, transfer.CopyJob{JobID: "job-1", Package: transfer.PackageSpec{Kind: "image", Name: "agent-codex"}}, install.CodeImageNoPlatform},
		{"no workload opt-in", config.Config{WorkloadDockerAllowedImages: allow.WorkloadDockerAllowedImages}, imageJob("agent-codex", "linux/amd64"), install.CodeKindNotConfigured},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := imageCheck(c.cfg, "linux/amd64")(c.job)
			if got := codeOf(err); got != c.want || (c.want == "") != (err == nil) {
				t.Fatalf("imageCheck = %v (code %q), want %q", err, got, c.want)
			}
			if err != nil && (strings.Contains(err.Error(), "agent-codex") || strings.Contains(err.Error(), "other")) {
				t.Errorf("error %q quotes the image", err)
			}
		})
	}
}

// TestWorkloadRuntimeOptionsWiresImageStore: with workload_allow_docker
// and an image root the store is opened over the runtime's own Docker
// client and becomes the runtime's image store; without a backend that can
// import (Docker on Windows) there is no store and Options.Images stays a
// genuine nil interface.
func TestWorkloadRuntimeOptionsWiresImageStore(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{
		WorkloadAllowDocker: true, WorkloadDockerSocket: filepath.Join(dir, "absent.sock"),
		WorkloadImageDir: filepath.Join(dir, "images"), RuntimeCachePath: filepath.Join(dir, "runtime-cache.json"),
	}
	wb := newWorkloadBackends(cfg, "linux", nil, nil)
	st := newImageStore(t.Context(), cfg, wb, (&lateRemove{}).remove)
	if st == nil {
		t.Fatal("no image store with workload_allow_docker and an image root")
	}
	o := workloadRuntimeOptions(cfg, &agent.Deps{}, "linux", nil, wb, st)
	if o.Images == nil || o.Docker == nil {
		t.Fatalf("Images %v, Docker %v: want both", o.Images, o.Docker)
	}

	win := newWorkloadBackends(cfg, "windows", nil, nil)
	if st := newImageStore(t.Context(), cfg, win, nil); st != nil {
		t.Fatal("an image store without a backend that can import")
	}
	if o := workloadRuntimeOptions(cfg, &agent.Deps{}, "windows", nil, win, nil); o.Images != nil {
		t.Fatalf("Images = %#v without a store, want a nil interface", o.Images)
	}
	noDir := cfg
	noDir.WorkloadImageDir = ""
	if st := newImageStore(t.Context(), noDir, wb, nil); st != nil {
		t.Fatal("an image store without an image root")
	}
}

// TestLateRemoveBindsTheInstaller: before the installer is bound every
// removal fails (the store keeps the entry for a later collection); after
// it, the removal is the installer's.
func TestLateRemoveBindsTheInstaller(t *testing.T) {
	var l lateRemove
	if err := l.remove("job-1"); err == nil {
		t.Fatal("an unbound removal succeeded")
	}
	var got []string
	l.bind(func(job string) error { got = append(got, job); return nil })
	if err := l.remove("job-1"); err != nil || !slices.Equal(got, []string{"job-1"}) {
		t.Fatalf("bound removal: %v, calls %v", err, got)
	}
}

// fakeVMImages is the VM backend's image side.
type fakeVMImages struct{ removeErr error }

func (f fakeVMImages) Prepare(context.Context, string, string) error { return nil }
func (f fakeVMImages) RemoveImage(context.Context, string) error     { return f.removeErr }

// TestVMImagesRemoveNotFoundIsRemoved: the VM adapter reads the backend's
// not_found (an image it never prepared) as removed, so it never blocks a
// collection; every other refusal passes through.
func TestVMImagesRemoveNotFoundIsRemoved(t *testing.T) {
	ctx := t.Context()
	if err := (vmImages{b: fakeVMImages{removeErr: &vm.Error{Reason: vm.ReasonNotFound}}}).RemoveImage(ctx, "r"); err != nil {
		t.Fatalf("not_found: %v, want nil", err)
	}
	inUse := &vm.Error{Reason: vm.ReasonImageInUse}
	if err := (vmImages{b: fakeVMImages{removeErr: inUse}}).RemoveImage(ctx, "r"); !errors.Is(err, inUse) {
		t.Fatalf("image_in_use: %v, want it passed through", err)
	}
	if err := (vmImages{b: fakeVMImages{}}).RemoveImage(ctx, "r"); err != nil {
		t.Fatal(err)
	}
}

// fakeImporter records the requests handed to the image store.
type fakeImporter struct{ got []images.Request }

func (f *fakeImporter) Import(_ context.Context, r images.Request, phase func(string)) error {
	f.got = append(f.got, r)
	phase("preparing")
	return nil
}

// TestOnInstalledHandsTheRecordToTheStore: the installer's hand-over is an
// Import of the committed record's job, name, version and path with the
// copy's image, its phases passed through.
func TestOnInstalledHandsTheRecordToTheStore(t *testing.T) {
	f := &fakeImporter{}
	img := transfer.ImageCopy{IndexDigest: testIndexDigest, Platform: "linux/amd64"}
	rec := install.Record{JobID: "job-1", Kind: "image", Name: "agent-codex", Version: "1.0.0", Path: "/srv/images/agent-codex/1.0.0"}
	var phases []string
	if err := onInstalled(f)(t.Context(), rec, img, func(p string) { phases = append(phases, p) }); err != nil {
		t.Fatal(err)
	}
	want := images.Request{JobID: "job-1", Name: "agent-codex", Version: "1.0.0", Path: "/srv/images/agent-codex/1.0.0", Image: img}
	if len(f.got) != 1 || f.got[0] != want || !slices.Equal(phases, []string{"preparing"}) {
		t.Fatalf("requests %+v, phases %v", f.got, phases)
	}
}

// TestStartupReconcileRemovesOrphanImageRecords: at startup, an image
// record whose job no store entry holds and that the held transfer
// document does not name is removed (a restart between the commit and the
// hand-over, after which the gateway dropped the job); one the document
// still names is kept (its copy hands it over again), as is one a store
// entry holds and every record of another kind or in a WSL target. Without
// a held document nothing is removed.
func TestStartupReconcileRemovesOrphanImageRecords(t *testing.T) {
	records := []install.Record{
		{JobID: "orphan", Kind: "image"},
		{JobID: "in-doc", Kind: "image"},
		{JobID: "held", Kind: "image"},
		{JobID: "binary", Kind: "binary"},
		{JobID: "wsl", Kind: "image", Target: "wsl:Ubuntu"},
		{JobID: "refused", Kind: "image"},
	}
	doc := transfer.Document{ETag: "e", Target: &transfer.TargetSection{Copies: []transfer.CopyJob{{JobID: "in-doc"}}}}
	var removed []string
	remove := func(job string) error {
		removed = append(removed, job)
		if job == "refused" {
			return &install.Error{Code: install.CodePackageInUse}
		}
		return nil
	}
	reconcileImageRecords(records, []string{"held"}, doc, true, remove)
	if want := []string{"orphan", "refused"}; !slices.Equal(removed, want) {
		t.Fatalf("removed %v, want %v", removed, want)
	}

	removed = nil
	reconcileImageRecords(records, nil, transfer.Document{}, false, remove)
	if len(removed) != 0 {
		t.Fatalf("removed %v without a held document", removed)
	}
	// A held document without a target section names no copy.
	reconcileImageRecords(records[:1], nil, transfer.Document{ETag: "e"}, true, remove)
	if !slices.Equal(removed, []string{"orphan"}) {
		t.Fatalf("removed %v, want the orphan", removed)
	}
}

// TestRouterApplierImageSide: the applier re-verifies the image store and
// names Docker's data root from it; without a store both are no-ops.
func TestRouterApplierImageSide(t *testing.T) {
	a := &workloadRouterApplier{}
	a.ReverifyImages(t.Context())
	if got := a.DockerRootDir(); got != "" {
		t.Fatalf("DockerRootDir without a store = %q", got)
	}
}
