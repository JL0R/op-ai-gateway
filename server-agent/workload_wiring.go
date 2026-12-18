// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package main

import (
	"context"
	"net"
	"op-ai-server-agent/internal/agent"
	"op-ai-server-agent/internal/config"
	"op-ai-server-agent/internal/wlrt"
	"op-ai-server-agent/internal/wlrt/docker"
	"op-ai-server-agent/internal/workload"
	"os"
	"sync/atomic"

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
