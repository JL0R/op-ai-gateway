package main

import (
	"bytes"
	"fmt"
	"log/slog"
	"net"
	"op-ai-server-agent/internal/agent"
	"op-ai-server-agent/internal/config"
	"op-ai-server-agent/internal/wlrt"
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
	rt := newWorkloadRuntime(config.Config{WorkloadAllowDocker: true}, &deps, "windows")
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

	rt := newWorkloadRuntime(config.Config{WorkloadAllowDocker: true}, &agent.Deps{}, "windows")
	defer rt.Close()
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	a := &workloadRouterApplier{Runtime: rt, host: "127.0.0.1", storagePort: storagePort, now: func() time.Time { return now }}

	a.Apply(wlrt.Document{RouterPort: storagePort, RouterToken: "one"})
	a.Apply(wlrt.Document{RouterPort: storagePort, RouterToken: "two"})
	time.Sleep(50 * time.Millisecond) // a bind retry would have logged by now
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
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(routerPort)), time.Second)
	if err != nil {
		t.Fatalf("router on a free port not listening: %v", err)
	}
	_ = c.Close()
}

func TestNewWorkloadRouterApplierKnowsTheStoragePort(t *testing.T) {
	rt := newWorkloadRuntime(config.Config{WorkloadAllowDocker: true}, &agent.Deps{}, "windows")
	defer rt.Close()
	if a := newWorkloadRouterApplier(config.Config{StorageListenPort: 8700}, rt); a.storagePort != 0 {
		t.Fatalf("storage not configured: storagePort = %d, want 0", a.storagePort)
	}
	if a := newWorkloadRouterApplier(config.Config{StorageModelsDir: "/srv/models", StorageListenPort: 8700}, rt); a.storagePort != 8700 {
		t.Fatalf("storage configured: storagePort = %d, want 8700", a.storagePort)
	}
}
