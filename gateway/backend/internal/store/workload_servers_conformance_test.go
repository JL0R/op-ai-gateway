// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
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
