// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"errors"
	"fmt"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"testing"
	"time"
)

// cpuCaps builds a workload block: host busy seconds and, per container,
// (docker id, cumulative CPU seconds), all running.
func cpuCaps(hostBusyS float64, containers ...any) *portal.WorkloadCaps {
	c := &portal.WorkloadCaps{HostCPUBusyNanos: uint64(hostBusyS * 1e9)}
	for i := 0; i+3 <= len(containers); i += 3 {
		c.Containers = append(c.Containers, portal.WorkloadContainerStatus{
			ID: containers[i].(string), State: "running", DockerID: containers[i+1].(string),
			CPUNanos: uint64(containers[i+2].(float64) * 1e9),
		})
	}
	return c
}

// deltaSums sums the accumulator's deltas per container and minute.
func deltaSums(ds []workloadCPUDelta) map[string][2]float64 {
	out := map[string][2]float64{}
	for _, d := range ds {
		k := d.ContainerID + "@" + d.BucketStart.Format("15:04")
		v := out[k]
		v[0] += d.CPUSeconds
		v[1] += d.HostBusySeconds
		out[k] = v
	}
	return out
}

func assertDeltas(t *testing.T, label string, got []workloadCPUDelta, want map[string][2]float64) {
	t.Helper()
	for _, d := range got {
		if d.CPUSeconds < 0 || d.HostBusySeconds < 0 {
			t.Fatalf("%s: negative delta %+v", label, d)
		}
	}
	sums := deltaSums(got)
	if len(sums) != len(want) {
		t.Fatalf("%s: deltas = %v, want %v", label, sums, want)
	}
	for k, w := range want {
		g, ok := sums[k]
		if !ok || !almostEqual(g[0], w[0], 1e-9) || !almostEqual(g[1], w[1], 1e-9) {
			t.Fatalf("%s: deltas = %v, want %v", label, sums, want)
		}
	}
}

// Review focus: a new Docker id, a decreasing counter and a gap over five
// minutes each start a new series -- no delta, never a negative or an inflated
// one -- and the series continues normally after each.
func TestCPUAccumulatorCounterResetAndGaps(t *testing.T) {
	var a workloadCPUAccumulator
	t0 := time.Date(2026, 12, 18, 10, 0, 5, 0, time.UTC)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }

	assertDeltas(t, "first reading", a.observe("srv", cpuCaps(100, "wc_a", "d1", 10.0), at(0)), nil)
	assertDeltas(t, "normal", a.observe("srv", cpuCaps(110, "wc_a", "d1", 12.0), at(10)),
		map[string][2]float64{"wc_a@10:00": {2, 10}})
	assertDeltas(t, "new docker id", a.observe("srv", cpuCaps(120, "wc_a", "d2", 0.5), at(20)), nil)
	assertDeltas(t, "after new id", a.observe("srv", cpuCaps(130, "wc_a", "d2", 1.5), at(30)),
		map[string][2]float64{"wc_a@10:00": {1, 10}})
	assertDeltas(t, "decreasing counter", a.observe("srv", cpuCaps(140, "wc_a", "d2", 0.2), at(40)), nil)
	assertDeltas(t, "after decrease", a.observe("srv", cpuCaps(150, "wc_a", "d2", 0.7), at(50)),
		map[string][2]float64{"wc_a@10:00": {0.5, 10}})
	// Six minutes later: both counters grew a lot, but the gap breaks the
	// series, so none of it is attributed.
	assertDeltas(t, "six-minute gap", a.observe("srv", cpuCaps(500, "wc_a", "d2", 200.0), at(50+360)), nil)
	assertDeltas(t, "after gap", a.observe("srv", cpuCaps(505, "wc_a", "d2", 201.0), at(50+365)),
		map[string][2]float64{"wc_a@10:06": {1, 5}})
	// A host counter that went backwards gives no host busy time, and CPU
	// time without host busy coverage is dropped (it would inflate the share).
	assertDeltas(t, "host decrease", a.observe("srv", cpuCaps(10, "wc_a", "d2", 202.0), at(50+370)), nil)
	// A reading at or before the last one (a clock step back) is dropped
	// without replacing the stored readings: the next reading continues from
	// the last good one.
	assertDeltas(t, "time step back", a.observe("srv", cpuCaps(20, "wc_a", "d2", 203.0), at(50+360)), nil)
	assertDeltas(t, "after step back", a.observe("srv", cpuCaps(30, "wc_a", "d2", 204.0), at(50+380)),
		map[string][2]float64{"wc_a@10:07": {2, 20}})
	// A container that left the sample starts over when it returns.
	assertDeltas(t, "container gone", a.observe("srv", cpuCaps(40), at(50+390)), nil)
	assertDeltas(t, "container back", a.observe("srv", cpuCaps(50, "wc_a", "d2", 210.0), at(50+400)), nil)
	// No docker id or no counter (0 = no reading) is no series at all.
	assertDeltas(t, "no docker id", a.observe("srv", cpuCaps(60, "wc_a", "", 211.0), at(50+410)), nil)
	assertDeltas(t, "no docker id again", a.observe("srv", cpuCaps(70, "wc_a", "", 212.0), at(50+420)), nil)
}

// Readings delivered out of order: an older one is dropped and the series
// continues from the newest reading, except that an older reading with a new
// Docker id still starts the new container's series; CPU time is counted only
// where the host's busy time covers it.
func TestCPUAccumulatorDropsOutOfOrderReadings(t *testing.T) {
	var a workloadCPUAccumulator
	t0 := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	host := func(s int) float64 { return float64(100 + s) } // one core busy

	assertDeltas(t, "t+10", a.observe("srv", cpuCaps(host(10), "wc_a", "d1", 10.0), at(10)), nil)
	assertDeltas(t, "t+5 late", a.observe("srv", cpuCaps(host(5), "wc_a", "d1", 9.5), at(5)), nil)
	assertDeltas(t, "t+20", a.observe("srv", cpuCaps(host(20), "wc_a", "d1", 12.0), at(20)),
		map[string][2]float64{"wc_a@10:00": {2, 10}})
	assertDeltas(t, "t+30", a.observe("srv", cpuCaps(host(30), "wc_a", "d1", 13.0), at(30)),
		map[string][2]float64{"wc_a@10:00": {1, 10}})
	// A late reading of a restarted container (new Docker id): the series
	// resets to it; the host's late reading is dropped.
	assertDeltas(t, "t+25 new id", a.observe("srv", cpuCaps(host(25), "wc_a", "d2", 1.0), at(25)), nil)
	// d2 grew 2 s over [t+25, t+35], but the host's busy time is known only
	// over [t+30, t+35]: half of it counts.
	assertDeltas(t, "t+35", a.observe("srv", cpuCaps(host(35), "wc_a", "d2", 3.0), at(35)),
		map[string][2]float64{"wc_a@10:00": {1, 5}})
}

// warnDue limits a server's persistent write-failure warning to one a minute.
func TestWorkloadEnergyWarnRateLimited(t *testing.T) {
	var a workloadCPUAccumulator
	t0 := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	if !a.warnDue("srv", t0) || a.warnDue("srv", t0.Add(30*time.Second)) || !a.warnDue("other", t0) || !a.warnDue("srv", t0.Add(time.Minute)) {
		t.Fatal("warnDue is not once a minute per server")
	}
}

// A delta spanning minute boundaries is split by time proportion, the host's
// busy time over the same interval alongside.
func TestCPUAccumulatorSplitsAcrossMinutes(t *testing.T) {
	var a workloadCPUAccumulator
	t0 := time.Date(2026, 12, 18, 10, 0, 50, 0, time.UTC)
	a.observe("srv", cpuCaps(1000, "wc_a", "d1", 1.0, "wc_b", "d9", 1.0), t0)
	// 20 s from 10:00:50 to 10:01:10: half in each minute.
	assertDeltas(t, "two minutes", a.observe("srv", cpuCaps(1020, "wc_a", "d1", 5.0, "wc_b", "d9", 3.0), t0.Add(20*time.Second)),
		map[string][2]float64{"wc_a@10:00": {2, 10}, "wc_a@10:01": {2, 10}, "wc_b@10:00": {1, 10}, "wc_b@10:01": {1, 10}})
	// 150 s from 10:01:10 to 10:03:40: 50 s, 60 s and 40 s.
	assertDeltas(t, "three minutes", a.observe("srv", cpuCaps(1320, "wc_a", "d1", 20.0, "wc_b", "d9", 3.0), t0.Add(170*time.Second)),
		map[string][2]float64{
			"wc_a@10:01": {5, 100}, "wc_a@10:02": {6, 120}, "wc_a@10:03": {4, 80},
			// wc_b was idle but running: its buckets still carry the host's
			// busy time, the divisor of its share.
			"wc_b@10:01": {0, 100}, "wc_b@10:02": {0, 120}, "wc_b@10:03": {0, 80},
		})
}

// constSamples returns samples every second over [from, to], each set by fill.
func constSamples(from, to time.Time, fill func(*routing.TelemetrySample)) []routing.TelemetrySample {
	var out []routing.TelemetrySample
	for at := from; !at.After(to); at = at.Add(time.Second) {
		s := routing.TelemetrySample{ReportedAt: at}
		fill(&s)
		out = append(out, s)
	}
	return out
}

var priceMinute = time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)

func minuteSamples(fill func(*routing.TelemetrySample)) []routing.TelemetrySample {
	return constSamples(priceMinute.Add(-time.Second), priceMinute.Add(61*time.Second), fill)
}

func priceBucket(cpu, busy float64) routing.WorkloadEnergyBucket {
	return routing.WorkloadEnergyBucket{ContainerID: "wc_a", ServerID: "srv", BucketStart: priceMinute, CPUSeconds: cpu, HostBusySeconds: busy}
}

func TestPriceBucketMeasuredUsesCPUPackage(t *testing.T) {
	samples := minuteSamples(func(s *routing.TelemetrySample) {
		s.CPUPowerW, s.SystemPowerW = fptr(100), fptr(300)
		s.GPUs = []routing.GPUSample{{PowerW: 250}}
	})
	// share 30/60 = 0.5; 0.5 * 100 W * PUE 1.5 * 60 s = 1.25 Wh.
	wh, marginal, source := priceWorkloadEnergyBucket(priceBucket(30, 60), samples, ServerEnergyConfig{Pue: 1.5, EstimatedWatts: 999}, 0, 2)
	if source != routing.WorkloadEnergyMeasured || !almostEqual(wh, 1.25, 1e-9) || !almostEqual(marginal, 1.25, 1e-9) {
		t.Fatalf("got %v / %v / %q, want 1.25 / 1.25 / measured", wh, marginal, source)
	}
	// A coverage gap over maxSampleGap is no measurement: Tier 2 prices it.
	gappy := append(append([]routing.TelemetrySample(nil), samples[:20]...), samples[25:]...)
	wh, _, source = priceWorkloadEnergyBucket(priceBucket(30, 60), gappy, ServerEnergyConfig{Pue: 1.5, EstimatedWatts: 120}, 0, 0)
	if source != routing.WorkloadEnergyEstimated || !almostEqual(wh, 0.5*120*1.5/60, 1e-9) {
		t.Fatalf("gap: got %v / %q, want estimated", wh, source)
	}
}

func TestPriceBucketFallsBackToSystemWatts(t *testing.T) {
	samples := minuteSamples(func(s *routing.TelemetrySample) {
		s.SystemPowerW = fptr(200)
		s.GPUs = []routing.GPUSample{{PowerW: 250}}
	})
	// The system PUE default applies when the server has none: 0.5 * 200 W *
	// 1.5 * 60 s = 2.5 Wh.
	wh, _, source := priceWorkloadEnergyBucket(priceBucket(30, 60), samples, ServerEnergyConfig{}, 0, 1.5)
	if source != routing.WorkloadEnergyMeasured || !almostEqual(wh, 2.5, 1e-9) {
		t.Fatalf("got %v / %q, want 2.5 / measured", wh, source)
	}
	// Samples without CPU package or system watts (GPU only) are no
	// measurement of the CPU's power.
	gpuOnly := minuteSamples(func(s *routing.TelemetrySample) { s.GPUs = []routing.GPUSample{{PowerW: 250}} })
	if _, _, source := priceWorkloadEnergyBucket(priceBucket(30, 60), gpuOnly, ServerEnergyConfig{}, 0, 1.5); source != routing.WorkloadEnergyUnpriced {
		t.Fatalf("gpu-only source = %q, want unpriced", source)
	}
}

// The basis is picked per bucket and never mixed: CPU package watts only when
// every sample covering the minute has them, else system watts when every one
// has those. A sample with neither reading is a hole in the coverage, not 0 W.
func TestPriceBucketPartialRAPLDropout(t *testing.T) {
	samples := minuteSamples(func(s *routing.TelemetrySample) { s.CPUPowerW, s.SystemPowerW = fptr(100), fptr(300) })
	dropout := append([]routing.TelemetrySample(nil), samples...)
	for i := 10; i < 20; i++ {
		dropout[i].CPUPowerW = nil
	}
	// Ten samples without RAPL: the whole minute reads system watts,
	// 0.5 * 300 W * 60 s = 2.5 Wh (a per-sample mix would give 1.0833).
	wh, _, source := priceWorkloadEnergyBucket(priceBucket(30, 60), dropout, ServerEnergyConfig{Pue: 1}, 0, 0)
	if source != routing.WorkloadEnergyMeasured || !almostEqual(wh, 2.5, 1e-9) {
		t.Fatalf("dropout: got %v / %q, want 2.5 / measured", wh, source)
	}
	// One sample with neither reading: a 2 s hole is still covered, and the
	// remaining samples all have RAPL.
	one := append([]routing.TelemetrySample(nil), samples...)
	one[30].CPUPowerW, one[30].SystemPowerW = nil, nil
	wh, _, source = priceWorkloadEnergyBucket(priceBucket(30, 60), one, ServerEnergyConfig{Pue: 1}, 0, 0)
	if source != routing.WorkloadEnergyMeasured || !almostEqual(wh, 5.0/6, 1e-9) {
		t.Fatalf("one hole: got %v / %q, want 0.8333 / measured", wh, source)
	}
	// Five samples with neither: a 6 s hole breaks the coverage.
	hole := append([]routing.TelemetrySample(nil), samples...)
	for i := 10; i < 15; i++ {
		hole[i].CPUPowerW, hole[i].SystemPowerW = nil, nil
		hole[i].GPUs = []routing.GPUSample{{PowerW: 250}}
	}
	if _, _, source := priceWorkloadEnergyBucket(priceBucket(30, 60), hole, ServerEnergyConfig{Pue: 1, EstimatedWatts: 60}, 0, 0); source != routing.WorkloadEnergyEstimated {
		t.Fatalf("hole: source = %q, want estimated", source)
	}
	// Half the samples with only RAPL, half with only system watts: no single
	// basis covers the minute.
	mixed := append([]routing.TelemetrySample(nil), samples...)
	for i := range mixed {
		if i%2 == 0 {
			mixed[i].SystemPowerW = nil
		} else {
			mixed[i].CPUPowerW = nil
		}
	}
	if _, _, source := priceWorkloadEnergyBucket(priceBucket(30, 60), mixed, ServerEnergyConfig{Pue: 1}, 0, 0); source != routing.WorkloadEnergyUnpriced {
		t.Fatalf("mixed: source = %q, want unpriced", source)
	}
}

func TestPriceBucketEstimated(t *testing.T) {
	// share 15/60 = 0.25; 0.25 * 120 W * PUE 1.2 * 60 s = 0.6 Wh.
	wh, marginal, source := priceWorkloadEnergyBucket(priceBucket(15, 60), nil, ServerEnergyConfig{EstimatedWatts: 120}, 0, 1.2)
	if source != routing.WorkloadEnergyEstimated || !almostEqual(wh, 0.6, 1e-9) || !almostEqual(marginal, 0.6, 1e-9) {
		t.Fatalf("got %v / %v / %q, want 0.6 / 0.6 / estimated", wh, marginal, source)
	}
	// The share is clamped to 1.
	wh, _, _ = priceWorkloadEnergyBucket(priceBucket(90, 60), nil, ServerEnergyConfig{EstimatedWatts: 120}, 0, 1)
	if !almostEqual(wh, 2, 1e-9) {
		t.Fatalf("clamped share wh = %v, want 2", wh)
	}
	if _, _, source := priceWorkloadEnergyBucket(priceBucket(15, 60), nil, ServerEnergyConfig{}, 0, 1.2); source != routing.WorkloadEnergyUnpriced {
		t.Fatalf("no config source = %q, want unpriced", source)
	}
}

// The marginal figure uses the AI engine's basis: share × the integral of
// max(0, PUE-scaled whole-server power − idle), the idle draw taken as it is
// (it is already PUE-scaled where it is observed), clamped to the total.
func TestPriceBucketMarginalSubtractsIdle(t *testing.T) {
	samples := minuteSamples(func(s *routing.TelemetrySample) { s.CPUPowerW = fptr(100) })
	// share 0.5: 0.5 * 100 W * 60 s = 5/6 Wh; marginal 0.5 * (100 - 40) W *
	// 60 s = 0.5 Wh.
	wh, marginal, _ := priceWorkloadEnergyBucket(priceBucket(30, 60), samples, ServerEnergyConfig{Pue: 1}, 40, 0)
	if !almostEqual(wh, 5.0/6, 1e-9) || !almostEqual(marginal, 0.5, 1e-9) {
		t.Fatalf("measured: got %v / %v, want 0.8333 / 0.5", wh, marginal)
	}
	// PUE 2: the power doubles, the idle does not (no second PUE on it):
	// 0.5 * (200 - 40) W * 60 s = 4/3 Wh, not 0.5 * (200 - 80) W * 60 s = 1.
	wh, marginal, _ = priceWorkloadEnergyBucket(priceBucket(30, 60), samples, ServerEnergyConfig{Pue: 2}, 40, 0)
	if !almostEqual(wh, 10.0/6, 1e-9) || !almostEqual(marginal, 4.0/3, 1e-9) {
		t.Fatalf("measured pue 2: got %v / %v, want 1.6667 / 1.3333", wh, marginal)
	}
	// The marginal reads the whole-server power (system watts here) like the
	// AI engine, while the total reads the CPU package: 0.5 * (300 - 250) W *
	// 60 s = 5/12 Wh under a 5/6 Wh total.
	both := minuteSamples(func(s *routing.TelemetrySample) { s.CPUPowerW, s.SystemPowerW = fptr(100), fptr(300) })
	wh, marginal, _ = priceWorkloadEnergyBucket(priceBucket(30, 60), both, ServerEnergyConfig{Pue: 1}, 250, 0)
	if !almostEqual(wh, 5.0/6, 1e-9) || !almostEqual(marginal, 5.0/12, 1e-9) {
		t.Fatalf("measured system basis: got %v / %v, want 0.8333 / 0.4167", wh, marginal)
	}
	// Clamped to the total: 0.5 * (300 - 50) W * 60 s = 25/12 Wh exceeds it.
	wh, marginal, _ = priceWorkloadEnergyBucket(priceBucket(30, 60), both, ServerEnergyConfig{Pue: 1}, 50, 0)
	if !almostEqual(marginal, wh, 1e-12) || !almostEqual(wh, 5.0/6, 1e-9) {
		t.Fatalf("clamp: got %v / %v, want marginal == total 0.8333", wh, marginal)
	}
	// Estimated: 0.5 * 120 W * 60 s = 1 Wh, marginal 0.5 * (120 - 60) W * 60 s.
	_, marginal, _ = priceWorkloadEnergyBucket(priceBucket(30, 60), nil, ServerEnergyConfig{EstimatedWatts: 120}, 60, 1)
	if !almostEqual(marginal, 0.5, 1e-9) {
		t.Fatalf("estimated marginal = %v, want 0.5", marginal)
	}
	// Estimated with PUE 2: 0.5 * (240 - 60) W * 60 s = 1.5 Wh, the idle
	// again not PUE-scaled.
	wh, marginal, _ = priceWorkloadEnergyBucket(priceBucket(30, 60), nil, ServerEnergyConfig{EstimatedWatts: 120, Pue: 2}, 60, 1)
	if !almostEqual(wh, 2, 1e-9) || !almostEqual(marginal, 1.5, 1e-9) {
		t.Fatalf("estimated pue 2: got %v / %v, want 2 / 1.5", wh, marginal)
	}
	// Floored at 0 when the idle exceeds the power.
	wh, marginal, _ = priceWorkloadEnergyBucket(priceBucket(30, 60), samples, ServerEnergyConfig{Pue: 1}, 500, 0)
	if marginal != 0 || wh <= 0 {
		t.Fatalf("floor: got %v / %v, want >0 / 0", wh, marginal)
	}
}

// Review focus: no host busy time means share 0, so 0 Wh -- never a division
// by zero or a whole-host attribution.
func TestPriceBucketZeroHostBusy(t *testing.T) {
	samples := minuteSamples(func(s *routing.TelemetrySample) { s.CPUPowerW = fptr(100) })
	wh, marginal, source := priceWorkloadEnergyBucket(priceBucket(30, 0), samples, ServerEnergyConfig{Pue: 1, EstimatedWatts: 100}, 0, 0)
	if wh != 0 || marginal != 0 || source != routing.WorkloadEnergyMeasured {
		t.Fatalf("got %v / %v / %q, want 0 / 0 / measured", wh, marginal, source)
	}
	wh, marginal, source = priceWorkloadEnergyBucket(priceBucket(30, 0), nil, ServerEnergyConfig{EstimatedWatts: 100}, 0, 1)
	if wh != 0 || marginal != 0 || source != routing.WorkloadEnergyEstimated {
		t.Fatalf("estimated: got %v / %v / %q, want 0 / 0 / estimated", wh, marginal, source)
	}
}

func workloadBucket(t *testing.T, routes routing.Store, serverID, containerID string, start time.Time) routing.WorkloadEnergyBucket {
	t.Helper()
	bs, err := routes.WorkloadEnergyBuckets(context.Background(), serverID, start, start.Add(time.Minute))
	if err != nil {
		t.Fatalf("buckets: %v", err)
	}
	for _, b := range bs {
		if b.ContainerID == containerID {
			return b
		}
	}
	t.Fatalf("no bucket %s@%v in %+v", containerID, start, bs)
	return routing.WorkloadEnergyBucket{}
}

// An unpriceable bucket stays unpriced (empty source) while it is inside the
// backfill window, so configuration that appears later still prices it; once
// the window has passed it is stamped unpriced with 0 Wh. A minute that has
// not ended plus the settle delay is not priced at all.
func TestPriceBucketUnpricedRetriedThenStamped(t *testing.T) {
	f := newEnergyFixture(t, 0, 0)
	ctx := context.Background()
	f.createServer("srv_late", routing.AIServer{Name: "Late config"})
	f.createServer("srv_never", routing.AIServer{Name: "Never"})
	now := time.Date(2026, 12, 18, 12, 0, 30, 0, time.UTC)
	old := now.Add(-10 * time.Minute).Truncate(time.Minute)
	current := now.Truncate(time.Minute)
	for _, b := range []routing.WorkloadEnergyBucket{
		{ContainerID: "wc_late", ServerID: "srv_late", BucketStart: old, CPUSeconds: 30, HostBusySeconds: 60},
		{ContainerID: "wc_never", ServerID: "srv_never", BucketStart: old, CPUSeconds: 30, HostBusySeconds: 60},
		{ContainerID: "wc_late", ServerID: "srv_late", BucketStart: current, CPUSeconds: 30, HostBusySeconds: 60},
	} {
		if err := f.routes.AddWorkloadEnergyCPU(ctx, b); err != nil {
			t.Fatalf("add: %v", err)
		}
	}

	f.srv.reconcileEnergyOnce(ctx, now)
	for _, id := range []string{"wc_late", "wc_never"} {
		if b := workloadBucket(t, f.routes, map[string]string{"wc_late": "srv_late", "wc_never": "srv_never"}[id], id, old); b.EnergySource != "" {
			t.Fatalf("%s inside the window = %+v, want still unpriced (empty source)", id, b)
		}
	}

	// Configuration appears: the retry prices the bucket.
	srv, _ := f.routes.AIServerByID(ctx, "srv_late")
	srv.EstimatedWatts = 120
	if err := f.routes.UpdateAIServer(ctx, srv); err != nil {
		t.Fatalf("update server: %v", err)
	}
	f.srv.reconcileEnergyOnce(ctx, now)
	if b := workloadBucket(t, f.routes, "srv_late", "wc_late", old); b.EnergySource != routing.WorkloadEnergyEstimated || !almostEqual(b.EnergyWh, 1, 1e-9) {
		t.Fatalf("after config = %+v, want estimated 1 Wh", b)
	}
	if b := workloadBucket(t, f.routes, "srv_late", "wc_late", current); b.EnergySource != "" {
		t.Fatalf("current minute = %+v, want not priced before it ended plus the settle delay", b)
	}

	// Past the backfill window the unpriceable bucket is stamped.
	f.srv.reconcileEnergyOnce(ctx, now.Add(defaultEnergyBackfillWindow+time.Hour))
	if b := workloadBucket(t, f.routes, "srv_never", "wc_never", old); b.EnergySource != routing.WorkloadEnergyUnpriced || b.EnergyWh != 0 || b.EnergyMarginalWh != 0 {
		t.Fatalf("after the window = %+v, want stamped unpriced with 0 Wh", b)
	}
}

// Buckets of a server that no longer exists can never be priced: they are
// stamped unpriced right away instead of being retried for the whole window.
func TestWorkloadEnergyDeletedServerStampedUnpriced(t *testing.T) {
	f := newEnergyFixture(t, 0, 0)
	ctx := context.Background()
	now := time.Date(2026, 12, 18, 12, 0, 30, 0, time.UTC)
	old := now.Add(-10 * time.Minute).Truncate(time.Minute)
	if err := f.routes.AddWorkloadEnergyCPU(ctx, routing.WorkloadEnergyBucket{
		ContainerID: "wc_a", ServerID: "srv_gone", BucketStart: old, CPUSeconds: 1, HostBusySeconds: 2,
	}); err != nil {
		t.Fatalf("add: %v", err)
	}
	f.srv.reconcileEnergyOnce(ctx, now)
	if b := workloadBucket(t, f.routes, "srv_gone", "wc_a", old); b.EnergySource != routing.WorkloadEnergyUnpriced {
		t.Fatalf("bucket = %+v, want unpriced", b)
	}
}

// The reconciler prices a bucket from the stored telemetry: the CPU package
// watts with the server's PUE, and the marginal figure off the operator's
// idle watts.
func TestWorkloadEnergyReconcileMeasured(t *testing.T) {
	f := newEnergyFixture(t, 0, 0)
	ctx := context.Background()
	f.createServer("srv_w", routing.AIServer{Name: "Worker", Pue: 1.2, IdleWatts: 20})
	now := time.Date(2026, 12, 18, 12, 0, 30, 0, time.UTC)
	minute := now.Add(-5 * time.Minute).Truncate(time.Minute)
	for _, s := range constSamples(minute.Add(-time.Second), minute.Add(61*time.Second), func(s *routing.TelemetrySample) {
		s.CPUPowerW = fptr(80)
	}) {
		f.insertSample("srv_w", s)
	}
	if err := f.routes.AddWorkloadEnergyCPU(ctx, routing.WorkloadEnergyBucket{
		ContainerID: "wc_a", ServerID: "srv_w", BucketStart: minute, CPUSeconds: 45, HostBusySeconds: 60,
	}); err != nil {
		t.Fatalf("add: %v", err)
	}
	f.srv.reconcileEnergyOnce(ctx, now)
	b := workloadBucket(t, f.routes, "srv_w", "wc_a", minute)
	wantWh := 0.75 * 80 * 1.2 / 60
	wantMarginal := 0.75 * (80*1.2 - 20) / 60
	if b.EnergySource != routing.WorkloadEnergyMeasured || !almostEqual(b.EnergyWh, wantWh, 1e-9) || !almostEqual(b.EnergyMarginalWh, wantMarginal, 1e-9) {
		t.Fatalf("bucket = %+v, want measured %v / %v", b, wantWh, wantMarginal)
	}
}

// Many unpriceable buckets inside the window never starve a priceable one:
// the reconciler walks the window across passes.
func TestWorkloadEnergyReconcileReachesPastUnpriceableBacklog(t *testing.T) {
	f := newEnergyFixture(t, 0, 0)
	ctx := context.Background()
	f.createServer("srv_never", routing.AIServer{Name: "Never"})
	f.createServer("srv_est", routing.AIServer{Name: "Estimated", EstimatedWatts: 60})
	now := time.Date(2026, 12, 18, 12, 0, 30, 0, time.UTC)
	start := now.Add(-6 * time.Hour).Truncate(time.Minute)
	backlog := workloadEnergyBatchLimit*workloadEnergyPagesPerPass + 50
	for i := 0; i < backlog; i++ {
		if err := f.routes.AddWorkloadEnergyCPU(ctx, routing.WorkloadEnergyBucket{
			ContainerID: fmt.Sprintf("wc_%04d", i%10), ServerID: "srv_never",
			BucketStart: start.Add(time.Duration(i/10) * time.Minute), CPUSeconds: 1, HostBusySeconds: 2,
		}); err != nil {
			t.Fatalf("add: %v", err)
		}
	}
	late := now.Add(-5 * time.Minute).Truncate(time.Minute)
	if err := f.routes.AddWorkloadEnergyCPU(ctx, routing.WorkloadEnergyBucket{
		ContainerID: "wc_est", ServerID: "srv_est", BucketStart: late, CPUSeconds: 30, HostBusySeconds: 60,
	}); err != nil {
		t.Fatalf("add: %v", err)
	}
	for pass := 0; pass < 3; pass++ {
		f.srv.reconcileEnergyOnce(ctx, now)
	}
	if b := workloadBucket(t, f.routes, "srv_est", "wc_est", late); b.EnergySource != routing.WorkloadEnergyEstimated {
		t.Fatalf("bucket behind the backlog = %+v, want priced", b)
	}
}

// More unpriceable buckets in one minute than a page holds never hide a
// priceable bucket of the same minute: the walk pages by (minute, container).
func TestWorkloadEnergyReconcileReachesPastSameMinuteBacklog(t *testing.T) {
	f := newEnergyFixture(t, 0, 0)
	ctx := context.Background()
	f.createServer("srv_never", routing.AIServer{Name: "Never"})
	f.createServer("srv_est", routing.AIServer{Name: "Estimated", EstimatedWatts: 60})
	now := time.Date(2026, 12, 18, 12, 0, 30, 0, time.UTC)
	minute := now.Add(-30 * time.Minute).Truncate(time.Minute)
	for i := 0; i < workloadEnergyBatchLimit*workloadEnergyPagesPerPass+50; i++ {
		if err := f.routes.AddWorkloadEnergyCPU(ctx, routing.WorkloadEnergyBucket{
			ContainerID: fmt.Sprintf("wc_%04d", i), ServerID: "srv_never", BucketStart: minute, CPUSeconds: 1, HostBusySeconds: 2,
		}); err != nil {
			t.Fatalf("add: %v", err)
		}
	}
	if err := f.routes.AddWorkloadEnergyCPU(ctx, routing.WorkloadEnergyBucket{
		ContainerID: "wc_zzzz", ServerID: "srv_est", BucketStart: minute, CPUSeconds: 30, HostBusySeconds: 60,
	}); err != nil {
		t.Fatalf("add: %v", err)
	}
	for pass := 0; pass < 3; pass++ {
		f.srv.reconcileEnergyOnce(ctx, now)
	}
	if b := workloadBucket(t, f.routes, "srv_est", "wc_zzzz", minute); b.EnergySource != routing.WorkloadEnergyEstimated {
		t.Fatalf("bucket after the same-minute backlog = %+v, want priced", b)
	}
}

// The bucket history keeps the container's and the server's names after the
// definition is deleted, and the deleted container's buckets are still priced.
func TestEnergyHistorySurvivesContainerDelete(t *testing.T) {
	f := newEnergyFixture(t, 0, 0)
	ctx := context.Background()
	f.createServer("srv_w", routing.AIServer{Name: "Worker", EstimatedWatts: 100, Roles: []string{routing.ServerRoleWorkload}})
	t0 := time.Date(2026, 12, 18, 11, 0, 10, 0, time.UTC)
	if err := f.routes.CreateWorkloadContainer(ctx, routing.WorkloadContainer{
		ID: "wc_a", Slug: "alpha", Name: "Alpha", ServerID: "srv_w", Image: "img@sha256:abc", MemoryMB: 64,
		Mode: routing.WorkloadModePinned, CreatedAt: t0, UpdatedAt: t0,
	}); err != nil {
		t.Fatalf("create container: %v", err)
	}
	server, _ := f.routes.AIServerByID(ctx, "srv_w")
	f.srv.noteWorkloadCPU(ctx, server, cpuCaps(100, "wc_a", "d1", 10.0), t0)
	f.srv.noteWorkloadCPU(ctx, server, cpuCaps(110, "wc_a", "d1", 15.0), t0.Add(10*time.Second))
	// 11:01:00 closes 11:00: its bucket is written before the delete.
	f.srv.noteWorkloadCPU(ctx, server, cpuCaps(120, "wc_a", "d1", 20.0), t0.Add(50*time.Second))
	minute := t0.Truncate(time.Minute)
	if b := workloadBucket(t, f.routes, "srv_w", "wc_a", minute); b.ContainerName != "Alpha" {
		t.Fatalf("bucket before the delete = %+v", b)
	}
	if err := f.routes.DeleteWorkloadContainer(ctx, "wc_a"); err != nil {
		t.Fatalf("delete container: %v", err)
	}
	// The agent still reports it until it has removed it.
	f.srv.noteWorkloadCPU(ctx, server, cpuCaps(130, "wc_a", "d1", 22.0), t0.Add(60*time.Second))

	f.srv.reconcileEnergyOnce(ctx, t0.Add(10*time.Minute))
	b := workloadBucket(t, f.routes, "srv_w", "wc_a", minute)
	if b.ContainerName != "Alpha" || b.ServerName != "Worker" || !almostEqual(b.CPUSeconds, 10, 1e-9) || !almostEqual(b.HostBusySeconds, 20, 1e-9) {
		t.Fatalf("bucket after the delete = %+v, want Alpha on Worker with 10 s of 20 s", b)
	}
	if b.EnergySource != routing.WorkloadEnergyEstimated || !almostEqual(b.EnergyWh, 0.5*100/60, 1e-9) {
		t.Fatalf("bucket price = %+v, want estimated", b)
	}
	if late := workloadBucket(t, f.routes, "srv_w", "wc_a", minute.Add(time.Minute)); late.ContainerName != "Alpha" || late.EnergySource != routing.WorkloadEnergyEstimated {
		t.Fatalf("bucket written after the delete = %+v, want the name and a price", late)
	}
	days, err := f.routes.WorkloadEnergyDaily(ctx, "wc_a", minute.Add(-time.Hour), minute.Add(time.Hour))
	if err != nil || len(days) != 1 || days[0].ContainerName != "Alpha" || !almostEqual(days[0].CPUSeconds, 12, 1e-9) {
		t.Fatalf("daily = %+v, %v", days, err)
	}
}

// The telemetry ingest feeds the accumulator from the sample's workload block.
func TestWorkloadEnergyIngestFeedsAccumulator(t *testing.T) {
	srv := NewTestServer()
	ctx := context.Background()
	t0 := time.Now().UTC().Add(-time.Hour).Truncate(time.Minute).Add(5 * time.Second)
	body := func(at time.Time, busy, cpu int64) string {
		return fmt.Sprintf(`{"reported_at":%q,"host":{"cpu_util_pct":10},"workload":{"host_cpu_busy_nanos":%d,`+
			`"containers":[{"id":"wc_a","state":"running","docker_id":"d1","cpu_nanos":%d}]}}`,
			at.Format(time.RFC3339Nano), busy, cpu)
	}
	// The third sample (unchanged counters) crosses the minute's end and
	// flushes the minute's bucket.
	for i, b := range []string{body(t0, 100e9, 10e9), body(t0.Add(10*time.Second), 110e9, 14e9), body(t0.Add(time.Minute), 110e9, 14e9)} {
		req, raw := ingestReq(t, b)
		if err := srv.ingestTelemetrySample(ctx, "mock-host-qwen", req, raw); err != nil {
			t.Fatalf("ingest %d: %v", i, err)
		}
	}
	bs, err := srv.Routes.WorkloadEnergyBuckets(ctx, "mock-host-qwen", t0.Truncate(time.Minute), t0.Truncate(time.Minute).Add(time.Minute))
	if err != nil || len(bs) != 1 || bs[0].ContainerID != "wc_a" || !almostEqual(bs[0].CPUSeconds, 4, 1e-9) || !almostEqual(bs[0].HostBusySeconds, 10, 1e-9) {
		t.Fatalf("buckets = %+v, %v; want wc_a 4 s of 10 s", bs, err)
	}
	if bs[0].ServerName == "" {
		t.Fatalf("bucket server name empty: %+v", bs[0])
	}
}

// countingRoutes counts the bucket writes.
type countingRoutes struct {
	*routing.MemoryStore
	adds int
}

func (c *countingRoutes) AddWorkloadEnergyCPU(ctx context.Context, b routing.WorkloadEnergyBucket) error {
	c.adds++
	return c.MemoryStore.AddWorkloadEnergyCPU(ctx, b)
}

// A minute's deltas are summed in memory and written once per container, when
// a later sample passes the minute's end; the reconciler tick flushes the last
// open minute of a server that stopped reporting.
func TestWorkloadEnergyOneWritePerContainerMinute(t *testing.T) {
	routes := &countingRoutes{MemoryStore: routing.NewMemoryStore()}
	srv := &Server{Routes: routes, EnergyIdle: newIdleTracker(time.Hour)}
	ctx := context.Background()
	server := routing.AIServer{ID: "srv_w", Name: "Worker"}
	t0 := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	for i := 0; i < 12; i++ { // 10:00:00 .. 10:00:55, every 5 s
		srv.noteWorkloadCPU(ctx, server, cpuCaps(float64(100+10*i), "wc_a", "d1", float64(1+i), "wc_b", "d2", float64(1+2*i)), t0.Add(time.Duration(5*i)*time.Second))
	}
	if routes.adds != 0 {
		t.Fatalf("writes inside the minute = %d, want 0", routes.adds)
	}
	srv.noteWorkloadCPU(ctx, server, cpuCaps(220, "wc_a", "d1", 13.0, "wc_b", "d2", 25.0), t0.Add(65*time.Second))
	if routes.adds != 2 {
		t.Fatalf("writes after the boundary = %d, want 2 (one per container)", routes.adds)
	}
	a := workloadBucket(t, routes, "srv_w", "wc_a", t0)
	b := workloadBucket(t, routes, "srv_w", "wc_b", t0)
	// 10:00:00 .. 10:00:55 is 11 deltas, plus 5 of the 10 s to 10:01:05.
	if !almostEqual(a.CPUSeconds, 11.5, 1e-9) || !almostEqual(b.CPUSeconds, 23, 1e-9) || !almostEqual(a.HostBusySeconds, 115, 1e-9) || a.ServerName != "Worker" {
		t.Fatalf("buckets = %+v / %+v, want 11.5 s and 23 s of 115 s", a, b)
	}
	// The server goes quiet: the tick flushes 10:01 once it has ended plus
	// the settle delay (a late sample may still land in it until then).
	srv.reconcileEnergyOnce(ctx, t0.Add(90*time.Second))
	srv.reconcileEnergyOnce(ctx, t0.Add(2*time.Minute+defaultEnergySettleDelay-time.Second))
	if routes.adds != 2 {
		t.Fatalf("writes before 10:01 ended plus the settle delay = %d, want 2", routes.adds)
	}
	srv.reconcileEnergyOnce(ctx, t0.Add(2*time.Minute+defaultEnergySettleDelay))
	if routes.adds != 4 {
		t.Fatalf("writes after the tick = %d, want 4", routes.adds)
	}
	if c := workloadBucket(t, routes, "srv_w", "wc_a", t0.Add(time.Minute)); !almostEqual(c.CPUSeconds, 0.5, 1e-9) {
		t.Fatalf("10:01 bucket = %+v, want 0.5 s", c)
	}
}

// failingBucketRoutes fails every bucket write.
type failingBucketRoutes struct {
	*routing.MemoryStore
}

func (failingBucketRoutes) AddWorkloadEnergyCPU(context.Context, routing.WorkloadEnergyBucket) error {
	return errors.New("store down")
}

// Buckets whose write keeps failing stay pending, but never more than a day
// of a server's minutes: the oldest are dropped beyond that.
func TestWorkloadEnergyPendingCappedOnWriteFailure(t *testing.T) {
	srv := &Server{Routes: failingBucketRoutes{MemoryStore: routing.NewMemoryStore()}}
	ctx := context.Background()
	server := routing.AIServer{ID: "srv_w", Name: "Worker"}
	t0 := time.Date(2026, 12, 18, 0, 0, 30, 0, time.UTC)
	const minutes = 26 * 60
	for i := 0; i <= minutes; i++ {
		srv.noteWorkloadCPU(ctx, server, cpuCaps(float64(100+60*i), "wc_a", "d1", float64(1+30*i)), t0.Add(time.Duration(i)*time.Minute))
	}
	oldest, newest, n := srv.workloadCPU.pendingSpan("srv_w")
	if n == 0 || n > int(workloadPendingMaxAge/time.Minute)+1 {
		t.Fatalf("pending buckets = %d, want at most a day's minutes", n)
	}
	if newest.Sub(oldest) > workloadPendingMaxAge {
		t.Fatalf("pending span = %v .. %v, more than %v", oldest, newest, workloadPendingMaxAge)
	}
}
