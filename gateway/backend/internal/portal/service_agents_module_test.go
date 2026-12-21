// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/store"
	"testing"
)

func setAgentsModule(t *testing.T, svc *Service, on bool) {
	t.Helper()
	if svc.settings == nil {
		svc.settings = NewMemorySystemSettings()
	}
	val := "false"
	if on {
		val = "true"
	}
	if err := svc.settings.SetSystemSetting(context.Background(), agentsEnabledKey, val, fixedClock()()); err != nil {
		t.Fatal(err)
	}
	svc.invalidateAgentsModule()
}

func TestAgentsEnabledNeedsWorkloadModule(t *testing.T) {
	svc, _ := newStorageModuleService(t)
	ctx := context.Background()
	if svc.AgentsEnabled(ctx) {
		t.Fatal("AgentsEnabled with both switches unset")
	}
	if err := svc.RequireAgentsModule(ctx); !errors.Is(err, ErrAgentsModuleDisabled) {
		t.Fatalf("RequireAgentsModule = %v, want ErrAgentsModuleDisabled", err)
	}
	setAgentsModule(t, svc, true)
	setWorkloadModule(t, svc, false)
	if svc.AgentsEnabled(ctx) {
		t.Fatal("agents on, workload off: AgentsEnabled = true, want false")
	}
	if err := svc.RequireAgentsModule(ctx); !errors.Is(err, ErrAgentsModuleDisabled) {
		t.Fatalf("agents on, workload off: RequireAgentsModule = %v", err)
	}
	setWorkloadModule(t, svc, true)
	if !svc.AgentsEnabled(ctx) {
		t.Fatal("agents on, workload on: AgentsEnabled = false, want true")
	}
	if err := svc.RequireAgentsModule(ctx); err != nil {
		t.Fatalf("RequireAgentsModule = %v, want nil", err)
	}
	setAgentsModule(t, svc, false)
	if svc.AgentsEnabled(ctx) {
		t.Fatal("agents off, workload on: AgentsEnabled = true")
	}
}

func TestAgentsEnabledFailsClosed(t *testing.T) {
	svc, st := newStorageModuleService(t)
	ctx := context.Background()
	setAgentsModule(t, svc, true)
	setWorkloadModule(t, svc, true)
	st.failing = true
	if svc.AgentsEnabled(ctx) {
		t.Fatal("AgentsEnabled on a read error = true")
	}
	if err := svc.RequireAgentsModule(ctx); !errors.Is(err, ErrAgentsModuleDisabled) {
		t.Fatalf("RequireAgentsModule on a read error = %v", err)
	}
}

func TestSystemSettingsAgentsEnabledRoundTrip(t *testing.T) {
	svc, _ := newStorageModuleService(t)
	ctx := context.Background()
	admin := token("usr_s", "system", "admin")
	if svc.SystemSettingsView(ctx).AgentsEnabled {
		t.Fatal("DTO shows the switch on by default")
	}
	on := true
	if _, err := svc.UpdateSystemSettings(ctx, admin, UpdateSystemSettingsRequest{AgentsEnabled: &on}); err != nil {
		t.Fatal(err)
	}
	if !svc.SystemSettingsView(ctx).AgentsEnabled {
		t.Fatal("DTO does not show the stored switch")
	}
	setWorkloadModule(t, svc, true)
	if !svc.AgentsEnabled(ctx) {
		t.Fatal("cache not dropped by the settings write")
	}
	if _, err := svc.UpdateSystemSettings(ctx, admin, UpdateSystemSettingsRequest{}); err != nil {
		t.Fatal(err)
	}
	if !svc.SystemSettingsView(ctx).AgentsEnabled {
		t.Fatal("an unrelated update dropped the switch")
	}
	off := false
	if _, err := svc.UpdateSystemSettings(ctx, admin, UpdateSystemSettingsRequest{AgentsEnabled: &off}); err != nil {
		t.Fatal(err)
	}
	if svc.AgentsEnabled(ctx) {
		t.Fatal("switch off not effective at once")
	}
}

func TestCanCreateOwnAgentsFollowsGroupRight(t *testing.T) {
	f := newAccessFixture(t)
	e := f.e
	s, ctx := e.svc, e.ctx
	e.createUser("usr_ag1", "admin")
	e.createUser("usr_ag2", "admin")
	e.mustAddMembers(f.system, f.sg.ID, "usr_ag1", "usr_ag2")
	e.mustAddMembers(f.agOwner, f.ag.ID, "usr_ag1", "usr_ag2")
	if err := s.PromoteManager(ctx, f.agOwner, f.ag.ID, "usr_ag1", ManagerPermissions{CanCreateOwnAgents: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.PromoteManager(ctx, f.agOwner, f.ag.ID, "usr_ag2", ManagerPermissions{CanManageServers: true}); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{
		"usr_ag1":      true,
		"usr_ag2":      false, // other flags never imply it
		"usr_agowner":  false, // owners get no implicit grant
		"usr_s":        false, // neither do system admins
		"usr_stranger": false,
		"usr_missing":  false,
	} {
		got, err := s.CanCreateOwnAgents(ctx, id)
		if err != nil || got != want {
			t.Fatalf("CanCreateOwnAgents(%s) = %v, %v; want %v", id, got, err, want)
		}
	}
	// The member DTO carries the stored flag; revoking clears the right.
	members, err := s.GroupMembers(ctx, f.agOwner, f.ag.ID)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, m := range members {
		seen[m.UserID] = m.CanCreateOwnAgents
	}
	if !seen["usr_ag1"] || seen["usr_ag2"] {
		t.Fatalf("member DTO flags = %v", seen)
	}
	if err := s.SetManagerPermissions(ctx, f.agOwner, f.ag.ID, "usr_ag1", ManagerPermissions{}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.CanCreateOwnAgents(ctx, "usr_ag1"); got {
		t.Fatal("the right survived its revocation")
	}
	// A user-tier group grants it as well (ag1 lost the admin-group grant above).
	owner2 := token("usr_ag2", "admin")
	ug := e.mustCreateGroup(owner2, CreateGroupInput{Tier: store.GroupTierUser, Name: "UG", ParentGroupID: f.ag.ID})
	e.mustAddMembers(owner2, ug.ID, "usr_ag1")
	if got, _ := s.CanCreateOwnAgents(ctx, "usr_ag1"); got {
		t.Fatal("plain membership grants the right")
	}
	if err := s.PromoteManager(ctx, owner2, ug.ID, "usr_ag1", ManagerPermissions{CanCreateOwnAgents: true}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.CanCreateOwnAgents(ctx, "usr_ag1"); err != nil || !got {
		t.Fatalf("user-tier grant = %v, %v; want true", got, err)
	}
}

func TestUserAgentsAllowedNeedsWorkloadRight(t *testing.T) {
	f := newAccessFixture(t)
	wlCM, _, aiCM, wl, aiWl := addWorkloadFixture(t, f)
	s, ctx := f.e.svc, f.e.ctx

	dto, err := s.SetServerUserAgentsAllowed(ctx, wlCM, wl.ID, true)
	if err != nil || dto.Workload == nil || !dto.Workload.UserAgentsAllowed {
		t.Fatalf("workload right: %+v, %v; want the flag on in the workload block", dto.Workload, err)
	}
	if srv, _ := f.e.routes.AIServerByID(ctx, wl.ID); !srv.UserAgentsAllowed {
		t.Fatal("flag not stored")
	}
	// Without the workload right: not found, never a hint that the server exists.
	for name, p := range map[string]auth.Token{"stranger": f.stranger, "stCM": f.stCM, "aiCM": aiCM} {
		if _, err := s.SetServerUserAgentsAllowed(ctx, p, wl.ID, false); !errors.Is(err, ErrServerNotFound) {
			t.Fatalf("%s = %v, want ErrServerNotFound", name, err)
		}
	}
	if _, err := s.SetServerUserAgentsAllowed(ctx, aiCM, aiWl.ID, true); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("AI-only caller on a dual server = %v, want ErrServerNotFound", err)
	}
	if _, err := s.SetServerUserAgentsAllowed(ctx, f.system, f.ai.ID, true); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("ai-only server = %v, want ErrServerNotFound", err)
	}
	if srv, _ := f.e.routes.AIServerByID(ctx, wl.ID); !srv.UserAgentsAllowed {
		t.Fatal("a refused write changed the flag")
	}
	if dto, err = s.SetServerUserAgentsAllowed(ctx, f.owner, wl.ID, false); err != nil || dto.Workload.UserAgentsAllowed {
		t.Fatalf("owner clears: %+v, %v", dto.Workload, err)
	}
	setWorkloadModule(t, s, false)
	if _, err := s.SetServerUserAgentsAllowed(ctx, wlCM, wl.ID, true); !errors.Is(err, ErrWorkloadModuleDisabled) {
		t.Fatalf("module off = %v, want ErrWorkloadModuleDisabled", err)
	}
}

func TestCanManageAgentTemplates(t *testing.T) {
	x := newAgentTemplateFixture(t) // the MCP module is off in this fixture
	for name, c := range map[string]struct {
		who  auth.Token
		want bool
	}{
		"holder of the workload right": {x.holder, true},
		"admin":                        {x.plain, true},
		"stranger":                     {x.f.stranger, false},
	} {
		got, err := x.s.CanManageAgentTemplates(x.ctx, c.who)
		if err != nil || got != c.want {
			t.Fatalf("%s = %v, %v; want %v", name, got, err, c.want)
		}
	}
	setWorkloadModule(t, x.s, false)
	if got, err := x.s.CanManageAgentTemplates(x.ctx, x.holder); err != nil || got {
		t.Fatalf("workload module off = %v, %v", got, err)
	}
}
