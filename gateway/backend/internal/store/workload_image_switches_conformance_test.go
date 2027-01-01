// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"errors"
	"op-ai-gateway/internal/routing"
	"reflect"
	"testing"
	"time"
)

func workloadImageSwitchFixture(id, containerID string, created time.Time) routing.WorkloadImageSwitch {
	return routing.WorkloadImageSwitch{
		ID: id, ContainerID: containerID, ServerID: "srv_a", ImageName: "app",
		FromImage: "op-images.invalid/app@sha256:aaa", ToImage: "op-images.invalid/app@sha256:bbb",
		Mode: routing.WorkloadImageSwitchManual, State: routing.WorkloadImageSwitchQueued,
		InitiatedBy: "usr_a", ErrorCode: "", CreatedAt: created, UpdatedAt: created,
	}
}

// TestConformanceWorkloadImageSwitches pins create, update, get, the newest
// first list per container, the open list (queued and waiting_idle, oldest
// first), the set-once first start and the unknown id.
func TestConformanceWorkloadImageSwitches(t *testing.T) {
	t0 := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()

		a := workloadImageSwitchFixture("wis_a", "wc_1", t0)
		b := workloadImageSwitchFixture("wis_b", "wc_1", t0.Add(time.Minute))
		b.State = routing.WorkloadImageSwitchWaitingIdle
		b.Mode = routing.WorkloadImageSwitchAuto
		c := workloadImageSwitchFixture("wis_c", "wc_2", t0.Add(2*time.Minute))
		d := workloadImageSwitchFixture("wis_d", "wc_1", t0.Add(3*time.Minute))
		d.State = routing.WorkloadImageSwitchApplied
		applied := t0.Add(4 * time.Minute)
		d.AppliedAt = &applied
		started := t0.Add(4*time.Minute + 30*time.Second)
		d.FirstStartedAt = &started
		for _, sw := range []routing.WorkloadImageSwitch{c, a, d, b} {
			if err := s.CreateWorkloadImageSwitch(ctx, sw); err != nil {
				t.Fatalf("create %s: %v", sw.ID, err)
			}
		}

		got, err := s.WorkloadImageSwitch(ctx, "wis_d")
		if err != nil || !reflect.DeepEqual(got, d) {
			t.Fatalf("get = %+v, %v; want %+v", got, err, d)
		}
		gotA, err := s.WorkloadImageSwitch(ctx, "wis_a")
		if err != nil || gotA.AppliedAt != nil {
			t.Fatalf("get a = %+v, %v; want AppliedAt nil", gotA, err)
		}
		if _, err := s.WorkloadImageSwitch(ctx, "wis_missing"); !errors.Is(err, routing.ErrWorkloadImageSwitchNotFound) {
			t.Fatalf("get unknown = %v, want ErrWorkloadImageSwitchNotFound", err)
		}

		list, err := s.WorkloadImageSwitchesByContainer(ctx, "wc_1")
		if err != nil || len(list) != 3 || list[0].ID != "wis_d" || list[1].ID != "wis_b" || list[2].ID != "wis_a" {
			t.Fatalf("by container = %+v, %v; want d, b, a", list, err)
		}
		none, err := s.WorkloadImageSwitchesByContainer(ctx, "wc_none")
		if err != nil || none == nil || len(none) != 0 {
			t.Fatalf("by unknown container = %#v, %v; want the empty list", none, err)
		}

		open, err := s.OpenWorkloadImageSwitches(ctx)
		if err != nil || len(open) != 3 || open[0].ID != "wis_a" || open[1].ID != "wis_b" || open[2].ID != "wis_c" {
			t.Fatalf("open = %+v, %v; want a, b, c", open, err)
		}

		// Update writes state, error code, applied_at and updated_at; the
		// identity columns stay.
		upd := a
		upd.State = routing.WorkloadImageSwitchFailed
		upd.ErrorCode = "agent_unreachable"
		upd.UpdatedAt = t0.Add(5 * time.Minute)
		done := t0.Add(5 * time.Minute)
		upd.AppliedAt = &done
		if err := s.UpdateWorkloadImageSwitch(ctx, upd); err != nil {
			t.Fatalf("update: %v", err)
		}
		if got, err := s.WorkloadImageSwitch(ctx, "wis_a"); err != nil || !reflect.DeepEqual(got, upd) {
			t.Fatalf("after update = %+v, %v; want %+v", got, err, upd)
		}
		open, err = s.OpenWorkloadImageSwitches(ctx)
		if err != nil || len(open) != 2 || open[0].ID != "wis_b" || open[1].ID != "wis_c" {
			t.Fatalf("open after update = %+v, %v; want b, c", open, err)
		}

		// The first start is set once: a note on a switch that has one (d,
		// created with it) keeps it, the first note on one without (b) sets
		// it, a later note keeps the first, an update does not touch it, and
		// an unknown id is not found.
		if got, err := s.NoteWorkloadImageSwitchFirstStart(ctx, "wis_d", t0.Add(time.Hour)); err != nil || !got.Equal(started) {
			t.Fatalf("note on d = %v, %v; want the created %v", got, err, started)
		}
		first := t0.Add(6 * time.Minute)
		if got, err := s.NoteWorkloadImageSwitchFirstStart(ctx, "wis_b", first); err != nil || !got.Equal(first) {
			t.Fatalf("note first start = %v, %v; want %v", got, err, first)
		}
		if got, err := s.NoteWorkloadImageSwitchFirstStart(ctx, "wis_b", first.Add(time.Hour)); err != nil || !got.Equal(first) {
			t.Fatalf("second note = %v, %v; want the first %v", got, err, first)
		}
		updB := b
		updB.UpdatedAt = t0.Add(7 * time.Minute)
		if err := s.UpdateWorkloadImageSwitch(ctx, updB); err != nil {
			t.Fatalf("update b: %v", err)
		}
		if got, err := s.WorkloadImageSwitch(ctx, "wis_b"); err != nil || got.FirstStartedAt == nil || !got.FirstStartedAt.Equal(first) {
			t.Fatalf("b after update = %+v, %v; want first start %v", got, err, first)
		}
		if _, err := s.NoteWorkloadImageSwitchFirstStart(ctx, "wis_missing", first); !errors.Is(err, routing.ErrWorkloadImageSwitchNotFound) {
			t.Fatalf("note unknown = %v, want ErrWorkloadImageSwitchNotFound", err)
		}

		missing := workloadImageSwitchFixture("wis_missing", "wc_1", t0)
		if err := s.UpdateWorkloadImageSwitch(ctx, missing); !errors.Is(err, routing.ErrWorkloadImageSwitchNotFound) {
			t.Fatalf("update unknown = %v, want ErrWorkloadImageSwitchNotFound", err)
		}
		if err := s.CreateWorkloadImageSwitch(ctx, a); err == nil {
			t.Fatal("duplicate id created")
		}
	})
}

// TestConformanceWorkloadContainerImageAutoUpdate round-trips the flag
// through create, update and the by-server list.
func TestConformanceWorkloadContainerImageAutoUpdate(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		seedWorkloadServer(ctx, t, s, "srv_a", now)
		c := workloadContainerFixture("wc_a", "alpha", "srv_a", now)
		c.ImageAutoUpdate = true
		if err := s.CreateWorkloadContainer(ctx, c); err != nil {
			t.Fatalf("create: %v", err)
		}
		got, err := s.WorkloadContainer(ctx, "wc_a")
		if err != nil || !got.ImageAutoUpdate {
			t.Fatalf("after create = %+v, %v; want ImageAutoUpdate", got, err)
		}
		c.ImageAutoUpdate = false
		if err := s.UpdateWorkloadContainer(ctx, c); err != nil {
			t.Fatalf("update off: %v", err)
		}
		if got, err := s.WorkloadContainer(ctx, "wc_a"); err != nil || got.ImageAutoUpdate {
			t.Fatalf("after update off = %+v, %v", got, err)
		}
		c.ImageAutoUpdate = true
		if err := s.UpdateWorkloadContainer(ctx, c); err != nil {
			t.Fatalf("update on: %v", err)
		}
		list, err := s.WorkloadContainersByServer(ctx, "srv_a")
		if err != nil || len(list) != 1 || !list[0].ImageAutoUpdate {
			t.Fatalf("by server = %+v, %v; want ImageAutoUpdate", list, err)
		}
	})
}

// TestConformanceWorkloadImageProblemDismissals pins the dismissal upsert
// (a key dismissed again takes the new time) and the map of every
// dismissal, empty but not nil before any.
func TestConformanceWorkloadImageProblemDismissals(t *testing.T) {
	t0 := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		none, err := s.WorkloadImageProblemDismissals(ctx)
		if err != nil || none == nil || len(none) != 0 {
			t.Fatalf("before any = %#v, %v; want the empty map", none, err)
		}
		a := "auto_rollback|srv_a|sha256:1|crashed|wis_1"
		b := "drift_reset|srv_a|sha256:1"
		if err := s.DismissWorkloadImageProblem(ctx, a, "usr_a", t0); err != nil {
			t.Fatal(err)
		}
		// A time in another zone is stored, and read back, in UTC.
		if err := s.DismissWorkloadImageProblem(ctx, b, "usr_b", t0.Add(time.Minute).In(time.FixedZone("UTC+1", 3600))); err != nil {
			t.Fatal(err)
		}
		if err := s.DismissWorkloadImageProblem(ctx, a, "usr_c", t0.Add(2*time.Minute)); err != nil {
			t.Fatal(err)
		}
		got, err := s.WorkloadImageProblemDismissals(ctx)
		want := map[string]time.Time{a: t0.Add(2 * time.Minute), b: t0.Add(time.Minute)}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("dismissals = %v, %v; want %v", got, err, want)
		}
		// The map is the caller's: changing it changes nothing stored.
		delete(got, a)
		if again, err := s.WorkloadImageProblemDismissals(ctx); err != nil || len(again) != 2 {
			t.Fatalf("after changing the returned map = %v, %v", again, err)
		}
	})
}
