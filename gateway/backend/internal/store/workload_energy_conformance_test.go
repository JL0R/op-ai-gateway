// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"math"
	"op-ai-gateway/internal/routing"
	"reflect"
	"testing"
	"time"
)

func nearlyEqual(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// TestConformanceWorkloadEnergyAddAndUpsert pins the upsert-add: two adds
// into the same minute sum, a time inside the minute lands in that minute,
// the first write's names are kept (a later empty name does not clear them,
// a later one does not overwrite them), and an add into a priced bucket
// reopens it for a new price.
func TestConformanceWorkloadEnergyAddAndUpsert(t *testing.T) {
	min0 := time.Date(2026, 12, 18, 10, 5, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		add := func(b routing.WorkloadEnergyBucket) {
			t.Helper()
			if err := s.AddWorkloadEnergyCPU(ctx, b); err != nil {
				t.Fatalf("add %+v: %v", b, err)
			}
		}
		add(routing.WorkloadEnergyBucket{
			ContainerID: "wc_a", ContainerName: "Alpha", ServerID: "srv_w", ServerName: "Worker",
			BucketStart: min0, CPUSeconds: 1.5, HostBusySeconds: 4,
		})
		add(routing.WorkloadEnergyBucket{
			ContainerID: "wc_a", ServerID: "srv_w",
			BucketStart: min0.Add(42 * time.Second), CPUSeconds: 0.25, HostBusySeconds: 1,
		})
		add(routing.WorkloadEnergyBucket{
			ContainerID: "wc_a", ContainerName: "Renamed", ServerID: "srv_w", ServerName: "Other",
			BucketStart: min0, CPUSeconds: 0.25, HostBusySeconds: 1,
		})
		add(routing.WorkloadEnergyBucket{
			ContainerID: "wc_b", ContainerName: "Bravo", ServerID: "srv_w", ServerName: "Worker",
			BucketStart: min0, CPUSeconds: 3, HostBusySeconds: 6,
		})
		add(routing.WorkloadEnergyBucket{
			ContainerID: "wc_c", ContainerName: "Charlie", ServerID: "srv_x", ServerName: "Elsewhere",
			BucketStart: min0, CPUSeconds: 1, HostBusySeconds: 2,
		})

		got, err := s.WorkloadEnergyBuckets(ctx, "srv_w", min0, min0.Add(time.Minute))
		if err != nil {
			t.Fatalf("buckets: %v", err)
		}
		want := []routing.WorkloadEnergyBucket{
			{ContainerID: "wc_a", ContainerName: "Alpha", ServerID: "srv_w", ServerName: "Worker", BucketStart: min0, CPUSeconds: 2, HostBusySeconds: 6},
			{ContainerID: "wc_b", ContainerName: "Bravo", ServerID: "srv_w", ServerName: "Worker", BucketStart: min0, CPUSeconds: 3, HostBusySeconds: 6},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("buckets = %+v\nwant %+v", got, want)
		}
		if empty, err := s.WorkloadEnergyBuckets(ctx, "srv_w", min0.Add(time.Minute), min0.Add(2*time.Minute)); err != nil || empty == nil || len(empty) != 0 {
			t.Fatalf("next minute = %+v, %v; want non-nil empty", empty, err)
		}

		if err := s.PriceWorkloadEnergyBucket(ctx, "wc_a", "", min0, 0.5, 0.2, routing.WorkloadEnergyMeasured); err != nil {
			t.Fatalf("price: %v", err)
		}
		add(routing.WorkloadEnergyBucket{ContainerID: "wc_a", ServerID: "srv_w", BucketStart: min0, CPUSeconds: 1, HostBusySeconds: 1})
		got, err = s.WorkloadEnergyBuckets(ctx, "srv_w", min0, min0.Add(time.Minute))
		if err != nil || len(got) != 2 {
			t.Fatalf("buckets after reopen = %+v, %v", got, err)
		}
		reopened := got[0]
		if reopened.EnergySource != "" || reopened.EnergyWh != 0 || reopened.EnergyMarginalWh != 0 ||
			!nearlyEqual(reopened.CPUSeconds, 3) || !nearlyEqual(reopened.HostBusySeconds, 7) || reopened.ContainerName != "Alpha" {
			t.Fatalf("reopened = %+v; want unpriced, 0 Wh, 3 s / 7 s, name kept", reopened)
		}
	})
}

// TestConformanceWorkloadEnergyUnpricedAndPrice pins the unpriced selection
// (empty source only, inclusive bounds, oldest first then container id, the
// limit) and the price stamp, which takes a bucket out of the selection; an
// unknown bucket's price is a no-op.
func TestConformanceWorkloadEnergyUnpricedAndPrice(t *testing.T) {
	min0 := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		for _, b := range []routing.WorkloadEnergyBucket{
			{ContainerID: "wc_b", ServerID: "srv_w", BucketStart: min0.Add(time.Minute), CPUSeconds: 1, HostBusySeconds: 2},
			{ContainerID: "wc_a", ServerID: "srv_w", BucketStart: min0.Add(time.Minute), CPUSeconds: 1, HostBusySeconds: 2},
			{ContainerID: "wc_a", ServerID: "srv_w", BucketStart: min0, CPUSeconds: 1, HostBusySeconds: 2},
			{ContainerID: "wc_a", ServerID: "srv_w", BucketStart: min0.Add(3 * time.Minute), CPUSeconds: 1, HostBusySeconds: 2},
		} {
			if err := s.AddWorkloadEnergyCPU(ctx, b); err != nil {
				t.Fatalf("add: %v", err)
			}
		}
		keys := func(bs []routing.WorkloadEnergyBucket) []string {
			out := []string{}
			for _, b := range bs {
				out = append(out, b.ContainerID+"@"+b.BucketStart.Format("15:04"))
			}
			return out
		}
		got, err := s.UnpricedWorkloadEnergyBuckets(ctx, min0, min0.Add(time.Minute), 0)
		if err != nil {
			t.Fatalf("unpriced: %v", err)
		}
		if want := []string{"wc_a@10:00", "wc_a@10:01", "wc_b@10:01"}; !reflect.DeepEqual(keys(got), want) {
			t.Fatalf("unpriced = %v, want %v", keys(got), want)
		}
		if got[0].ServerID != "srv_w" || !nearlyEqual(got[0].CPUSeconds, 1) || !nearlyEqual(got[0].HostBusySeconds, 2) {
			t.Fatalf("unpriced row = %+v", got[0])
		}
		if limited, err := s.UnpricedWorkloadEnergyBuckets(ctx, min0, min0.Add(time.Hour), 2); err != nil || len(limited) != 2 {
			t.Fatalf("limit 2 = %v, %v", keys(limited), err)
		}

		if err := s.PriceWorkloadEnergyBucket(ctx, "wc_a", "", min0, 1.25, 0.75, routing.WorkloadEnergyEstimated); err != nil {
			t.Fatalf("price: %v", err)
		}
		if err := s.PriceWorkloadEnergyBucket(ctx, "wc_b", "", min0.Add(time.Minute), 0, 0, routing.WorkloadEnergyUnpriced); err != nil {
			t.Fatalf("stamp unpriced: %v", err)
		}
		if err := s.PriceWorkloadEnergyBucket(ctx, "wc_nope", "", min0, 1, 1, routing.WorkloadEnergyMeasured); err != nil {
			t.Fatalf("unknown bucket price = %v, want nil", err)
		}
		got, err = s.UnpricedWorkloadEnergyBuckets(ctx, time.Time{}, min0.Add(time.Hour), 0)
		if err != nil {
			t.Fatalf("unpriced after price: %v", err)
		}
		if want := []string{"wc_a@10:01", "wc_a@10:03"}; !reflect.DeepEqual(keys(got), want) {
			t.Fatalf("unpriced after price = %v, want %v", keys(got), want)
		}
		all, err := s.WorkloadEnergyBuckets(ctx, "srv_w", min0, min0.Add(time.Minute))
		if err != nil || len(all) != 1 {
			t.Fatalf("priced bucket = %+v, %v", all, err)
		}
		if p := all[0]; p.EnergyWh != 1.25 || p.EnergyMarginalWh != 0.75 || p.EnergySource != routing.WorkloadEnergyEstimated {
			t.Fatalf("priced = %+v", p)
		}
	})
}

// TestConformanceWorkloadEnergyDaily pins the per-UTC-day sums of one
// container: every quantity summed, the day's start as BucketStart, the
// weakest source of the day, the half-open range and other containers left
// out.
func TestConformanceWorkloadEnergyDaily(t *testing.T) {
	day1 := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	day2 := day1.AddDate(0, 0, 1)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		type row struct {
			at                  time.Time
			cpu, busy, wh, marg float64
			source              string
			price               bool
		}
		rows := []row{
			{at: day1.Add(23*time.Hour + 59*time.Minute), cpu: 1, busy: 2, wh: 0.5, marg: 0.25, source: routing.WorkloadEnergyMeasured, price: true},
			{at: day1.Add(time.Hour), cpu: 2, busy: 4, wh: 1, marg: 0.5, source: routing.WorkloadEnergyEstimated, price: true},
			{at: day2, cpu: 3, busy: 6, wh: 2, marg: 1, source: routing.WorkloadEnergyMeasured, price: true},
			{at: day2.Add(time.Minute), cpu: 4, busy: 8},
			{at: day2.AddDate(0, 0, 1), cpu: 100, busy: 100, wh: 100, marg: 100, source: routing.WorkloadEnergyMeasured, price: true},
		}
		for _, r := range rows {
			if err := s.AddWorkloadEnergyCPU(ctx, routing.WorkloadEnergyBucket{
				ContainerID: "wc_a", ContainerName: "Alpha", ServerID: "srv_w", ServerName: "Worker",
				BucketStart: r.at, CPUSeconds: r.cpu, HostBusySeconds: r.busy,
			}); err != nil {
				t.Fatalf("add: %v", err)
			}
			if r.price {
				if err := s.PriceWorkloadEnergyBucket(ctx, "wc_a", "", r.at, r.wh, r.marg, r.source); err != nil {
					t.Fatalf("price: %v", err)
				}
			}
		}
		if err := s.AddWorkloadEnergyCPU(ctx, routing.WorkloadEnergyBucket{
			ContainerID: "wc_other", ServerID: "srv_w", BucketStart: day1.Add(time.Hour), CPUSeconds: 50, HostBusySeconds: 50,
		}); err != nil {
			t.Fatalf("add other: %v", err)
		}

		got, err := s.WorkloadEnergyDaily(ctx, "wc_a", day1, day2.AddDate(0, 0, 1))
		if err != nil {
			t.Fatalf("daily: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("daily = %+v, want 2 days", got)
		}
		d1, d2 := got[0], got[1]
		if !d1.BucketStart.Equal(day1) || d1.ContainerID != "wc_a" || d1.ContainerName != "Alpha" || d1.ServerID != "srv_w" || d1.ServerName != "Worker" ||
			!nearlyEqual(d1.CPUSeconds, 3) || !nearlyEqual(d1.HostBusySeconds, 6) || !nearlyEqual(d1.EnergyWh, 1.5) ||
			!nearlyEqual(d1.EnergyMarginalWh, 0.75) || d1.EnergySource != routing.WorkloadEnergyEstimated {
			t.Fatalf("day 1 = %+v", d1)
		}
		if !d2.BucketStart.Equal(day2) || !nearlyEqual(d2.CPUSeconds, 7) || !nearlyEqual(d2.HostBusySeconds, 14) ||
			!nearlyEqual(d2.EnergyWh, 2) || !nearlyEqual(d2.EnergyMarginalWh, 1) || d2.EnergySource != "" {
			t.Fatalf("day 2 = %+v; want the unpriced minute to make the day's source empty", d2)
		}
		if d1.BucketStart.Location() != time.UTC {
			t.Fatalf("day start not UTC: %v", d1.BucketStart)
		}
		if none, err := s.WorkloadEnergyDaily(ctx, "wc_none", day1, day2); err != nil || none == nil || len(none) != 0 {
			t.Fatalf("unknown container daily = %+v, %v; want non-nil empty", none, err)
		}
	})
}

// TestConformanceWorkloadEnergyUnpricedAfter pins the composite cursor: rows
// strictly after (afterStart, afterContainerID) in (bucket_start,
// container_id) order, up to notAfter, so a walk pages through more unpriced
// buckets in one minute than the limit without skipping any.
func TestConformanceWorkloadEnergyUnpricedAfter(t *testing.T) {
	min0 := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		for _, b := range []routing.WorkloadEnergyBucket{
			{ContainerID: "wc_a", ServerID: "srv_w", BucketStart: min0},
			{ContainerID: "wc_b", ServerID: "srv_w", BucketStart: min0},
			{ContainerID: "wc_c", ServerID: "srv_w", BucketStart: min0},
			{ContainerID: "wc_a", ServerID: "srv_w", BucketStart: min0.Add(time.Minute)},
			{ContainerID: "wc_a", ServerID: "srv_w", BucketStart: min0.Add(2 * time.Minute)},
		} {
			b.CPUSeconds, b.HostBusySeconds = 1, 2
			if err := s.AddWorkloadEnergyCPU(ctx, b); err != nil {
				t.Fatalf("add: %v", err)
			}
		}
		if err := s.PriceWorkloadEnergyBucket(ctx, "wc_b", "", min0, 1, 1, routing.WorkloadEnergyMeasured); err != nil {
			t.Fatalf("price: %v", err)
		}
		keys := func(bs []routing.WorkloadEnergyBucket) []string {
			out := []string{}
			for _, b := range bs {
				out = append(out, b.ContainerID+"@"+b.BucketStart.Format("15:04"))
			}
			return out
		}
		page := func(after time.Time, afterID string, limit int) []string {
			t.Helper()
			got, err := s.UnpricedWorkloadEnergyBucketsAfter(ctx, after, afterID, "", min0.Add(time.Minute), limit)
			if err != nil {
				t.Fatalf("after: %v", err)
			}
			return keys(got)
		}
		// From the start (an empty id sorts before every id), limit 1 per page.
		if got := page(min0, "", 1); !reflect.DeepEqual(got, []string{"wc_a@10:00"}) {
			t.Fatalf("page 1 = %v", got)
		}
		// The priced wc_b is skipped; the next page stays inside the minute.
		if got := page(min0, "wc_a", 1); !reflect.DeepEqual(got, []string{"wc_c@10:00"}) {
			t.Fatalf("page 2 = %v", got)
		}
		if got := page(min0, "wc_c", 5); !reflect.DeepEqual(got, []string{"wc_a@10:01"}) {
			t.Fatalf("page 3 = %v; want the next minute and nothing past notAfter", got)
		}
		if got := page(min0.Add(time.Minute), "wc_a", 5); len(got) != 0 {
			t.Fatalf("page 4 = %v, want empty", got)
		}
	})
}

// TestConformanceWorkloadEnergySurvivesContainerDelete pins that the energy
// history has no FK to the definition: deleting the container keeps its
// buckets and their names.
func TestConformanceWorkloadEnergySurvivesContainerDelete(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		seedWorkloadServer(ctx, t, s, "srv_w", now)
		if err := s.CreateWorkloadContainer(ctx, workloadContainerFixture("wc_a", "alpha", "srv_w", now)); err != nil {
			t.Fatalf("create container: %v", err)
		}
		if err := s.AddWorkloadEnergyCPU(ctx, routing.WorkloadEnergyBucket{
			ContainerID: "wc_a", ContainerName: "Name wc_a", ServerID: "srv_w", ServerName: "srv_w",
			BucketStart: now, CPUSeconds: 1, HostBusySeconds: 2,
		}); err != nil {
			t.Fatalf("add: %v", err)
		}
		if err := s.DeleteWorkloadContainer(ctx, "wc_a"); err != nil {
			t.Fatalf("delete container: %v", err)
		}
		got, err := s.WorkloadEnergyBuckets(ctx, "srv_w", now, now.Add(time.Minute))
		if err != nil || len(got) != 1 || got[0].ContainerID != "wc_a" || got[0].ContainerName != "Name wc_a" {
			t.Fatalf("buckets after delete = %+v, %v; want the row with its name", got, err)
		}
		if days, err := s.WorkloadEnergyDaily(ctx, "wc_a", now.Add(-time.Hour), now.Add(time.Hour)); err != nil || len(days) != 1 {
			t.Fatalf("daily after delete = %+v, %v", days, err)
		}
	})
}

// TestConformanceWorkloadEnergyPerInstance pins the instance key: a bucket is
// (container, instance key, minute), so the container's own bucket and each
// instance's stay apart on add, listing, paging and pricing; a container's
// daily total sums all of them.
func TestConformanceWorkloadEnergyPerInstance(t *testing.T) {
	min0 := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		add := func(key string, at time.Time, cpu float64) {
			t.Helper()
			if err := s.AddWorkloadEnergyCPU(ctx, routing.WorkloadEnergyBucket{
				ContainerID: "wc_a", InstanceKey: key, ContainerName: "Alpha", ServerID: "srv_w", ServerName: "Worker",
				BucketStart: at, CPUSeconds: cpu, HostBusySeconds: 10,
			}); err != nil {
				t.Fatalf("add %q: %v", key, err)
			}
		}
		add("", min0, 1)
		add("k1", min0, 2)
		add("k2", min0, 4)
		add("k1", min0.Add(10*time.Second), 0.5) // the same minute: adds up

		got, err := s.WorkloadEnergyBuckets(ctx, "srv_w", min0, min0.Add(time.Minute))
		if err != nil || len(got) != 3 {
			t.Fatalf("buckets = %+v, %v; want 3", got, err)
		}
		for i, want := range []struct {
			key string
			cpu float64
		}{{"", 1}, {"k1", 2.5}, {"k2", 4}} {
			if got[i].InstanceKey != want.key || !nearlyEqual(got[i].CPUSeconds, want.cpu) {
				t.Fatalf("bucket %d = %+v, want key %q cpu %v", i, got[i], want.key, want.cpu)
			}
		}
		// Pricing addresses one instance's bucket only.
		if err := s.PriceWorkloadEnergyBucket(ctx, "wc_a", "k1", min0, 2, 1, routing.WorkloadEnergyMeasured); err != nil {
			t.Fatalf("price: %v", err)
		}
		page, err := s.UnpricedWorkloadEnergyBucketsAfter(ctx, min0, "wc_a", "", min0, 10)
		if err != nil || len(page) != 1 || page[0].InstanceKey != "k2" {
			t.Fatalf("page after (wc_a, \"\") = %+v, %v; want only the unpriced k2 (k1 is priced, the own bucket is not after the cursor)", page, err)
		}
		if page, err = s.UnpricedWorkloadEnergyBucketsAfter(ctx, min0, "wc_a", "k2", min0, 10); err != nil || len(page) != 0 {
			t.Fatalf("page after k2 = %+v, %v; want empty", page, err)
		}
		if page, err = s.UnpricedWorkloadEnergyBucketsAfter(ctx, min0, "", "", min0, 10); err != nil || len(page) != 2 || page[0].InstanceKey != "" || page[1].InstanceKey != "k2" {
			t.Fatalf("page from the start = %+v, %v; want the own bucket then k2", page, err)
		}
		// The daily total is the container's sum over its own bucket and every instance.
		for _, key := range []string{"", "k2"} {
			if err := s.PriceWorkloadEnergyBucket(ctx, "wc_a", key, min0, 1, 0.5, routing.WorkloadEnergyMeasured); err != nil {
				t.Fatalf("price %q: %v", key, err)
			}
		}
		daily, err := s.WorkloadEnergyDaily(ctx, "wc_a", min0.Truncate(24*time.Hour), min0.Add(24*time.Hour))
		if err != nil || len(daily) != 1 {
			t.Fatalf("daily = %+v, %v", daily, err)
		}
		if d := daily[0]; !nearlyEqual(d.CPUSeconds, 7.5) || !nearlyEqual(d.EnergyWh, 4) || d.EnergySource != routing.WorkloadEnergyMeasured || d.InstanceKey != "" {
			t.Fatalf("daily = %+v, want cpu 7.5, 4 Wh, measured, no instance key", d)
		}
	})
}
