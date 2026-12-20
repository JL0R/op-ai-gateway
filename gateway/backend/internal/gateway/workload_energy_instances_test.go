// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"testing"
	"time"
)

// agentCaps is a workload block with one agent parent (no container of its
// own: no Docker id, no CPU) and its instances, (key, cumulative CPU seconds)
// pairs.
func agentCaps(hostBusyS float64, instances ...any) *portal.WorkloadCaps {
	c := &portal.WorkloadCaps{HostCPUBusyNanos: uint64(hostBusyS * 1e9)}
	parent := portal.WorkloadContainerStatus{ID: "wc_agent", State: "stopped"}
	for i := 0; i+2 <= len(instances); i += 2 {
		parent.Instances = append(parent.Instances, portal.WorkloadInstanceStatus{
			Key: instances[i].(string), State: "running", CPUNanos: uint64(instances[i+1].(float64) * 1e9),
		})
	}
	c.Containers = []portal.WorkloadContainerStatus{parent}
	return c
}

func instanceBucket(t *testing.T, routes routing.Store, serverID, containerID, key string, start time.Time) routing.WorkloadEnergyBucket {
	t.Helper()
	bs, err := routes.WorkloadEnergyBuckets(context.Background(), serverID, start, start.Add(time.Minute))
	if err != nil {
		t.Fatalf("buckets: %v", err)
	}
	for _, b := range bs {
		if b.ContainerID == containerID && b.InstanceKey == key {
			return b
		}
	}
	t.Fatalf("no bucket %s/%q@%v in %+v", containerID, key, start, bs)
	return routing.WorkloadEnergyBucket{}
}

// TestWorkloadEnergyPerInstanceBuckets: a sample whose agent parent reports
// two instances writes one bucket per instance with its key (and none for the
// parent, which has no CPU of its own), and the container's total is the sum
// of the instances' buckets.
func TestWorkloadEnergyPerInstanceBuckets(t *testing.T) {
	routes := routing.NewMemoryStore()
	srv := &Server{Routes: routes, EnergyIdle: newIdleTracker(time.Hour)}
	ctx := context.Background()
	server := routing.AIServer{ID: "srv_w", Name: "Worker"}
	t0 := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	samples := []struct {
		at   time.Duration
		busy float64
		k1   float64
		k2   float64
	}{{0, 100, 10, 20}, {10 * time.Second, 110, 14, 21}, {20 * time.Second, 120, 16, 25}, {65 * time.Second, 165, 16, 25}}
	for _, s := range samples {
		srv.noteWorkloadCPU(ctx, server, agentCaps(s.busy, "k1", s.k1, "k2", s.k2), t0.Add(s.at))
	}
	bs, err := routes.WorkloadEnergyBuckets(ctx, "srv_w", t0, t0.Add(time.Minute))
	if err != nil || len(bs) != 2 {
		t.Fatalf("buckets = %+v, %v; want one per instance and none for the parent", bs, err)
	}
	k1 := instanceBucket(t, routes, "srv_w", "wc_agent", "k1", t0)
	k2 := instanceBucket(t, routes, "srv_w", "wc_agent", "k2", t0)
	if !almostEqual(k1.CPUSeconds, 6, 1e-9) || !almostEqual(k2.CPUSeconds, 5, 1e-9) || !almostEqual(k1.HostBusySeconds, 60, 1e-9) {
		t.Fatalf("buckets = %+v / %+v, want 6 s and 5 s of 60 s", k1, k2)
	}
	daily, err := routes.WorkloadEnergyDaily(ctx, "wc_agent", t0.Truncate(24*time.Hour), t0.Add(24*time.Hour))
	if err != nil || len(daily) != 1 || !almostEqual(daily[0].CPUSeconds, 11, 1e-9) {
		t.Fatalf("daily = %+v, %v; want the container total 11 s = 6 + 5", daily, err)
	}
}

// An instance's counter that went backwards (the instance was restarted) or
// that vanished from the sample starts a new series: no negative delta, and a
// reappearing key does not bridge the gap.
func TestCPUAccumulatorInstanceSeries(t *testing.T) {
	var a workloadCPUAccumulator
	t0 := time.Date(2026, 12, 18, 10, 0, 5, 0, time.UTC)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	sums := func(ds []workloadCPUDelta) map[string]float64 {
		out := map[string]float64{}
		for _, d := range ds {
			if d.CPUSeconds < 0 {
				t.Fatalf("negative delta %+v", d)
			}
			out[d.InstanceKey] += d.CPUSeconds
		}
		return out
	}
	a.observe("srv", agentCaps(100, "k1", 10.0), at(0))
	if got := sums(a.observe("srv", agentCaps(110, "k1", 12.0), at(10))); got["k1"] != 2 || len(got) != 1 {
		t.Fatalf("normal = %v", got)
	}
	if got := sums(a.observe("srv", agentCaps(120, "k1", 0.5), at(20))); len(got) != 0 {
		t.Fatalf("restart = %v, want no delta", got)
	}
	if got := sums(a.observe("srv", agentCaps(130, "k1", 1.5), at(30))); got["k1"] != 1 {
		t.Fatalf("after restart = %v", got)
	}
	a.observe("srv", agentCaps(140), at(40)) // k1 left the sample
	if got := sums(a.observe("srv", agentCaps(150, "k1", 9.0), at(50))); len(got) != 0 {
		t.Fatalf("reappeared = %v, want a fresh series", got)
	}
}

// Instance buckets are priced one by one like container buckets: each keeps
// its own key, and pricing one does not stamp another.
func TestWorkloadEnergyPricesInstanceBuckets(t *testing.T) {
	f := newEnergyFixture(t, 0, 0)
	ctx := context.Background()
	f.createServer("srv_w", routing.AIServer{Name: "Worker", EstimatedWatts: 120})
	now := time.Date(2026, 12, 18, 12, 0, 30, 0, time.UTC)
	old := now.Add(-10 * time.Minute).Truncate(time.Minute)
	for _, b := range []routing.WorkloadEnergyBucket{
		{ContainerID: "wc_agent", InstanceKey: "k1", ServerID: "srv_w", BucketStart: old, CPUSeconds: 30, HostBusySeconds: 60},
		{ContainerID: "wc_agent", InstanceKey: "k2", ServerID: "srv_w", BucketStart: old, CPUSeconds: 15, HostBusySeconds: 60},
	} {
		if err := f.routes.AddWorkloadEnergyCPU(ctx, b); err != nil {
			t.Fatalf("add: %v", err)
		}
	}
	f.srv.reconcileEnergyOnce(ctx, now)
	k1 := instanceBucket(t, f.routes, "srv_w", "wc_agent", "k1", old)
	k2 := instanceBucket(t, f.routes, "srv_w", "wc_agent", "k2", old)
	if k1.EnergySource != routing.WorkloadEnergyEstimated || !almostEqual(k1.EnergyWh, 1, 1e-9) || !almostEqual(k2.EnergyWh, 0.5, 1e-9) {
		t.Fatalf("k1 = %+v, k2 = %+v; want 1 Wh and 0.5 Wh, estimated", k1, k2)
	}
}
