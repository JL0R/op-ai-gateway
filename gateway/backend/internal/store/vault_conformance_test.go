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

// vaultEntryFixture carries a distinct non-zero value in every column.
func vaultEntryFixture(id, name string, owner *string) routing.VaultEntry {
	return routing.VaultEntry{
		ID: id, OwnerUserID: owner, Name: name, Kind: routing.VaultKindGit, Value: "enc:" + id, Version: 3,
		Host: "git.example.test", PathPrefix: "org/", Username: "x-access-token", AllowPush: true,
		BaseURL: "https://api.example.test", HeaderName: "X-Api-Key", HeaderPrefix: "Token ",
		AllowPrivateAddress: true, ReleaseAllowed: true, ReleaseEnv: "GIT_TOKEN",
		CreatedAt: agentTestNow, UpdatedAt: agentTestNow,
	}
}

// TestVaultStoreConformance pins, on the memory store and both SQL dialects,
// the entry CRUD per owner (nil owner = shared), the grants to agent templates,
// the group links and the newest-first access log.
func TestVaultStoreConformance(t *testing.T) {
	forEachRoutingStoreSeeded(t, func(t *testing.T, s *SQLStore) { seedAgentSQL(t, s) }, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := agentTestNow
		seedAgentBase(ctx, t, s)
		for _, a := range []routing.AgentTemplate{agentTemplateFixture("agt_a", "alpha", "wc_1"), agentTemplateFixture("agt_b", "beta", "wc_2")} {
			if _, err := s.CreateAgentTemplate(ctx, a); err != nil {
				t.Fatal(err)
			}
		}
		u1, u2 := "u_1", "u_2"

		e1 := vaultEntryFixture("vlt_1", "alpha", &u1)
		if got, err := s.CreateVaultEntry(ctx, e1); err != nil || !reflect.DeepEqual(got, e1) {
			t.Fatalf("create = %+v, %v; want %+v", got, err, e1)
		}
		if got, err := s.VaultEntryByID(ctx, "vlt_1"); err != nil || !reflect.DeepEqual(got, e1) {
			t.Fatalf("by id = %+v, %v", got, err)
		}
		if _, err := s.CreateVaultEntry(ctx, vaultEntryFixture("vlt_dup", "alpha", &u1)); !errors.Is(err, ErrConflict) {
			t.Fatalf("same name, same owner = %v, want ErrConflict", err)
		}
		if _, err := s.CreateVaultEntry(ctx, vaultEntryFixture("vlt_2", "alpha", &u2)); err != nil {
			t.Fatalf("same name, other owner = %v", err)
		}
		shared := vaultEntryFixture("vlt_3", "alpha", nil)
		if got, err := s.CreateVaultEntry(ctx, shared); err != nil || got.OwnerUserID != nil {
			t.Fatalf("shared entry = %+v, %v", got, err)
		}
		if _, err := s.CreateVaultEntry(ctx, vaultEntryFixture("vlt_dup2", "alpha", nil)); !errors.Is(err, ErrConflict) {
			t.Fatalf("same name, both shared = %v, want ErrConflict", err)
		}
		if _, err := s.CreateVaultEntry(ctx, vaultEntryFixture("vlt_4", "bravo", &u1)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.VaultEntryByID(ctx, "vlt_none"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown entry = %v", err)
		}
		if err := s.SetTokenVaultEntries(ctx, "tok_ghost", []string{"vlt_1"}); err != nil {
			t.Fatalf("unknown token = %v, want nil (a no-op on every store)", err)
		}
		own, err := s.VaultEntriesByOwner(ctx, &u1)
		if err != nil || len(own) != 2 || own[0].ID != "vlt_1" || own[1].ID != "vlt_4" {
			t.Fatalf("u_1 entries = %+v, %v", own, err)
		}
		if sh, err := s.VaultEntriesByOwner(ctx, nil); err != nil || len(sh) != 1 || sh[0].ID != "vlt_3" {
			t.Fatalf("shared entries = %+v, %v", sh, err)
		}
		if none, err := s.VaultEntriesByOwner(ctx, new(string)); err != nil || none == nil || len(none) != 0 {
			t.Fatalf("unknown owner = %v, %v; want empty non-nil", none, err)
		}

		upd := e1
		upd.OwnerUserID, upd.Name, upd.CreatedAt = &u2, "renamed", now.Add(time.Hour)
		upd.Kind, upd.Value, upd.Version, upd.Host, upd.PathPrefix = routing.VaultKindHTTP, "enc:new", 4, "h2.example.test", "org/repo"
		upd.Username, upd.AllowPush, upd.BaseURL, upd.HeaderName, upd.HeaderPrefix = "bob", false, "https://b.example.test", "Authorization", "Bearer "
		upd.AllowPrivateAddress, upd.ReleaseAllowed, upd.ReleaseEnv, upd.UpdatedAt = false, false, "OTHER_ENV", now.Add(time.Minute)
		want := upd
		want.OwnerUserID, want.Name, want.CreatedAt = &u1, "alpha", now
		if got, err := s.UpdateVaultEntry(ctx, upd); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("update = %+v, %v; want %+v (owner, name and created_at kept)", got, err, want)
		}
		if _, err := s.UpdateVaultEntry(ctx, vaultEntryFixture("vlt_none", "x", nil)); !errors.Is(err, ErrNotFound) {
			t.Fatalf("update unknown = %v", err)
		}

		// Grants.
		if err := s.SetVaultEntryAgents(ctx, "vlt_1", []string{"agt_b", "agt_a"}); err != nil {
			t.Fatal(err)
		}
		if got, err := s.VaultEntryAgents(ctx, "vlt_1"); err != nil || !reflect.DeepEqual(got, []string{"agt_a", "agt_b"}) {
			t.Fatalf("grants = %v, %v", got, err)
		}
		if err := s.SetVaultEntryAgents(ctx, "vlt_1", []string{"agt_missing"}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown template = %v", err)
		}
		if err := s.SetVaultEntryAgents(ctx, "vlt_none", []string{"agt_a"}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown entry = %v", err)
		}
		if got, _ := s.VaultEntryAgents(ctx, "vlt_1"); !reflect.DeepEqual(got, []string{"agt_a", "agt_b"}) {
			t.Fatalf("a refused set changed the grants: %v", got)
		}
		if got, err := s.VaultEntryAgents(ctx, "vlt_4"); err != nil || got == nil || len(got) != 0 {
			t.Fatalf("no grants = %v, %v; want empty non-nil", got, err)
		}
		if err := s.SetVaultEntryAgents(ctx, "vlt_4", []string{"agt_a"}); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteAgentTemplate(ctx, "agt_b"); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.VaultEntryAgents(ctx, "vlt_1"); !reflect.DeepEqual(got, []string{"agt_a"}) {
			t.Fatalf("grants after the template delete = %v, want agt_a only", got)
		}

		// Groups.
		seedMcpResourceGroups(ctx, t, s, now, "rg_1", "rg_2")
		if err := s.SetVaultEntryResourceGroups(ctx, "vlt_3", []string{"rg_1", "rg_2"}); err != nil {
			t.Fatal(err)
		}
		if err := s.SetVaultEntryResourceGroups(ctx, "vlt_4", []string{"rg_2"}); err != nil {
			t.Fatal(err)
		}
		if ids, err := s.VaultEntryIDsInResourceGroups(ctx, []string{"rg_2"}); err != nil || !reflect.DeepEqual(ids, []string{"vlt_3", "vlt_4"}) {
			t.Fatalf("ids in rg_2 = %v, %v", ids, err)
		}
		if ids, err := s.VaultEntryIDsInResourceGroups(ctx, nil); err != nil || ids == nil || len(ids) != 0 {
			t.Fatalf("no groups = %v, %v", ids, err)
		}
		if err := s.SetVaultEntryResourceGroups(ctx, "vlt_3", []string{"rg_missing"}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown group = %v", err)
		}

		// Token selection.
		if err := s.SetTokenVaultEntries(ctx, "tok_1", []string{"vlt_4", "vlt_1"}); err != nil {
			t.Fatal(err)
		}
		if got, err := s.TokenVaultEntries(ctx, "tok_1"); err != nil || !reflect.DeepEqual(got, []string{"vlt_1", "vlt_4"}) {
			t.Fatalf("token entries = %v, %v", got, err)
		}
		if err := s.SetTokenVaultEntries(ctx, "tok_1", []string{"vlt_none"}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown entry = %v", err)
		}

		// Access log: newest first, limited, never cascaded.
		for i := 0; i < 5; i++ {
			a := routing.VaultAccess{
				ID: "vac_" + string(rune('a'+i)), EntryID: "vlt_1", EntryName: "alpha", AgentSessionID: "ags_1", UserID: "u_1",
				Kind: routing.VaultAccessGitFetch, Outcome: "ok", Bytes: int64(100 + i), At: now.Add(time.Duration(i) * time.Minute),
			}
			if err := s.AppendVaultAccess(ctx, a); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.AppendVaultAccess(ctx, routing.VaultAccess{EntryID: "vlt_4", EntryName: "bravo", Kind: routing.VaultAccessReleaseEnv, Outcome: "ok", At: now}); err != nil {
			t.Fatalf("append without an id: %v", err)
		}
		log, err := s.VaultAccessByEntry(ctx, "vlt_1", 3)
		if err != nil || len(log) != 3 || log[0].ID != "vac_e" || log[1].ID != "vac_d" || log[2].ID != "vac_c" {
			t.Fatalf("log = %+v, %v; want vac_e, vac_d, vac_c", log, err)
		}
		wantRow := routing.VaultAccess{
			ID: "vac_e", EntryID: "vlt_1", EntryName: "alpha", AgentSessionID: "ags_1", UserID: "u_1",
			Kind: routing.VaultAccessGitFetch, Outcome: "ok", Bytes: 104, At: now.Add(4 * time.Minute),
		}
		if !reflect.DeepEqual(log[0], wantRow) {
			t.Fatalf("log row = %+v, want %+v", log[0], wantRow)
		}
		if all, _ := s.VaultAccessByEntry(ctx, "vlt_1", 0); len(all) != 5 {
			t.Fatalf("default limit = %d rows, want 5", len(all))
		}
		if one, _ := s.VaultAccessByEntry(ctx, "vlt_4", 10); len(one) != 1 || one[0].ID == "" {
			t.Fatalf("generated id log = %+v", one)
		}

		// Delete: grants and links go, the log stays.
		if err := s.DeleteVaultEntry(ctx, "vlt_4"); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.TokenVaultEntries(ctx, "tok_1"); !reflect.DeepEqual(got, []string{"vlt_1"}) {
			t.Fatalf("token entries after delete = %v", got)
		}
		if ids, _ := s.VaultEntryIDsInResourceGroups(ctx, []string{"rg_2"}); !reflect.DeepEqual(ids, []string{"vlt_3"}) {
			t.Fatalf("group ids after delete = %v", ids)
		}
		if got, _ := s.VaultAccessByEntry(ctx, "vlt_4", 10); len(got) != 1 {
			t.Fatalf("the access log lost rows with its entry: %+v", got)
		}
		if err := s.DeleteVaultEntry(ctx, "vlt_4"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("delete twice = %v", err)
		}
	})
}
