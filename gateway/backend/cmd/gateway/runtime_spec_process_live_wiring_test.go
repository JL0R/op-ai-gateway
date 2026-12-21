// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package main

import (
	"op-ai-gateway/internal/config"
	"testing"
)

// The portal's "reset measurements" action refuses while a process of the spec
// is live (its next telemetry sample would write the values straight back), and
// only the gateway Server's runtime-status registry knows that. The Server
// exists only after the portal Service, so the wiring is a pair, like
// SetBenchmarkReservationHook: the driver builders hand the Service's setter
// forward on gateway.ServerDeps, and buildGatewayServer calls it with the built
// Server's RuntimeSpecProcessLive. Dropping either half leaves the hook nil --
// "never live" -- and the reset silently does nothing while a process runs,
// with every test of the pieces still green.
func TestDriverDepsHandTheRuntimeSpecProcessLiveSetterForward(t *testing.T) {
	t.Setenv("OP_AI_GATEWAY_DEV_TOKEN", "")
	deps, cleanup, err := memoryDeps(config.Config{Addr: "127.0.0.1:8080", DBDriver: "memory"})
	if err != nil {
		t.Fatalf("memoryDeps returned %v", err)
	}
	t.Cleanup(func() { _ = cleanup() })
	if deps.SetRuntimeSpecProcessLiveHook == nil {
		t.Fatal("memoryDeps left ServerDeps.SetRuntimeSpecProcessLiveHook nil -- buildGatewayServer has no setter to call once the Server exists")
	}
	runtimeBody := funcSource(t, "main.go", "buildRuntime")
	if !containsWired(runtimeBody, "SetRuntimeSpecProcessLiveHook: portalService.SetRuntimeSpecProcessLiveHook,") {
		t.Fatal("buildRuntime does not hand portalService.SetRuntimeSpecProcessLiveHook forward as ServerDeps.SetRuntimeSpecProcessLiveHook")
	}
	assertAllDriversReachBuildRuntime(t)
}

func TestBuildGatewayServerWiresTheRuntimeSpecProcessLiveHook(t *testing.T) {
	body := funcSource(t, "main.go", "buildGatewayServer")
	const call = "deps.SetRuntimeSpecProcessLiveHook(srv.RuntimeSpecProcessLive)"
	if !containsWired(body, call) {
		t.Fatalf("buildGatewayServer does not invoke %s -- the portal's measurement reset could never see a live process", call)
	}
	if !containsWired(body, "if deps.SetRuntimeSpecProcessLiveHook != nil {") {
		t.Fatal("buildGatewayServer must call the setter nil-safely (a Server built without the portal setter has nothing to wire)")
	}
}
