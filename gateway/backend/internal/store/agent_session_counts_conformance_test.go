// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"op-ai-gateway/internal/routing"
	"reflect"
	"testing"
	"time"
)

// TestConformanceAgentSessionCounts pins the per-session grouped counters of
// the usage drill-down: MCP calls and vault access rows count per session id,
// rows without a session and of other sessions never leak in, an empty id list
// is an empty non-nil map.
func TestConformanceAgentSessionCounts(t *testing.T) {
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		for i, sid := range []string{"ags_1", "ags_1", "ags_1", "ags_2", ""} {
			c := routing.McpToolCall{ID: "call_" + string(rune('a'+i)), At: now, ServerID: "mcp_x", ServerSlug: "x", Tool: "t", UserID: "u1", Outcome: "ok", AgentSessionID: sid}
			if err := s.InsertMcpToolCall(ctx, c); err != nil {
				t.Fatalf("insert call %d: %v", i, err)
			}
		}
		for i, sid := range []string{"ags_2", "ags_2", "ags_3", ""} {
			a := routing.VaultAccess{ID: "vac_" + string(rune('a'+i)), EntryID: "vlt_1", EntryName: "n", AgentSessionID: sid, UserID: "u1", Kind: routing.VaultAccessGitFetch, Outcome: "ok", At: now}
			if err := s.AppendVaultAccess(ctx, a); err != nil {
				t.Fatalf("append access %d: %v", i, err)
			}
		}
		calls, err := s.McpToolCallCountsBySession(ctx, []string{"ags_1", "ags_2", "ags_4", ""})
		if err != nil || !reflect.DeepEqual(calls, map[string]int64{"ags_1": 3, "ags_2": 1}) {
			t.Fatalf("mcp counts = %v, %v; want ags_1:3 ags_2:1 and nothing for the empty id", calls, err)
		}
		acc, err := s.VaultAccessCountsBySession(ctx, []string{"ags_1", "ags_2", "ags_3"})
		if err != nil || !reflect.DeepEqual(acc, map[string]int64{"ags_2": 2, "ags_3": 1}) {
			t.Fatalf("vault counts = %v, %v; want ags_2:2 ags_3:1", acc, err)
		}
		if m, err := s.McpToolCallCountsBySession(ctx, nil); err != nil || m == nil || len(m) != 0 {
			t.Fatalf("no ids = %#v, %v; want empty non-nil", m, err)
		}
		if m, err := s.VaultAccessCountsBySession(ctx, nil); err != nil || m == nil || len(m) != 0 {
			t.Fatalf("no ids = %#v, %v; want empty non-nil", m, err)
		}
	})
}

// TestConformanceWorkloadEnergyByInstances pins the per-instance bucket reader:
// only the asked instance keys, never the container's own (empty key) buckets,
// start in [from, to), ordered by start then instance key.
func TestConformanceWorkloadEnergyByInstances(t *testing.T) {
	m0 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		add := func(key string, at time.Time, cpu float64) {
			t.Helper()
			if err := s.AddWorkloadEnergyCPU(ctx, routing.WorkloadEnergyBucket{ContainerID: "wc_a", InstanceKey: key, ServerID: "srv", BucketStart: at, CPUSeconds: cpu, HostBusySeconds: 9}); err != nil {
				t.Fatal(err)
			}
		}
		add("", m0, 1)
		add("k1", m0, 2)
		add("k1", m0.Add(time.Minute), 3)
		add("k1", m0.Add(2*time.Minute), 4)
		add("k2", m0, 5)
		add("k3", m0, 6)
		got, err := s.WorkloadEnergyByInstances(ctx, []string{"k1", "k2", ""}, m0, m0.Add(2*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		type kb struct {
			key string
			cpu float64
		}
		var have []kb
		for _, b := range got {
			have = append(have, kb{b.InstanceKey, b.CPUSeconds})
		}
		if want := []kb{{"k1", 2}, {"k2", 5}, {"k1", 3}}; !reflect.DeepEqual(have, want) {
			t.Fatalf("buckets = %v, want %v", have, want)
		}
		if got, err := s.WorkloadEnergyByInstances(ctx, nil, m0, m0.Add(time.Hour)); err != nil || got == nil || len(got) != 0 {
			t.Fatalf("no keys = %#v, %v; want empty non-nil", got, err)
		}
	})
}
