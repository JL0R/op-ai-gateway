// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"math"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/usage"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

// wlAIBase is the minute every AI-versus-container fixture starts in.
var wlAIBase = time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

// hostPower inserts one sample per second for serverID over [from, to], each
// set by fill.
func (f *energyFixture) hostPower(serverID string, from, to time.Time, fill func(*routing.TelemetrySample)) {
	f.t.Helper()
	for _, s := range constSamples(from, to, fill) {
		f.insertSample(serverID, s)
	}
}

// addContainerBucket stores one container bucket (unpriced) with its CPU and
// host busy seconds.
func (f *energyFixture) addContainerBucket(serverID, containerID string, start time.Time, cpu, busy float64) {
	f.t.Helper()
	if err := f.routes.AddWorkloadEnergyCPU(context.Background(), routing.WorkloadEnergyBucket{
		ContainerID: containerID, ServerID: serverID, BucketStart: start, CPUSeconds: cpu, HostBusySeconds: busy,
	}); err != nil {
		f.t.Fatalf("add bucket: %v", err)
	}
}

// containerWhInWindow is the energy of serverID's priced buckets inside
// [start, end), each bucket's Wh spread evenly over its minute.
func (f *energyFixture) containerWhInWindow(serverID string, start, end time.Time) float64 {
	f.t.Helper()
	bs, err := f.routes.WorkloadEnergyBuckets(context.Background(), serverID, start.Truncate(time.Minute), end)
	if err != nil {
		f.t.Fatalf("buckets: %v", err)
	}
	var wh float64
	for _, b := range bs {
		if b.EnergySource != routing.WorkloadEnergyMeasured && b.EnergySource != routing.WorkloadEnergyEstimated {
			f.t.Fatalf("bucket not priced: %+v", b)
		}
		wh += b.EnergyWh * overlapSeconds(b.BucketStart, b.BucketStart.Add(time.Minute), start, end) / 60
	}
	return wh
}

// countingTelemetryRoutes counts the telemetry and container bucket reads.
type countingTelemetryRoutes struct {
	routing.Store
	telemetry atomic.Int64
	buckets   atomic.Int64
}

func (c *countingTelemetryRoutes) TelemetrySamples(ctx context.Context, serverID string, from, to time.Time, limit int) ([]routing.TelemetrySample, error) {
	c.telemetry.Add(1)
	return c.Store.TelemetrySamples(ctx, serverID, from, to, limit)
}

func (c *countingTelemetryRoutes) WorkloadEnergyBuckets(ctx context.Context, serverID string, from, to time.Time) ([]routing.WorkloadEnergyBucket, error) {
	c.buckets.Add(1)
	return c.Store.WorkloadEnergyBuckets(ctx, serverID, from, to)
}

func sameEnergyBits(a, b float64) bool { return math.Float64bits(a) == math.Float64bits(b) }

// On a server where no container ran, the AI path prices exactly as it did
// before containers existed: the stored result is bit-identical to the
// engine's output over the raw inputs, whatever container activity there is
// elsewhere (another server's buckets and accumulator state, this server's
// buckets outside the window, a bucket stamped unpriced), and the extra
// bucket read changes nothing -- no extra telemetry read is made.
func TestAIEnergyUnchangedWithoutContainers(t *testing.T) {
	end := wlAIBase.Add(40 * time.Second)
	start := wlAIBase.Add(10 * time.Second)
	ev := usage.Event{ID: "ev1", Host: "srv_ai", CreatedAt: end, LatencyMS: 30000, OutputTokens: 400, BillingUnit: usage.BillingUnitTokens}
	sibling := usage.Event{ID: "ev_sib", Host: "srv_ai", CreatedAt: end.Add(-5 * time.Second), LatencyMS: 10000, OutputTokens: 10, BillingUnit: usage.BillingUnitTokens}
	fill := func(s *routing.TelemetrySample) {
		s.SystemPowerW = fptr(310.5)
		s.CPUPowerW = fptr(95.25)
		s.GPUs = []routing.GPUSample{{PowerW: 180}}
	}
	scenarios := []struct {
		name      string
		server    routing.AIServer
		telemetry bool
	}{
		{"measured", routing.AIServer{Pue: 1.37, IdleWatts: 40}, true},
		{"estimated", routing.AIServer{EstimatedWatts: 222.2, Pue: 1.21, IdleWatts: 30}, false},
		{"modeled", routing.AIServer{}, false},
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			run := func(noise bool) (usage.Event, int64) {
				f := newEnergyFixture(t, 0, 0.002)
				counting := &countingTelemetryRoutes{Store: f.routes}
				f.srv.Routes = counting
				f.createServer("srv_ai", sc.server)
				f.createServer("srv_other", routing.AIServer{EstimatedWatts: 100})
				if sc.telemetry {
					f.hostPower("srv_ai", wlAIBase.Add(-5*time.Second), wlAIBase.Add(65*time.Second), fill)
				}
				if noise {
					// Another server's busy containers, priced and unpriced.
					f.addContainerBucket("srv_other", "wc_o", wlAIBase, 50, 60)
					f.srv.workloadCPU.observe("srv_other", cpuCaps(10, "wc_o", "d1", 5.0), wlAIBase)
					// This server's buckets an hour before and after the window.
					f.addContainerBucket("srv_ai", "wc_far", wlAIBase.Add(-time.Hour), 30, 60)
					f.addContainerBucket("srv_ai", "wc_far", wlAIBase.Add(time.Hour), 30, 60)
					// A bucket in the window stamped unpriced subtracts nothing.
					f.addContainerBucket("srv_ai", "wc_dead", wlAIBase, 30, 60)
					if err := f.routes.PriceWorkloadEnergyBucket(context.Background(), "wc_dead", "", wlAIBase, 0, 0, routing.WorkloadEnergyUnpriced); err != nil {
						t.Fatal(err)
					}
				}
				for _, e := range []usage.Event{ev, sibling} {
					if err := f.usage.Record(e); err != nil {
						t.Fatal(err)
					}
				}
				before := counting.telemetry.Load()
				f.srv.reconcileEnergyEvent(context.Background(), f.event("ev1"), wlAIBase.Add(5*time.Minute), 0, 0.002)
				return f.event("ev1"), counting.telemetry.Load() - before
			}
			plain, plainReads := run(false)
			noisy, noisyReads := run(true)

			// The pre-container path: the engine over the raw inputs.
			var samples []routing.TelemetrySample
			if sc.telemetry {
				samples = constSamples(start.Add(-maxSampleGap), end.Add(maxSampleGap), fill)
			}
			cfg := ServerEnergyConfig{EstimatedWatts: sc.server.EstimatedWatts, Pue: effectivePue(ServerEnergyConfig{Pue: sc.server.Pue}, 0)}
			want := ComputeEnergy(ev, samples, []usage.Event{sibling}, cfg, sc.server.IdleWatts, 0, 0.002)

			for label, got := range map[string]usage.Event{"plain": plain, "with container activity elsewhere": noisy} {
				if got.EnergySource != want.Source || !sameEnergyBits(got.EnergyWh, want.WhTotal) || !sameEnergyBits(got.EnergyMarginalWh, want.WhMarginal) {
					t.Fatalf("%s: stored %v/%v %q, want bit-identical %v/%v %q", label, got.EnergyWh, got.EnergyMarginalWh, got.EnergySource, want.WhTotal, want.WhMarginal, want.Source)
				}
			}
			if plainReads != noisyReads {
				t.Fatalf("telemetry reads = %d with container activity elsewhere, %d without", noisyReads, plainReads)
			}
		})
	}

	t.Run("subtractContainerPower without priced buckets is the identity", func(t *testing.T) {
		samples := constSamples(wlAIBase, wlAIBase.Add(5*time.Second), fill)
		orig := constSamples(wlAIBase, wlAIBase.Add(5*time.Second), fill)
		unpriced := []routing.WorkloadEnergyBucket{
			{ContainerID: "a", BucketStart: wlAIBase, EnergyWh: 1, EnergySource: routing.WorkloadEnergyUnpriced},
			{ContainerID: "b", BucketStart: wlAIBase, EnergyWh: 1, EnergySource: ""},
		}
		for label, bs := range map[string][]routing.WorkloadEnergyBucket{"nil": nil, "unpriced only": unpriced} {
			if got := subtractContainerPower(samples, bs, 1.3); !reflect.DeepEqual(got, orig) {
				t.Fatalf("%s: samples changed: %+v", label, got)
			}
		}
	})
}

// containerMarginalWhInWindow is containerWhInWindow for the marginal energy.
func (f *energyFixture) containerMarginalWhInWindow(serverID string, start, end time.Time) float64 {
	f.t.Helper()
	bs, err := f.routes.WorkloadEnergyBuckets(context.Background(), serverID, start.Truncate(time.Minute), end)
	if err != nil {
		f.t.Fatalf("buckets: %v", err)
	}
	var wh float64
	for _, b := range bs {
		wh += b.EnergyMarginalWh * overlapSeconds(b.BucketStart, b.BucketStart.Add(time.Minute), start, end) / 60
	}
	return wh
}

// The AI events and the containers split the host's energy: over the event's
// window, the AI energy plus the containers' energy is the host's energy
// (within 1 %), on every measured basis and on Tier 2 -- and so is the
// marginal energy: the idle draw is subtracted once, not once by the
// containers and again in full by the AI side.
func TestAIEnergySubtractsContainerShare(t *testing.T) {
	start := wlAIBase.Add(30 * time.Second)
	end := wlAIBase.Add(90 * time.Second)
	window := end.Sub(start).Seconds()
	cases := []struct {
		name       string
		server     routing.AIServer
		fill       func(*routing.TelemetrySample)
		hostW      float64 // raw host watts before the PUE
		wantSource string
	}{
		{"measured on system watts, containers on CPU package watts", routing.AIServer{Pue: 1.5, IdleWatts: 50}, func(s *routing.TelemetrySample) {
			s.SystemPowerW = fptr(200)
			s.CPUPowerW = fptr(100)
			s.GPUs = []routing.GPUSample{{PowerW: 60}}
		}, 200, "measured"},
		{"measured on system watts throughout", routing.AIServer{Pue: 1.5, IdleWatts: 50}, func(s *routing.TelemetrySample) {
			s.SystemPowerW = fptr(200)
			s.GPUs = []routing.GPUSample{{PowerW: 60}}
		}, 200, "measured"},
		{"measured on GPU plus CPU package watts", routing.AIServer{Pue: 1.2, IdleWatts: 40}, func(s *routing.TelemetrySample) {
			s.CPUPowerW = fptr(100)
			s.GPUs = []routing.GPUSample{{PowerW: 150}}
		}, 250, "measured"},
		{"estimated", routing.AIServer{EstimatedWatts: 120, Pue: 1.25, IdleWatts: 30}, nil, 120, "estimated"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newEnergyFixture(t, 0, 0)
			f.createServer("srv_ai", tc.server)
			if tc.fill != nil {
				f.hostPower("srv_ai", wlAIBase.Add(-2*time.Second), wlAIBase.Add(122*time.Second), tc.fill)
			}
			// Two containers in the first minute, one in the second.
			f.addContainerBucket("srv_ai", "wc_a", wlAIBase, 30, 60)
			f.addContainerBucket("srv_ai", "wc_b", wlAIBase, 15, 60)
			f.addContainerBucket("srv_ai", "wc_a", wlAIBase.Add(time.Minute), 6, 60)
			if err := f.usage.Record(usage.Event{ID: "ev1", Host: "srv_ai", CreatedAt: end, LatencyMS: int64(window * 1000), OutputTokens: 100, BillingUnit: usage.BillingUnitTokens}); err != nil {
				t.Fatal(err)
			}

			f.srv.reconcileEnergyOnce(context.Background(), wlAIBase.Add(5*time.Minute))

			got := f.event("ev1")
			if got.EnergySource != tc.wantSource {
				t.Fatalf("source = %q, want %q", got.EnergySource, tc.wantSource)
			}
			pue := effectivePue(ServerEnergyConfig{Pue: tc.server.Pue}, 0)
			hostWh := tc.hostW * pue * window / 3600
			containerWh := f.containerWhInWindow("srv_ai", start, end)
			if containerWh <= 0 {
				t.Fatalf("no container energy in the window")
			}
			if sum := got.EnergyWh + containerWh; math.Abs(sum-hostWh) > 0.01*hostWh {
				t.Fatalf("AI %v + containers %v = %v, want host %v (±1 %%)", got.EnergyWh, containerWh, sum, hostWh)
			}
			if got.EnergyMarginalWh > got.EnergyWh {
				t.Fatalf("marginal %v above total %v", got.EnergyMarginalWh, got.EnergyWh)
			}
			hostMarginalWh := (tc.hostW*pue - tc.server.IdleWatts) * window / 3600
			containerMarginalWh := f.containerMarginalWhInWindow("srv_ai", start, end)
			if sum := got.EnergyMarginalWh + containerMarginalWh; math.Abs(sum-hostMarginalWh) > 0.01*hostMarginalWh {
				t.Fatalf("AI marginal %v + containers %v = %v, want host marginal %v (±1 %%)", got.EnergyMarginalWh, containerMarginalWh, sum, hostMarginalWh)
			}
		})
	}

	// Containers that used the whole host leave the AI event 0 Wh in the tier
	// the host's inputs support: never the GPU readings a used-up system
	// reading would fall back to, never Tier 2 or 3.
	t.Run("containers using the whole host price 0 Wh in the same tier", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			server     routing.AIServer
			fill       func(*routing.TelemetrySample)
			wantSource string
		}{
			{"measured", routing.AIServer{EstimatedWatts: 80, IdleWatts: 10}, func(s *routing.TelemetrySample) {
				s.SystemPowerW = fptr(100)
				s.GPUs = []routing.GPUSample{{PowerW: 60}}
			}, "measured"},
			{"estimated", routing.AIServer{EstimatedWatts: 100, IdleWatts: 10}, nil, "estimated"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newEnergyFixture(t, 0, 0.01) // Tier 3 would price 1 Wh
				f.createServer("srv_ai", tc.server)
				if tc.fill != nil {
					f.hostPower("srv_ai", wlAIBase.Add(-2*time.Second), wlAIBase.Add(62*time.Second), tc.fill)
				}
				f.addContainerBucket("srv_ai", "wc_a", wlAIBase, 60, 60) // the whole host's busy time
				if err := f.usage.Record(usage.Event{ID: "ev1", Host: "srv_ai", CreatedAt: wlAIBase.Add(40 * time.Second), LatencyMS: 30000, OutputTokens: 100, BillingUnit: usage.BillingUnitTokens}); err != nil {
					t.Fatal(err)
				}
				f.srv.reconcileEnergyOnce(context.Background(), wlAIBase.Add(5*time.Minute))
				got := f.event("ev1")
				// 0 up to floating-point rounding of the container's watts.
				if got.EnergySource != tc.wantSource || got.EnergyWh > 1e-9 || got.EnergyMarginalWh > 1e-9 {
					t.Fatalf("event = %v/%v %q, want ~0 Wh %s", got.EnergyWh, got.EnergyMarginalWh, got.EnergySource, tc.wantSource)
				}
			})
		}
	})

	// A sample up to maxSampleGap before the window, in the previous minute,
	// still sets the window's first step: it is lowered by that minute's
	// containers too.
	t.Run("edge samples in the neighbouring minute are lowered", func(t *testing.T) {
		f := newEnergyFixture(t, 0, 0)
		f.createServer("srv_ai", routing.AIServer{})
		for at := wlAIBase.Add(-1500 * time.Millisecond); at.Before(wlAIBase.Add(122 * time.Second)); at = at.Add(time.Second) {
			f.insertSample("srv_ai", routing.TelemetrySample{ReportedAt: at, SystemPowerW: fptr(200), CPUPowerW: fptr(100)})
		}
		f.addContainerBucket("srv_ai", "wc_a", wlAIBase, 30, 60)
		f.addContainerBucket("srv_ai", "wc_a", wlAIBase.Add(time.Minute), 30, 60)
		if err := f.usage.Record(usage.Event{ID: "ev1", Host: "srv_ai", CreatedAt: wlAIBase.Add(90 * time.Second), LatencyMS: 30000, OutputTokens: 100, BillingUnit: usage.BillingUnitTokens}); err != nil {
			t.Fatal(err)
		}
		f.srv.reconcileEnergyOnce(context.Background(), wlAIBase.Add(5*time.Minute))
		// (200 − 50) W over 30 s, the first half second from the 12:00:59.5 sample.
		requireCloseWh(t, "AI energy", f.event("ev1").EnergyWh, 150.0*30/3600)
	})

	t.Run("container power is lowered per minute, floored at 0, on copies", func(t *testing.T) {
		samples := []routing.TelemetrySample{
			{ReportedAt: wlAIBase.Add(10 * time.Second), SystemPowerW: fptr(200), CPUPowerW: fptr(40)},
			{ReportedAt: wlAIBase.Add(70 * time.Second), CPUPowerW: fptr(100), GPUs: []routing.GPUSample{{PowerW: 80}}},
		}
		buckets := []routing.WorkloadEnergyBucket{
			// 1 Wh in a minute at PUE 2 is 30 raw watts.
			{ContainerID: "a", BucketStart: wlAIBase, EnergyWh: 1, EnergySource: routing.WorkloadEnergyMeasured},
			{ContainerID: "b", BucketStart: wlAIBase, EnergyWh: 1, EnergySource: routing.WorkloadEnergyEstimated},
			{ContainerID: "c", BucketStart: wlAIBase, EnergyWh: 9, EnergySource: routing.WorkloadEnergyUnpriced},
			{ContainerID: "a", BucketStart: wlAIBase.Add(time.Minute), EnergyWh: 5, EnergySource: routing.WorkloadEnergyMeasured},
		}
		got := subtractContainerPower(samples, buckets, 2)
		if *got[0].SystemPowerW != 140 || *got[0].CPUPowerW != 0 {
			t.Fatalf("first minute = system %v cpu %v, want 140 and 0", *got[0].SystemPowerW, *got[0].CPUPowerW)
		}
		if got[1].SystemPowerW != nil || *got[1].CPUPowerW != 0 || got[1].GPUs[0].PowerW != 80 {
			t.Fatalf("second minute = %+v, want CPU floored at 0, GPU kept", got[1])
		}
		if *samples[0].SystemPowerW != 200 || *samples[0].CPUPowerW != 40 || *samples[1].CPUPowerW != 100 {
			t.Fatalf("input samples modified: %+v", samples)
		}

		// A whole-server reading used up entirely stays on that basis at 0 W.
		full := []routing.TelemetrySample{{ReportedAt: wlAIBase, SystemPowerW: fptr(50), CPUPowerW: fptr(20), GPUs: []routing.GPUSample{{PowerW: 25}}}}
		used := subtractContainerPower(full, buckets[:1], 0.5) // 1 Wh at PUE 0.5 is 120 raw watts
		if *used[0].SystemPowerW != 0 || serverPowerW(used[0], 1) != 0 || full[0].GPUs[0].PowerW != 25 {
			t.Fatalf("used-up sample = %+v (server power %v), input GPU %v", used[0], serverPowerW(used[0], 1), full[0].GPUs[0].PowerW)
		}
	})
}

// An AI event waits while a container bucket on its server overlapping its
// window is not priced yet but will be (the server has telemetry covering the
// bucket's minute or an EstimatedWatts), and while the containers' minutes
// can still reach the store; it never waits for a bucket nothing can price.
func TestAIEventWaitsForUnpricedContainerBuckets(t *testing.T) {
	end := wlAIBase.Add(40 * time.Second)
	record := func(f *energyFixture) {
		f.t.Helper()
		if err := f.usage.Record(usage.Event{ID: "ev1", Host: "srv_ai", CreatedAt: end, LatencyMS: 30000, OutputTokens: 100, BillingUnit: usage.BillingUnitTokens}); err != nil {
			f.t.Fatal(err)
		}
	}
	later := wlAIBase.Add(5 * time.Minute)

	t.Run("waits for a bucket the server can price", func(t *testing.T) {
		f := newEnergyFixture(t, 0, 0)
		f.createServer("srv_ai", routing.AIServer{EstimatedWatts: 100})
		f.addContainerBucket("srv_ai", "wc_a", wlAIBase, 30, 60)
		record(f)
		f.srv.reconcileEnergyEvent(context.Background(), f.event("ev1"), later, 0, 0)
		if got := f.event("ev1"); got.EnergySource != "" {
			t.Fatalf("event priced while its container bucket was unpriced: %+v", got)
		}
		f.srv.reconcileEnergyOnce(context.Background(), later)
		got := f.event("ev1")
		// 100 W less the container's half, over 30 s.
		if got.EnergySource != "estimated" {
			t.Fatalf("source = %q, want estimated", got.EnergySource)
		}
		requireCloseWh(t, "AI energy", got.EnergyWh, 50.0*30/3600)
	})

	t.Run("waits for a bucket telemetry prices", func(t *testing.T) {
		f := newEnergyFixture(t, 0, 0)
		f.createServer("srv_ai", routing.AIServer{})
		f.hostPower("srv_ai", wlAIBase.Add(-2*time.Second), wlAIBase.Add(62*time.Second), func(s *routing.TelemetrySample) { s.CPUPowerW = fptr(100) })
		f.addContainerBucket("srv_ai", "wc_a", wlAIBase, 30, 60)
		record(f)
		f.srv.reconcileEnergyEvent(context.Background(), f.event("ev1"), later, 0, 0)
		if got := f.event("ev1"); got.EnergySource != "" {
			t.Fatalf("event priced while its container bucket was unpriced: %+v", got)
		}
	})

	t.Run("no pricing source: no wait, nothing subtracted", func(t *testing.T) {
		f := newEnergyFixture(t, 0, 0.01)
		f.createServer("srv_ai", routing.AIServer{})
		f.addContainerBucket("srv_ai", "wc_a", wlAIBase, 30, 60)
		record(f)
		f.srv.reconcileEnergyEvent(context.Background(), f.event("ev1"), later, 0, 0.01)
		got := f.event("ev1")
		if got.EnergySource != "modeled" {
			t.Fatalf("source = %q, want modeled", got.EnergySource)
		}
		requireCloseWh(t, "modeled energy", got.EnergyWh, 1.0)
	})

	t.Run("telemetry covering only the event window: no wait", func(t *testing.T) {
		f := newEnergyFixture(t, 0, 0)
		f.createServer("srv_ai", routing.AIServer{})
		// The event's window is covered, the bucket's minute is not.
		f.hostPower("srv_ai", wlAIBase.Add(8*time.Second), wlAIBase.Add(42*time.Second), func(s *routing.TelemetrySample) { s.CPUPowerW = fptr(100) })
		f.addContainerBucket("srv_ai", "wc_a", wlAIBase, 30, 60)
		record(f)
		f.srv.reconcileEnergyEvent(context.Background(), f.event("ev1"), later, 0, 0)
		got := f.event("ev1")
		if got.EnergySource != "measured" {
			t.Fatalf("source = %q, want measured", got.EnergySource)
		}
		requireCloseWh(t, "AI energy", got.EnergyWh, 100.0*30/3600)
	})

	t.Run("waits for the containers' minute horizon", func(t *testing.T) {
		f := newEnergyFixture(t, 0, 0)
		counting := &countingTelemetryRoutes{Store: f.routes}
		f.srv.Routes = counting
		f.createServer("srv_ai", routing.AIServer{EstimatedWatts: 100})
		f.createServer("srv_idle", routing.AIServer{EstimatedWatts: 100})
		// A running container on srv_ai: its next reading can still add CPU
		// time to the event's minute.
		f.srv.workloadCPU.observe("srv_ai", cpuCaps(10, "wc_a", "d1", 5.0), wlAIBase)
		record(f)
		if err := f.usage.Record(usage.Event{ID: "ev_idle", Host: "srv_idle", CreatedAt: end, LatencyMS: 30000, OutputTokens: 100, BillingUnit: usage.BillingUnitTokens}); err != nil {
			t.Fatal(err)
		}
		// end 12:00:40 → minute end 12:01:00 + settle 10 s + 1 min = 12:02:10.
		horizon := wlAIBase.Add(2*time.Minute + 10*time.Second)
		for _, now := range []time.Time{end.Add(10 * time.Second), horizon.Add(-time.Second)} {
			f.srv.reconcileEnergyEvent(context.Background(), f.event("ev1"), now, 0, 0)
			if got := f.event("ev1"); got.EnergySource != "" {
				t.Fatalf("priced at %v before the horizon %v: %+v", now, horizon, got)
			}
		}
		if n, b := counting.telemetry.Load(), counting.buckets.Load(); n != 0 || b != 0 {
			t.Fatalf("a waiting event read telemetry %d and buckets %d times, want none", n, b)
		}
		// A server without container activity is priced at once, as before.
		f.srv.reconcileEnergyEvent(context.Background(), f.event("ev_idle"), end.Add(10*time.Second), 0, 0)
		if got := f.event("ev_idle"); got.EnergySource != "estimated" {
			t.Fatalf("idle server's event = %+v, want estimated at once", got)
		}
		f.srv.reconcileEnergyEvent(context.Background(), f.event("ev1"), horizon, 0, 0)
		if got := f.event("ev1"); got.EnergySource != "estimated" {
			t.Fatalf("at the horizon: %+v, want estimated", got)
		}
	})
}

// A llama.cpp RPC cluster member's part is its host's power less the
// containers running on it, and the request waits for the member's unpriced
// container buckets like a head's.
func TestClusterMemberPartSubtractsContainers(t *testing.T) {
	end := clusterEnergyBase.Add(36 * time.Second)
	setup := func(t *testing.T) *energyFixture {
		f := newEnergyFixture(t, 0, 0)
		f.createServer("srv-head", routing.AIServer{})
		f.createServer("srv-mem", routing.AIServer{Pue: 1.5})
		f.constPower("srv-head", clusterEnergyBase.Add(-2*time.Second), 70, 100)
		f.hostPower("srv-mem", clusterEnergyBase.Add(-2*time.Second), clusterEnergyBase.Add(62*time.Second), func(s *routing.TelemetrySample) {
			s.SystemPowerW = fptr(200)
			s.CPUPowerW = fptr(100)
		})
		// Half the member's busy CPU time was a container's: 50 raw watts.
		f.addContainerBucket("srv-mem", "wc_a", clusterEnergyBase, 30, 60)
		f.recordClusterEvent(usage.Event{ID: "ev_cluster", CreatedAt: end, LatencyMS: 36000, OutputTokens: 100, BillingUnit: usage.BillingUnitTokens}, "srv-head", "srv-mem")
		return f
	}

	t.Run("waits for the member's unpriced bucket", func(t *testing.T) {
		f := setup(t)
		f.srv.reconcileEnergyEvent(context.Background(), f.event("ev_cluster"), clusterEnergyBase.Add(5*time.Minute), 0, 0)
		if got := f.event("ev_cluster"); got.EnergySource != "" {
			t.Fatalf("cluster event priced while the member's bucket was unpriced: %+v", got)
		}
		if parts := f.parts("ev_cluster"); len(parts) != 0 {
			t.Fatalf("parts written for a waiting event: %+v", parts)
		}
	})

	t.Run("member part subtracts the container", func(t *testing.T) {
		f := setup(t)
		f.srv.reconcileEnergyOnce(context.Background(), clusterEnergyBase.Add(5*time.Minute))
		ev := f.event("ev_cluster")
		if ev.EnergySource != "measured" {
			t.Fatalf("source = %q, want measured", ev.EnergySource)
		}
		parts := f.parts("ev_cluster")
		// head 100 W × 36 s = 1 Wh; member (200 − 50) W × PUE 1.5 × 36 s = 2.25 Wh.
		requireCloseWh(t, "head part", parts["srv-head"].Wh, 1.0)
		requireCloseWh(t, "member part", parts["srv-mem"].Wh, 2.25)
		requireCloseWh(t, "energy_wh", ev.EnergyWh, 3.25)
		memberHostWh := 200 * 1.5 * 36.0 / 3600
		if sum := parts["srv-mem"].Wh + f.containerWhInWindow("srv-mem", clusterEnergyBase, end); math.Abs(sum-memberHostWh) > 0.01*memberHostWh {
			t.Fatalf("member part + container = %v, want member host %v", sum, memberHostWh)
		}
	})
}
