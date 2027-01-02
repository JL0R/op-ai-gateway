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

// TestConformanceManagerWorkloadFlagDefaultsOff pins the opt-in workload
// manager flag: off for a new co-manager, round-trips, independent of the
// other flags.
func TestConformanceManagerWorkloadFlagDefaultsOff(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Second)
		if err := s.CreateUser(ctx, User{ID: "usr_wf1", Email: "wf1@x", DisplayName: "wf1", Role: "user", Status: UserStatusActive, PreferredLanguage: "de", CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateUserGroup(ctx, UserGroup{ID: "ugrp_wf_sys", Tier: GroupTierSystem, Name: "Sys", CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateUserGroup(ctx, UserGroup{ID: "ugrp_wf_adm", Tier: GroupTierAdmin, Name: "Adm", ParentGroupID: "ugrp_wf_sys", CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
		if err := s.SetUserGroupManager(ctx, "ugrp_wf_adm", "usr_wf1"); err != nil {
			t.Fatal(err)
		}
		perms, err := s.UserGroupManagerPerms(ctx, "ugrp_wf_adm")
		if err != nil || len(perms) != 1 {
			t.Fatalf("perms = %+v err=%v", perms, err)
		}
		if perms[0].CanManageWorkloadServers || !perms[0].CanManageServers {
			t.Fatalf("defaults: workload=%v servers=%v, want false/true", perms[0].CanManageWorkloadServers, perms[0].CanManageServers)
		}
		p := perms[0]
		p.CanManageWorkloadServers = true
		if err := s.SetUserGroupManagerPermissions(ctx, "ugrp_wf_adm", p); err != nil {
			t.Fatal(err)
		}
		perms, _ = s.UserGroupManagerPerms(ctx, "ugrp_wf_adm")
		if !perms[0].CanManageWorkloadServers || perms[0].CanManageStorageServers || !perms[0].CanManageServers {
			t.Fatalf("after set: %+v, want workload on, storage off, servers on", perms[0])
		}
		p.CanManageWorkloadServers = false
		if err := s.SetUserGroupManagerPermissions(ctx, "ugrp_wf_adm", p); err != nil {
			t.Fatal(err)
		}
		perms, _ = s.UserGroupManagerPerms(ctx, "ugrp_wf_adm")
		if perms[0].CanManageWorkloadServers {
			t.Fatalf("flag did not clear: %+v", perms[0])
		}
	})
}

// TestConformanceWorkloadKindsRoundTrip pins replace/read in canonical order,
// clearing with an empty set, the invalid-set rejection and the unknown server.
func TestConformanceWorkloadKindsRoundTrip(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		srv := seedNarrowWriterServer(ctx, t, s, now)
		if err := s.UpdateServerRoles(ctx, srv.ID, []string{routing.ServerRoleWorkload}); err != nil {
			t.Fatal(err)
		}
		got, err := s.WorkloadKinds(ctx, srv.ID)
		if err != nil || got == nil || len(got) != 0 {
			t.Fatalf("initial kinds = %#v, %v; want empty non-nil", got, err)
		}
		in := []routing.WorkloadKind{{Kind: "vm", Hypervisor: "qemu"}, {Kind: "docker"}, {Kind: "native"}, {Kind: "Docker"}}
		if err := s.ReplaceWorkloadKinds(ctx, srv.ID, in); err != nil {
			t.Fatalf("replace: %v", err)
		}
		want := []routing.WorkloadKind{{Kind: "native"}, {Kind: "docker"}, {Kind: "vm", Hypervisor: "qemu"}}
		if got, err = s.WorkloadKinds(ctx, srv.ID); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("kinds = %v, %v; want %v", got, err, want)
		}
		if err := s.ReplaceWorkloadKinds(ctx, srv.ID, []routing.WorkloadKind{{Kind: "vm"}}); !errors.Is(err, routing.ErrWorkloadHypervisorRequired) {
			t.Fatalf("invalid set = %v, want ErrWorkloadHypervisorRequired", err)
		}
		if got, _ = s.WorkloadKinds(ctx, srv.ID); !reflect.DeepEqual(got, want) {
			t.Fatalf("rejected replace changed kinds to %v", got)
		}
		if err := s.ReplaceWorkloadKinds(ctx, srv.ID, []routing.WorkloadKind{{Kind: "docker"}}); err != nil {
			t.Fatal(err)
		}
		if got, _ = s.WorkloadKinds(ctx, srv.ID); !reflect.DeepEqual(got, []routing.WorkloadKind{{Kind: "docker"}}) {
			t.Fatalf("replace did not replace: %v", got)
		}
		if err := s.ReplaceWorkloadKinds(ctx, srv.ID, nil); err != nil {
			t.Fatal(err)
		}
		if got, err = s.WorkloadKinds(ctx, srv.ID); err != nil || got == nil || len(got) != 0 {
			t.Fatalf("after clear = %#v, %v; want empty non-nil", got, err)
		}
		if err := s.ReplaceWorkloadKinds(ctx, "srv_nope", []routing.WorkloadKind{{Kind: "docker"}}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown server = %v, want ErrNotFound", err)
		}
	})
}

// TestConformanceReplaceWorkloadKindsNeedsWorkloadRole pins that the replace
// re-checks the role in its own transaction: a server without the workload
// role is ErrNotFound and no row is written.
func TestConformanceReplaceWorkloadKindsNeedsWorkloadRole(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		srv := seedNarrowWriterServer(ctx, t, s, now)
		if err := s.ReplaceWorkloadKinds(ctx, srv.ID, []routing.WorkloadKind{{Kind: "docker"}}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("role-less server = %v, want ErrNotFound", err)
		}
		if got, err := s.WorkloadKinds(ctx, srv.ID); err != nil || len(got) != 0 {
			t.Fatalf("rows after rejected replace = %v, %v; want none", got, err)
		}
	})
}

// TestConformanceRemovingWorkloadRoleClearsKinds pins that dropping the
// workload role deletes the kinds, and re-adding the role does not bring them
// back.
func TestConformanceRemovingWorkloadRoleClearsKinds(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		srv := seedNarrowWriterServer(ctx, t, s, now)
		both := []string{routing.ServerRoleAI, routing.ServerRoleWorkload}
		if err := s.UpdateServerRoles(ctx, srv.ID, both); err != nil {
			t.Fatal(err)
		}
		if err := s.ReplaceWorkloadKinds(ctx, srv.ID, []routing.WorkloadKind{{Kind: "docker"}}); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.WorkloadKinds(ctx, srv.ID); len(got) != 1 {
			t.Fatalf("seeded kinds = %v, want 1", got)
		}
		if err := s.UpdateServerRoles(ctx, srv.ID, []string{routing.ServerRoleAI}); err != nil {
			t.Fatal(err)
		}
		if got, err := s.WorkloadKinds(ctx, srv.ID); err != nil || len(got) != 0 {
			t.Fatalf("after dropping workload: %v, %v; want empty", got, err)
		}
		if err := s.UpdateServerRoles(ctx, srv.ID, both); err != nil {
			t.Fatal(err)
		}
		if got, err := s.WorkloadKinds(ctx, srv.ID); err != nil || len(got) != 0 {
			t.Fatalf("after re-adding workload: %v, %v; want still empty", got, err)
		}
	})
}

// TestSetServerWorkloadIsolation pins the server's isolation policy: container
// by default, written only by SetServerWorkloadIsolation (UpdateAIServer keeps
// it), read back by every list reader, an unknown server is ErrNotFound.
func TestSetServerWorkloadIsolation(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		srv := seedNarrowWriterServer(ctx, t, s, now)
		if got, err := s.AIServerByID(ctx, srv.ID); err != nil || got.WorkloadIsolation != "container" {
			t.Fatalf("default = %q, %v; want container", got.WorkloadIsolation, err)
		}
		if err := s.SetServerWorkloadIsolation(ctx, srv.ID, routing.WorkloadIsolationVM); err != nil {
			t.Fatal(err)
		}
		got, err := s.AIServerByID(ctx, srv.ID)
		if err != nil || got.WorkloadIsolation != "vm" {
			t.Fatalf("isolation = %q, %v; want vm", got.WorkloadIsolation, err)
		}
		if got.Name != srv.Name || got.NetbirdIP != srv.NetbirdIP || got.WorkloadRouterPort != srv.WorkloadRouterPort {
			t.Fatalf("the narrow writer touched other columns: %+v", got)
		}
		list, err := s.AIServers(ctx)
		if err != nil || len(list) != 1 || list[0].WorkloadIsolation != "vm" {
			t.Fatalf("list = %+v, %v; want vm", list, err)
		}
		got.Name, got.WorkloadIsolation = "renamed", routing.WorkloadIsolationContainer
		if err := s.UpdateAIServer(ctx, got); err != nil {
			t.Fatal(err)
		}
		if got, _ = s.AIServerByID(ctx, srv.ID); got.Name != "renamed" || got.WorkloadIsolation != "vm" {
			t.Fatalf("UpdateAIServer changed the isolation: %q", got.WorkloadIsolation)
		}
		if err := s.SetServerWorkloadIsolation(ctx, srv.ID, routing.WorkloadIsolationContainer); err != nil {
			t.Fatal(err)
		}
		if got, _ = s.AIServerByID(ctx, srv.ID); got.WorkloadIsolation != "container" {
			t.Fatalf("isolation = %q; want container", got.WorkloadIsolation)
		}
		if err := s.SetServerWorkloadIsolation(ctx, "srv_nope", routing.WorkloadIsolationVM); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown server = %v, want ErrNotFound", err)
		}
	})
}

// TestSetServerStorageWorkloadImages pins the image storage mark: false by
// default, written only by SetServerStorageWorkloadImages (UpdateAIServer
// keeps it), read back by every list reader, an unknown server is
// ErrNotFound.
func TestSetServerStorageWorkloadImages(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		srv := seedNarrowWriterServer(ctx, t, s, now)
		if got, err := s.AIServerByID(ctx, srv.ID); err != nil || got.StorageWorkloadImages {
			t.Fatalf("default = %v, %v; want false", got.StorageWorkloadImages, err)
		}
		if err := s.SetServerStorageWorkloadImages(ctx, srv.ID, true); err != nil {
			t.Fatal(err)
		}
		got, err := s.AIServerByID(ctx, srv.ID)
		if err != nil || !got.StorageWorkloadImages {
			t.Fatalf("mark = %v, %v; want true", got.StorageWorkloadImages, err)
		}
		if got.Name != srv.Name || got.NetbirdIP != srv.NetbirdIP || got.WorkloadRouterPort != srv.WorkloadRouterPort {
			t.Fatalf("the narrow writer touched other columns: %+v", got)
		}
		list, err := s.AIServers(ctx)
		if err != nil || len(list) != 1 || !list[0].StorageWorkloadImages {
			t.Fatalf("list = %+v, %v; want the mark", list, err)
		}
		got.Name, got.StorageWorkloadImages = "renamed", false
		if err := s.UpdateAIServer(ctx, got); err != nil {
			t.Fatal(err)
		}
		if got, _ = s.AIServerByID(ctx, srv.ID); got.Name != "renamed" || !got.StorageWorkloadImages {
			t.Fatalf("UpdateAIServer changed the mark: %v", got.StorageWorkloadImages)
		}
		if err := s.SetServerStorageWorkloadImages(ctx, srv.ID, false); err != nil {
			t.Fatal(err)
		}
		if got, _ = s.AIServerByID(ctx, srv.ID); got.StorageWorkloadImages {
			t.Fatal("mark = true; want false")
		}
		if err := s.SetServerStorageWorkloadImages(ctx, "srv_nope", true); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown server = %v, want ErrNotFound", err)
		}
	})
}
