// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package main

import (
	"context"
	"crypto/tls"
	"log/slog"
	"net"
	"net/http"
	"op-ai-server-agent/internal/agent"
	"op-ai-server-agent/internal/config"
	"op-ai-server-agent/internal/proxy"
	"op-ai-server-agent/internal/wlrt"
	"op-ai-server-agent/internal/wlrt/docker"
	"op-ai-server-agent/internal/workload"
	"os"
	"sync"
	"sync/atomic"
	"time"

	runtimectl "op-ai-server-agent/internal/runtime"
)

// availableMemoryTee passes each collect cycle's host figures on to the model
// runtime manager and keeps the available-RAM reading for the workload
// runtime's admission (an atomic load on its owner, never a hardware poll).
type availableMemoryTee struct {
	next interface{ SetHostInfo(runtimectl.HostInfo) }
	mb   *atomic.Int64
}

func (t availableMemoryTee) SetHostInfo(hi runtimectl.HostInfo) {
	t.mb.Store(int64(hi.MemAvailableMB))
	if t.next != nil {
		t.next.SetHostInfo(hi)
	}
}

// workloadRuntimeOptions are the workload runtime's options for an agent with
// the workload_allow_docker or workload_allow_qemu opt-in; it routes the
// available-RAM reading to the runtime through deps.HostInfo. The Docker
// client exists only with workload_allow_docker and never on Windows, where
// every container is not_permitted/unsupported_os. It dials lazily, so a
// daemon that comes up after the agent is picked up by the runtime's own
// retries. prober is the agent's workload prober (nil = none).
func workloadRuntimeOptions(cfg config.Config, deps *agent.Deps, goos string, gatewayClient *http.Client, prober *workload.Prober) wlrt.Options {
	availMB := &atomic.Int64{}
	tee := availableMemoryTee{mb: availMB}
	if deps.HostInfo != nil {
		tee.next = deps.HostInfo
	}
	deps.HostInfo = tee
	o := wlrt.Options{
		AllowedImages:      cfg.WorkloadDockerAllowedImages,
		AllowGatewayImages: cfg.WorkloadDockerAllowGatewayImages,
		MaxContainers:      cfg.WorkloadDockerMaxContainers,
		MemoryReserveMB:    cfg.WorkloadDockerMemoryReserveMB,
		AvailableMemoryMB:  func() int { return int(availMB.Load()) },
		GOOS:               goos,
		// Agent instances' area working copies (workload_areas_dir; none
		// without it). The gateway relay is reached under the agent's own
		// gateway URL with its gateway client (the agent's trust store).
		AreasDir:  cfg.WorkloadAreasDir,
		AreaGrace: time.Duration(cfg.WorkloadAreaGraceSeconds) * time.Second,
		// Volumes need root or the file capabilities (wlrt.VolumeCapable);
		// without them workload_volumes is not declared either.
		NoVolumes:     !wlrt.VolumeCapable(),
		GatewayURL:    cfg.GatewayURL,
		GatewayClient: gatewayClient,
		// The local "containers only in VMs" policy; the stricter of it and
		// the document's isolation policy wins.
		RequireVM:    cfg.WorkloadRequireVM,
		VMOverheadMB: cfg.WorkloadVMOverheadMB,
	}
	if cfg.WorkloadAllowDocker && goos != "windows" {
		socket := workload.ResolveDockerSocket(cfg.WorkloadDockerSocket, os.Getenv)
		o.Docker = docker.New(socket, func(ctx context.Context, network, addr string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		})
	}
	return o
}

// newWorkloadRuntime builds the workload runtime from workloadRuntimeOptions.
func newWorkloadRuntime(cfg config.Config, deps *agent.Deps, goos string, gatewayClient *http.Client, prober *workload.Prober) *wlrt.Runtime {
	return wlrt.New(workloadRuntimeOptions(cfg, deps, goos, gatewayClient, prober))
}

// workloadRouterLeafRecheck is how often the router's certificate lookup
// re-reads the leaf directory, so a first install or a renewal is picked up
// without a restart.
const workloadRouterLeafRecheck = time.Minute

// workloadRouterApplier applies each workload document to the runtime and then
// (re)binds the router to the document's effective port (0 = do not listen;
// a failed bind is retried by the runtime without waiting for a new document).
// The bind host is operator-controlled (workload_router_bind, else the leaf's
// mesh identity), never gateway-supplied.
//
// A router port equal to the storage listener's port is treated like no
// router: the storage listener keeps the port (the gateway cannot refuse a
// port only the agent configures), the router does not bind or retry, and the
// operator is warned at most every workloadRouterCollisionWarnEvery.
//
// It embeds the runtime so the status feed (Status, Transitions) and Close
// pass through.
type workloadRouterApplier struct {
	*wlrt.Runtime
	host    string
	getCert func(*tls.ClientHelloInfo) (*tls.Certificate, error)
	// storagePort is the storage listener's port while the storage role is
	// configured, else 0.
	storagePort int
	now         func() time.Time
	// startRouter is Runtime.StartRouter; a test may observe the calls.
	startRouter func(host string, port int, getCert func(*tls.ClientHelloInfo) (*tls.Certificate, error)) error

	mu                sync.Mutex
	collisionWarnedAt time.Time
}

// workloadRouterCollisionWarnEvery rate-limits the router/storage port
// collision warning while documents keep carrying the colliding port.
const workloadRouterCollisionWarnEvery = 10 * time.Minute

func (a *workloadRouterApplier) Apply(doc wlrt.Document) {
	a.Runtime.Apply(doc)
	// A failed bind is logged and retried with backoff by the runtime itself.
	start := a.startRouter
	if start == nil {
		start = a.StartRouter
	}
	if err := start(a.host, a.routerPort(doc.RouterPort), a.getCert); err != nil {
		slog.Debug("workload router bind failed; the runtime retries it", "error", err.Error())
	}
}

// routerPort is the port the router binds for a document's port: 0 when it is
// the storage listener's port (warned, rate-limited), else the port itself.
func (a *workloadRouterApplier) routerPort(port int) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	if port <= 0 || port != a.storagePort {
		a.collisionWarnedAt = time.Time{}
		return port
	}
	now := time.Now()
	if a.now != nil {
		now = a.now()
	}
	if a.collisionWarnedAt.IsZero() || now.Sub(a.collisionWarnedAt) >= workloadRouterCollisionWarnEvery {
		a.collisionWarnedAt = now
		slog.Warn("workload router port is the storage listener's port; the router does not listen, change the server's workload router port in the portal",
			"router_port", port, "storage_listen_port", a.storagePort)
	}
	return 0
}

// newWorkloadRouterApplier wraps rt with the router wiring of cfg.
func newWorkloadRouterApplier(cfg config.Config, rt *wlrt.Runtime) *workloadRouterApplier {
	host := cfg.WorkloadRouterBind
	if host == "" {
		host = proxy.DeriveBindHost(cfg.CertDir)
	}
	a := &workloadRouterApplier{Runtime: rt, host: host, now: time.Now}
	if cfg.StorageConfigured() {
		a.storagePort = cfg.StorageListenPort
	}
	if cfg.CertDir != "" {
		leaf := proxy.NewLeafHolder(cfg.CertDir)
		a.getCert = throttledGetCert(leaf.Reload, leaf.GetCertificate, workloadRouterLeafRecheck, time.Now)
	}
	return a
}

// throttledGetCert re-reads the leaf at most once per every (also while none
// is loaded yet: the router asks per accepted connection, before its peer
// filter), then serves the current one.
func throttledGetCert(reload func() error, get func(*tls.ClientHelloInfo) (*tls.Certificate, error), every time.Duration, now func() time.Time) func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	var mu sync.Mutex
	var last time.Time
	return func(h *tls.ClientHelloInfo) (*tls.Certificate, error) {
		mu.Lock()
		if t := now(); last.IsZero() || t.Sub(last) >= every {
			last = t
			_ = reload() // keeps the previous leaf on error
		}
		mu.Unlock()
		return get(h)
	}
}
