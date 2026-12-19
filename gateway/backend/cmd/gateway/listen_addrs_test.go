// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package main

import (
	"op-ai-gateway/internal/config"
	"slices"
	"testing"
)

func TestListenAddrsKeepsTheConfiguredListeners(t *testing.T) {
	cfg := config.Config{Addr: "0.0.0.0:8080", AgentAddr: "10.1.2.3:8081", AgentTLSAddr: "10.1.2.3:8443"}
	if got, want := listenAddrs(cfg), []string{"0.0.0.0:8080", "10.1.2.3:8081", "10.1.2.3:8443"}; !slices.Equal(got, want) {
		t.Errorf("listenAddrs = %v, want %v", got, want)
	}
	if got := listenAddrs(config.Config{Addr: "127.0.0.1:8080"}); !slices.Equal(got, []string{"127.0.0.1:8080"}) {
		t.Errorf("empty agent addresses must be skipped, got %v", got)
	}
}

// buildRuntime hands the configured listeners to the gateway, which denies them
// as web_fetch destinations.
func TestBuildRuntimeCarriesTheListenAddrs(t *testing.T) {
	t.Setenv("OP_AI_GATEWAY_DEV_TOKEN", "")
	deps, cleanup, err := memoryDeps(config.Config{Addr: "127.0.0.1:8080", AgentAddr: "127.0.0.1:8081", DBDriver: "memory"})
	if err != nil {
		t.Fatalf("memoryDeps returned %v", err)
	}
	t.Cleanup(func() { _ = cleanup() })
	if want := []string{"127.0.0.1:8080", "127.0.0.1:8081"}; !slices.Equal(deps.ListenAddrs, want) {
		t.Fatalf("ServerDeps.ListenAddrs = %v, want %v", deps.ListenAddrs, want)
	}
}
