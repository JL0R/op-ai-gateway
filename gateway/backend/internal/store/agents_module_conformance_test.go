// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"errors"
	"op-ai-gateway/internal/routing"
	"testing"
	"time"
)

// TestConformanceManagerCreateOwnAgentsFlagDefaultsOff pins the opt-in
// can_create_own_agents flag of a co-manager row: off for a new row, round-
// trips, independent of the other flags (migration 158).
func TestConformanceManagerCreateOwnAgentsFlagDefaultsOff(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Second)
		if err := s.CreateUser(ctx, User{ID: "usr_ca1", Email: "ca1@x", DisplayName: "ca1", Role: "user", Status: UserStatusActive, PreferredLanguage: "de", CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateUserGroup(ctx, UserGroup{ID: "ugrp_ca_sys", Tier: GroupTierSystem, Name: "Sys", CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateUserGroup(ctx, UserGroup{ID: "ugrp_ca_adm", Tier: GroupTierAdmin, Name: "Adm", ParentGroupID: "ugrp_ca_sys", CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
		if err := s.SetUserGroupManager(ctx, "ugrp_ca_adm", "usr_ca1"); err != nil {
			t.Fatal(err)
		}
		perms, err := s.UserGroupManagerPerms(ctx, "ugrp_ca_adm")
		if err != nil || len(perms) != 1 {
			t.Fatalf("perms = %+v err=%v", perms, err)
		}
		if perms[0].CanCreateOwnAgents || !perms[0].CanManageServers {
			t.Fatalf("defaults: agents=%v servers=%v, want false/true", perms[0].CanCreateOwnAgents, perms[0].CanManageServers)
		}
		p := perms[0]
		p.CanCreateOwnAgents = true
		if err := s.SetUserGroupManagerPermissions(ctx, "ugrp_ca_adm", p); err != nil {
			t.Fatal(err)
		}
		perms, _ = s.UserGroupManagerPerms(ctx, "ugrp_ca_adm")
		if !perms[0].CanCreateOwnAgents || perms[0].CanManageWorkloadServers || !perms[0].CanManageServers {
			t.Fatalf("after set: %+v, want agents on, workload off, servers on", perms[0])
		}
		p.CanCreateOwnAgents = false
		if err := s.SetUserGroupManagerPermissions(ctx, "ugrp_ca_adm", p); err != nil {
			t.Fatal(err)
		}
		perms, _ = s.UserGroupManagerPerms(ctx, "ugrp_ca_adm")
		if perms[0].CanCreateOwnAgents {
			t.Fatalf("flag did not clear: %+v", perms[0])
		}
	})
}

// TestConformanceUserAgentsAllowedNarrowWriter pins the server opt-in: false
// by default, written only by SetServerUserAgentsAllowed (UpdateAIServer keeps
// it), an unknown server is ErrNotFound.
func TestConformanceUserAgentsAllowedNarrowWriter(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		srv := seedNarrowWriterServer(ctx, t, s, now)
		got, err := s.AIServerByID(ctx, srv.ID)
		if err != nil || got.UserAgentsAllowed {
			t.Fatalf("default = %v, %v; want false", got.UserAgentsAllowed, err)
		}
		if err := s.SetServerUserAgentsAllowed(ctx, srv.ID, true); err != nil {
			t.Fatal(err)
		}
		if got, _ = s.AIServerByID(ctx, srv.ID); !got.UserAgentsAllowed {
			t.Fatal("flag not set")
		}
		got.Name = "renamed"
		got.UserAgentsAllowed = false // a full update must not write it
		if err := s.UpdateAIServer(ctx, got); err != nil {
			t.Fatal(err)
		}
		if got, _ = s.AIServerByID(ctx, srv.ID); !got.UserAgentsAllowed || got.Name != "renamed" {
			t.Fatalf("UpdateAIServer touched the flag: %+v", got)
		}
		if err := s.SetServerUserAgentsAllowed(ctx, srv.ID, false); err != nil {
			t.Fatal(err)
		}
		if got, _ = s.AIServerByID(ctx, srv.ID); got.UserAgentsAllowed {
			t.Fatal("flag did not clear")
		}
		if err := s.SetServerUserAgentsAllowed(ctx, "srv_missing", true); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown server err = %v, want ErrNotFound", err)
		}
	})
}
