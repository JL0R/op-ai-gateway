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

func workloadContainerFixture(id, slug, serverID string, now time.Time) routing.WorkloadContainer {
	port, cpu := 8080, 1500
	return routing.WorkloadContainer{
		ID: id, Slug: slug, Name: "Name " + id, ServerID: serverID, Image: "registry.example.test/app@sha256:abc",
		Port: &port, HealthPath: "/healthz", Args: []string{"--serve", "--verbose"}, Env: map[string]string{"A": "1", "B": "two"},
		MemoryMB: 512, CPUMillis: &cpu, Mode: routing.WorkloadModeOnDemand, AdminState: routing.WorkloadAdminForceStopped,
		IdleTimeoutSeconds: 600, StartupTimeoutSeconds: 90, RegistryAuth: "enc:registry",
		CreatedBy: "usr_a", CreatedAt: now, UpdatedAt: now, WorkloadType: routing.WorkloadTypeMcp,
		Isolation: routing.WorkloadIsolationVM, ImageAutoUpdate: true,
		Volumes: []routing.WorkloadVolume{
			{Name: "data", MountPath: "/var/lib/data", Pause: true, PreSnapshot: []string{"pg_dump", "-f", "/var/lib/data/dump.sql"}, SyncIntervalSeconds: 60},
			{Name: "cache", MountPath: "/srv/cache", SyncIntervalSeconds: 300},
		},
	}
}

func seedWorkloadServer(ctx context.Context, t *testing.T, s routing.Store, id string, now time.Time) {
	t.Helper()
	if err := s.CreateAIServer(ctx, routing.AIServer{
		ID: id, Name: id, Domain: id + ".example.test", Provider: routing.ProviderMock, Endpoint: "mock://" + id,
		Status: routing.ServerStatusActive, HealthStatus: routing.HealthHealthy,
		Roles: []string{routing.ServerRoleWorkload}, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("create server %s: %v", id, err)
	}
}

// TestConformanceWorkloadContainerCRUD pins create, read by id and slug, list,
// update (slug, creator and created_at stay), the optional columns reading
// back empty, delete, the duplicate slug and the unknown id.
func TestConformanceWorkloadContainerCRUD(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		seedWorkloadServer(ctx, t, s, "srv_a", now)
		seedWorkloadServer(ctx, t, s, "srv_b", now)

		a := workloadContainerFixture("wc_a", "alpha", "srv_a", now)
		if err := s.CreateWorkloadContainer(ctx, a); err != nil {
			t.Fatalf("create: %v", err)
		}
		if err := s.CreateWorkloadContainer(ctx, workloadContainerFixture("wc_dup", "alpha", "srv_a", now)); !errors.Is(err, ErrConflict) {
			t.Fatalf("duplicate slug = %v, want ErrConflict", err)
		}
		if err := s.CreateWorkloadContainer(ctx, workloadContainerFixture("wc_nosrv", "nosrv", "srv_missing", now)); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown server = %v, want ErrNotFound", err)
		}
		bare := routing.WorkloadContainer{
			ID: "wc_b", Slug: "bravo", Name: "Bare", ServerID: "srv_b", Image: "img@sha256:def", MemoryMB: 64,
			Mode: routing.WorkloadModeManual, CreatedAt: now, UpdatedAt: now,
		}
		if err := s.CreateWorkloadContainer(ctx, bare); err != nil {
			t.Fatalf("create bare: %v", err)
		}

		got, err := s.WorkloadContainer(ctx, "wc_a")
		if err != nil || !reflect.DeepEqual(got, a) {
			t.Fatalf("by id = %+v, %v; want %+v", got, err, a)
		}
		if bySlug, err := s.WorkloadContainerBySlug(ctx, "alpha"); err != nil || !reflect.DeepEqual(bySlug, a) {
			t.Fatalf("by slug = %+v, %v", bySlug, err)
		}
		gotBare, err := s.WorkloadContainer(ctx, "wc_b")
		if err != nil || gotBare.Port != nil || gotBare.CPUMillis != nil || gotBare.HealthPath != "" || gotBare.RegistryAuth != "" ||
			gotBare.Args == nil || len(gotBare.Args) != 0 || gotBare.Env == nil || len(gotBare.Env) != 0 ||
			gotBare.Volumes == nil || len(gotBare.Volumes) != 0 {
			t.Fatalf("bare = %+v, %v; want nil port/cpu, empty strings, non-nil empty args/env/volumes", gotBare, err)
		}
		if _, err := s.WorkloadContainer(ctx, "wc_nope"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown id = %v", err)
		}
		if _, err := s.WorkloadContainerBySlug(ctx, "nope"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown slug = %v", err)
		}

		all, err := s.WorkloadContainers(ctx)
		if err != nil || len(all) != 2 || all[0].ID != "wc_a" || all[1].ID != "wc_b" {
			t.Fatalf("list = %+v, %v", all, err)
		}
		byServer, err := s.WorkloadContainersByServer(ctx, "srv_b")
		if err != nil || len(byServer) != 1 || byServer[0].ID != "wc_b" {
			t.Fatalf("by server = %+v, %v", byServer, err)
		}
		if none, err := s.WorkloadContainersByServer(ctx, "srv_none"); err != nil || none == nil || len(none) != 0 {
			t.Fatalf("by unknown server = %#v, %v; want empty non-nil", none, err)
		}

		later := now.Add(time.Hour)
		upd := a
		upd.Name, upd.ServerID, upd.Slug, upd.CreatedBy, upd.CreatedAt = "Renamed", "srv_b", "changed-slug", "usr_other", later
		upd.Port, upd.CPUMillis, upd.HealthPath, upd.RegistryAuth = nil, nil, "", ""
		upd.Args, upd.Env, upd.AdminState, upd.UpdatedAt = []string{"x"}, map[string]string{"C": "3"}, "", later
		upd.Volumes = []routing.WorkloadVolume{{Name: "other", MountPath: "/data", Pause: true, SyncIntervalSeconds: 30}}
		if err := s.UpdateWorkloadContainer(ctx, upd); err != nil {
			t.Fatalf("update: %v", err)
		}
		want := upd
		want.Slug, want.CreatedBy, want.CreatedAt = a.Slug, a.CreatedBy, a.CreatedAt
		if got, err = s.WorkloadContainer(ctx, "wc_a"); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("after update = %+v, %v; want %+v", got, err, want)
		}
		if err := s.UpdateWorkloadContainer(ctx, workloadContainerFixture("wc_nope", "nope", "srv_a", now)); !errors.Is(err, ErrNotFound) {
			t.Fatalf("update unknown = %v", err)
		}

		if err := s.DeleteWorkloadContainer(ctx, "wc_a"); err != nil {
			t.Fatalf("delete: %v", err)
		}
		if _, err := s.WorkloadContainer(ctx, "wc_a"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("after delete = %v", err)
		}
		if err := s.DeleteWorkloadContainer(ctx, "wc_a"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("second delete = %v, want ErrNotFound", err)
		}
		if err := s.CreateWorkloadContainer(ctx, workloadContainerFixture("wc_c", "alpha", "srv_a", now)); err != nil {
			t.Fatalf("slug is not reusable after delete: %v", err)
		}
	})
}

// TestConformanceWorkloadContainerSecretsReplace pins set, clear and re-set,
// the values as stored, and the unknown container.
func TestConformanceWorkloadContainerSecretsReplace(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		seedWorkloadServer(ctx, t, s, "srv_a", now)
		if err := s.CreateWorkloadContainer(ctx, workloadContainerFixture("wc_a", "alpha", "srv_a", now)); err != nil {
			t.Fatal(err)
		}
		if got, err := s.WorkloadContainerSecrets(ctx, "wc_a"); err != nil || got == nil || len(got) != 0 {
			t.Fatalf("initial = %#v, %v; want empty non-nil", got, err)
		}
		if err := s.ReplaceWorkloadContainerSecrets(ctx, "wc_a", map[string]string{"TOKEN": "enc:one", "DB": "enc:two"}, nil); err != nil {
			t.Fatal(err)
		}
		want := []routing.WorkloadContainerSecret{{Name: "DB", Value: "enc:two"}, {Name: "TOKEN", Value: "enc:one"}}
		if got, err := s.WorkloadContainerSecrets(ctx, "wc_a"); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("after set = %v, %v; want %v", got, err, want)
		}
		if err := s.ReplaceWorkloadContainerSecrets(ctx, "wc_a", nil, []string{"DB", "NEVER_SET"}); err != nil {
			t.Fatal(err)
		}
		want = []routing.WorkloadContainerSecret{{Name: "TOKEN", Value: "enc:one"}}
		if got, _ := s.WorkloadContainerSecrets(ctx, "wc_a"); !reflect.DeepEqual(got, want) {
			t.Fatalf("after clear = %v, want %v", got, want)
		}
		if err := s.ReplaceWorkloadContainerSecrets(ctx, "wc_a", map[string]string{"DB": "enc:three", "TOKEN": "enc:four"}, nil); err != nil {
			t.Fatal(err)
		}
		want = []routing.WorkloadContainerSecret{{Name: "DB", Value: "enc:three"}, {Name: "TOKEN", Value: "enc:four"}}
		if got, _ := s.WorkloadContainerSecrets(ctx, "wc_a"); !reflect.DeepEqual(got, want) {
			t.Fatalf("after re-set = %v, want %v", got, want)
		}
		if err := s.ReplaceWorkloadContainerSecrets(ctx, "wc_nope", map[string]string{"X": "enc:x"}, nil); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown container = %v, want ErrNotFound", err)
		}
		if err := s.DeleteWorkloadContainer(ctx, "wc_a"); err != nil {
			t.Fatal(err)
		}
		if got, err := s.WorkloadContainerSecrets(ctx, "wc_a"); err != nil || len(got) != 0 {
			t.Fatalf("secrets after the container delete = %v, %v; want none", got, err)
		}
	})
}

// TestConformanceResourceGroupContainers pins the idempotent link, the unlink,
// both lookups, the multi-group lookup and both cascades.
func TestConformanceResourceGroupContainers(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		seedWorkloadServer(ctx, t, s, "srv_a", now)
		for _, c := range []routing.WorkloadContainer{
			workloadContainerFixture("wc_a", "alpha", "srv_a", now),
			workloadContainerFixture("wc_b", "bravo", "srv_a", now),
		} {
			if err := s.CreateWorkloadContainer(ctx, c); err != nil {
				t.Fatal(err)
			}
		}
		for _, id := range []string{"rg_1", "rg_2", "rg_3"} {
			if err := s.CreateResourceGroup(ctx, routing.ResourceGroup{ID: id, Name: id, Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
				t.Fatal(err)
			}
		}
		for _, link := range [][2]string{{"rg_1", "wc_a"}, {"rg_1", "wc_a"}, {"rg_1", "wc_b"}, {"rg_2", "wc_a"}} {
			if err := s.SetResourceGroupContainer(ctx, link[0], link[1]); err != nil {
				t.Fatalf("link %v: %v", link, err)
			}
		}
		if err := s.SetResourceGroupContainer(ctx, "rg_missing", "wc_a"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown group = %v, want ErrNotFound", err)
		}
		if err := s.SetResourceGroupContainer(ctx, "rg_1", "wc_missing"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown container = %v, want ErrNotFound", err)
		}

		if got, err := s.ResourceGroupContainers(ctx, "rg_1"); err != nil || len(got) != 2 {
			t.Fatalf("rg_1 containers = %v, %v; want 2 (idempotent link)", got, err)
		}
		if got, err := s.ResourceGroupContainers(ctx, "rg_3"); err != nil || got == nil || len(got) != 0 {
			t.Fatalf("rg_3 containers = %#v, %v; want empty non-nil", got, err)
		}
		groups, err := s.ResourceGroupsByContainer(ctx, "wc_a")
		if err != nil || len(groups) != 2 || groups[0].ID != "rg_1" || groups[1].ID != "rg_2" {
			t.Fatalf("groups by container = %+v, %v", groups, err)
		}
		ids, err := s.ContainerIDsInResourceGroups(ctx, []string{"rg_1", "rg_2", "rg_3"})
		if err != nil || !reflect.DeepEqual(ids, []string{"wc_a", "wc_b"}) {
			t.Fatalf("ids in groups = %v, %v; want [wc_a wc_b] distinct", ids, err)
		}
		if ids, err = s.ContainerIDsInResourceGroups(ctx, []string{"rg_2", "rg_3"}); err != nil || !reflect.DeepEqual(ids, []string{"wc_a"}) {
			t.Fatalf("ids in rg_2+rg_3 = %v, %v", ids, err)
		}
		if ids, err = s.ContainerIDsInResourceGroups(ctx, nil); err != nil || ids == nil || len(ids) != 0 {
			t.Fatalf("ids in no groups = %#v, %v; want empty non-nil", ids, err)
		}

		if err := s.RemoveResourceGroupContainer(ctx, "rg_1", "wc_b"); err != nil {
			t.Fatal(err)
		}
		if err := s.RemoveResourceGroupContainer(ctx, "rg_1", "wc_b"); err != nil {
			t.Fatalf("second unlink = %v, want a no-op", err)
		}
		if got, _ := s.ResourceGroupContainers(ctx, "rg_1"); !reflect.DeepEqual(got, []string{"wc_a"}) {
			t.Fatalf("after unlink = %v", got)
		}

		if err := s.DeleteResourceGroup(ctx, "rg_2"); err != nil {
			t.Fatal(err)
		}
		if groups, _ = s.ResourceGroupsByContainer(ctx, "wc_a"); len(groups) != 1 || groups[0].ID != "rg_1" {
			t.Fatalf("groups after the group delete = %+v, want [rg_1]", groups)
		}
		if err := s.DeleteWorkloadContainer(ctx, "wc_a"); err != nil {
			t.Fatal(err)
		}
		if got, err := s.ResourceGroupContainers(ctx, "rg_1"); err != nil || len(got) != 0 {
			t.Fatalf("links after the container delete = %v, %v; want none", got, err)
		}
		if _, err := s.ResourceGroupByID(ctx, "rg_1"); err != nil {
			t.Fatalf("the group must survive: %v", err)
		}
	})
}

// TestConformanceSetServerWorkloadRouter pins the narrow router writer: it
// sets port and sealed token, UpdateAIServer leaves them alone, and an unknown
// server is ErrNotFound.
func TestConformanceSetServerWorkloadRouter(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		srv := seedNarrowWriterServer(ctx, t, s, now)
		if got, err := s.AIServerByID(ctx, srv.ID); err != nil || got.WorkloadRouterPort != 0 || got.WorkloadRouterToken != "" {
			t.Fatalf("initial router = %d %q, %v", got.WorkloadRouterPort, got.WorkloadRouterToken, err)
		}
		if err := s.SetServerWorkloadRouter(ctx, srv.ID, 8790, "enc:tok"); err != nil {
			t.Fatal(err)
		}
		got, err := s.AIServerByID(ctx, srv.ID)
		if err != nil || got.WorkloadRouterPort != 8790 || got.WorkloadRouterToken != "enc:tok" {
			t.Fatalf("router = %d %q, %v", got.WorkloadRouterPort, got.WorkloadRouterToken, err)
		}
		if got.Name != srv.Name || got.NetbirdIP != srv.NetbirdIP {
			t.Fatalf("the narrow writer touched other columns: %+v", got)
		}
		got.Name = "renamed"
		got.WorkloadRouterPort, got.WorkloadRouterToken = 1, "enc:stale"
		if err := s.UpdateAIServer(ctx, got); err != nil {
			t.Fatal(err)
		}
		if got, _ = s.AIServerByID(ctx, srv.ID); got.Name != "renamed" || got.WorkloadRouterPort != 8790 || got.WorkloadRouterToken != "enc:tok" {
			t.Fatalf("UpdateAIServer changed the router: %d %q", got.WorkloadRouterPort, got.WorkloadRouterToken)
		}
		if err := s.SetServerWorkloadRouter(ctx, "srv_nope", 8790, "enc:x"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown server = %v, want ErrNotFound", err)
		}
	})
}

// TestWorkloadContainerIsolationRoundTrip pins the definition's isolation
// across create and update: "vm" reads back "vm", the update to "container"
// reads back "container", and an unset one is stored as container.
func TestWorkloadContainerIsolationRoundTrip(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		seedWorkloadServer(ctx, t, s, "srv_iso", now)
		c := workloadContainerFixture("wc_iso", "iso", "srv_iso", now)
		c.Isolation = routing.WorkloadIsolationVM
		if err := s.CreateWorkloadContainer(ctx, c); err != nil {
			t.Fatal(err)
		}
		if got, err := s.WorkloadContainer(ctx, "wc_iso"); err != nil || got.Isolation != "vm" {
			t.Fatalf("created isolation = %q, %v; want vm", got.Isolation, err)
		}
		c.Isolation = routing.WorkloadIsolationContainer
		if err := s.UpdateWorkloadContainer(ctx, c); err != nil {
			t.Fatal(err)
		}
		if got, err := s.WorkloadContainer(ctx, "wc_iso"); err != nil || got.Isolation != "container" {
			t.Fatalf("updated isolation = %q, %v; want container", got.Isolation, err)
		}
		unset := workloadContainerFixture("wc_unset", "unset", "srv_iso", now)
		unset.Isolation = ""
		if err := s.CreateWorkloadContainer(ctx, unset); err != nil {
			t.Fatal(err)
		}
		if got, err := s.WorkloadContainer(ctx, "wc_unset"); err != nil || got.Isolation != "container" {
			t.Fatalf("unset isolation = %q, %v; want container", got.Isolation, err)
		}
	})
}
