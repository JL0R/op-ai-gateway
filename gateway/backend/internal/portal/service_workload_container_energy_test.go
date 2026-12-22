// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"errors"
	"math"
	"op-ai-gateway/internal/routing"
	"testing"
	"time"
)

// TestContainerEnergySummary pins the container energy read: the container
// right gates it (no existence leak), days are UTC dates oldest first with
// only the days that have buckets, the weakest source of the day (a bucket not
// priced yet shows as unpriced), the rolling 24 h and 30 d sums of this
// container only, and the cost from the server's price read at request time.
func TestContainerEnergySummary(t *testing.T) {
	f := newAccessFixture(t)
	wlCM, _, _, wl, aiWl := addWorkloadFixture(t, f)
	s, ctx := f.e.svc, f.e.ctx
	s.cipher = newTestCipher(t)
	now := time.Date(2026, 12, 18, 10, 30, 0, 0, time.UTC)
	s.clock = func() time.Time { return now }

	c, err := s.CreateWorkloadContainer(ctx, f.system, validContainerRequest(wl.ID))
	if err != nil {
		t.Fatal(err)
	}
	seed := func(containerID string, at time.Time, wh, marginal float64, source string) {
		t.Helper()
		if err := f.e.routes.AddWorkloadEnergyCPU(ctx, routing.WorkloadEnergyBucket{ContainerID: containerID, ServerID: wl.ID, BucketStart: at, CPUSeconds: 1, HostBusySeconds: 2}); err != nil {
			t.Fatal(err)
		}
		if source != "" {
			if err := f.e.routes.PriceWorkloadEnergyBucket(ctx, containerID, "", at, wh, marginal, source); err != nil {
				t.Fatal(err)
			}
		}
	}
	seed(c.ID, time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC), 2, 1, routing.WorkloadEnergyMeasured)
	seed(c.ID, time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC), 1, 0.5, routing.WorkloadEnergyEstimated)
	seed(c.ID, time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), 4, 2, routing.WorkloadEnergyMeasured)
	seed(c.ID, time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC), 0, 0, "") // not priced yet
	seed(c.ID, time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), 8, 4, routing.WorkloadEnergyMeasured)
	seed(c.ID, time.Date(2026, 11, 10, 10, 0, 0, 0, time.UTC), 16, 8, routing.WorkloadEnergyMeasured)
	seed("wc_other", time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC), 5, 5, routing.WorkloadEnergyMeasured)
	if err := f.e.routes.UpdateServerEnergyConfig(ctx, wl.ID, 0, 0, 0.5, 0, ""); err != nil {
		t.Fatal(err)
	}

	near := func(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

	t.Run("rights", func(t *testing.T) {
		if _, err := s.WorkloadContainerEnergy(ctx, f.stranger, c.ID, 30); !errors.Is(err, ErrContainerNotFound) {
			t.Fatalf("stranger = %v, want ErrContainerNotFound", err)
		}
		if _, err := s.WorkloadContainerEnergy(ctx, f.aiCM, c.ID, 30); !errors.Is(err, ErrContainerNotFound) {
			t.Fatalf("AI co-manager = %v, want ErrContainerNotFound", err)
		}
		if _, err := s.WorkloadContainerEnergy(ctx, f.system, "wc_missing", 30); !errors.Is(err, ErrContainerNotFound) {
			t.Fatalf("unknown id = %v, want ErrContainerNotFound", err)
		}
		if _, err := s.WorkloadContainerEnergy(ctx, wlCM, c.ID, 30); err != nil {
			t.Fatalf("workload co-manager = %v", err)
		}
	})

	t.Run("days bounds", func(t *testing.T) {
		for _, days := range []int{0, -1, 91} {
			if _, err := s.WorkloadContainerEnergy(ctx, f.system, c.ID, days); !errors.Is(err, ErrContainerDaysInvalid) {
				t.Fatalf("days %d = %v, want ErrContainerDaysInvalid", days, err)
			}
		}
	})

	t.Run("sums and cost", func(t *testing.T) {
		dto, err := s.WorkloadContainerEnergy(ctx, wlCM, c.ID, 30)
		if err != nil {
			t.Fatal(err)
		}
		want := []WorkloadContainerEnergyDayDTO{
			{Date: "2026-12-01", EnergyWh: 8, EnergyMarginalWh: 4, CostEUR: 0.004, Source: routing.WorkloadEnergyMeasured},
			{Date: "2026-12-17", EnergyWh: 4, EnergyMarginalWh: 2, CostEUR: 0.002, Source: routing.WorkloadEnergyUnpriced},
			{Date: "2026-12-18", EnergyWh: 3, EnergyMarginalWh: 1.5, CostEUR: 0.0015, Source: routing.WorkloadEnergyEstimated},
		}
		if len(dto.Days) != len(want) {
			t.Fatalf("days = %+v, want %+v", dto.Days, want)
		}
		for i, w := range want {
			g := dto.Days[i]
			if g.Date != w.Date || g.Source != w.Source || !near(g.EnergyWh, w.EnergyWh) || !near(g.EnergyMarginalWh, w.EnergyMarginalWh) || !near(g.CostEUR, w.CostEUR) {
				t.Fatalf("day %d = %+v, want %+v", i, g, w)
			}
		}
		// 24 h: 12-17 12:00 (4) + 12-18 09:00 (1) + 10:00 (2); 30 d adds 12-01 (8).
		if !near(dto.Last24hWh, 7) || !near(dto.Last30dWh, 15) || !near(dto.Last24hCostEUR, 0.0035) || !near(dto.Last30dCostEUR, 0.0075) {
			t.Fatalf("totals = %+v", dto)
		}

		one, err := s.WorkloadContainerEnergy(ctx, wlCM, c.ID, 1)
		if err != nil || len(one.Days) != 1 || one.Days[0].Date != "2026-12-18" {
			t.Fatalf("days=1 = %+v %v, want today only", one.Days, err)
		}
		all, err := s.WorkloadContainerEnergy(ctx, wlCM, c.ID, 90)
		if err != nil || len(all.Days) != 4 || all.Days[0].Date != "2026-11-10" || !near(all.Last30dWh, 15) {
			t.Fatalf("days=90 = %+v %v", all, err)
		}
	})

	t.Run("price read at request time, missing price costs nothing", func(t *testing.T) {
		if err := f.e.routes.UpdateServerEnergyConfig(ctx, wl.ID, 0, 0, 0, 0, ""); err != nil {
			t.Fatal(err)
		}
		dto, err := s.WorkloadContainerEnergy(ctx, wlCM, c.ID, 30)
		if err != nil {
			t.Fatal(err)
		}
		if dto.Last30dCostEUR != 0 || dto.Days[0].CostEUR != 0 || !near(dto.Last30dWh, 15) {
			t.Fatalf("no price = %+v", dto)
		}
		if err := s.settings.SetSystemSetting(ctx, energyDefaultPricePerKwhKey, "0.2", now); err != nil {
			t.Fatal(err)
		}
		dto, err = s.WorkloadContainerEnergy(ctx, wlCM, c.ID, 30)
		if err != nil {
			t.Fatal(err)
		}
		if !near(dto.Last30dCostEUR, 15.0/1000*0.2) {
			t.Fatalf("system default price = %+v", dto)
		}
	})

	t.Run("a container that moved costs each day at that day's server", func(t *testing.T) {
		if err := f.e.routes.UpdateServerEnergyConfig(ctx, wl.ID, 0, 0, 0.5, 0, ""); err != nil {
			t.Fatal(err)
		}
		if err := f.e.routes.UpdateServerEnergyConfig(ctx, aiWl.ID, 0, 0, 2, 0, ""); err != nil {
			t.Fatal(err)
		}
		// Ten days ago the container ran on the other server.
		for _, b := range []routing.WorkloadEnergyBucket{
			{BucketStart: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC), EnergyWh: 10},
		} {
			b.ContainerID, b.ServerID, b.CPUSeconds, b.HostBusySeconds = c.ID, aiWl.ID, 1, 2
			if err := f.e.routes.AddWorkloadEnergyCPU(ctx, b); err != nil {
				t.Fatal(err)
			}
			if err := f.e.routes.PriceWorkloadEnergyBucket(ctx, c.ID, "", b.BucketStart, b.EnergyWh, 0, routing.WorkloadEnergyMeasured); err != nil {
				t.Fatal(err)
			}
		}
		dto, err := s.WorkloadContainerEnergy(ctx, wlCM, c.ID, 30)
		if err != nil {
			t.Fatal(err)
		}
		var moved *WorkloadContainerEnergyDayDTO
		for i := range dto.Days {
			if dto.Days[i].Date == "2026-12-08" {
				moved = &dto.Days[i]
			}
		}
		if moved == nil || !near(moved.CostEUR, 10.0/1000*2) {
			t.Fatalf("moved day = %+v, want 10 Wh at 2/kWh", moved)
		}
		// 30 d: 15 Wh on this server (0.5) + 10 Wh on the other (2).
		if !near(dto.Last30dWh, 25) || !near(dto.Last30dCostEUR, 15.0/1000*0.5+10.0/1000*2) {
			t.Fatalf("30 d = %v Wh / %v", dto.Last30dWh, dto.Last30dCostEUR)
		}
		if !near(dto.Last24hWh, 7) || !near(dto.Last24hCostEUR, 7.0/1000*0.5) {
			t.Fatalf("24 h = %v Wh / %v", dto.Last24hWh, dto.Last24hCostEUR)
		}
	})
}
