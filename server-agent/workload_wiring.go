// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package main

import (
	"context"
	"crypto/tls"
	"log/slog"
	"net"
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

// newWorkloadRuntime builds the Docker workload runtime for an agent with the
// workload_allow_docker opt-in and routes the available-RAM reading to it
// through deps.HostInfo. On Windows it has no Docker client and reports every
// container not_permitted/unsupported_os. Elsewhere the client dials lazily,
// so a daemon that comes up after the agent is picked up by the runtime's own
// retries.
func newWorkloadRuntime(cfg config.Config, deps *agent.Deps, goos string) *wlrt.Runtime {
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
	}
	if goos != "windows" {
		socket := workload.ResolveDockerSocket(cfg.WorkloadDockerSocket, os.Getenv)
		o.Docker = docker.New(socket, func(ctx context.Context, network, addr string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		})
	}
	return wlrt.New(o)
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
// It embeds the runtime so the status feed (Status, Transitions) and Close
// pass through.
type workloadRouterApplier struct {
	*wlrt.Runtime
	host    string
	getCert func(*tls.ClientHelloInfo) (*tls.Certificate, error)
}

func (a *workloadRouterApplier) Apply(doc wlrt.Document) {
	a.Runtime.Apply(doc)
	// A failed bind is logged and retried with backoff by the runtime itself.
	if err := a.StartRouter(a.host, doc.RouterPort, a.getCert); err != nil {
		slog.Debug("workload router bind failed; the runtime retries it", "error", err.Error())
	}
}

// newWorkloadRouterApplier wraps rt with the router wiring of cfg.
func newWorkloadRouterApplier(cfg config.Config, rt *wlrt.Runtime) *workloadRouterApplier {
	host := cfg.WorkloadRouterBind
	if host == "" {
		host = proxy.DeriveBindHost(cfg.CertDir)
	}
	a := &workloadRouterApplier{Runtime: rt, host: host}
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
