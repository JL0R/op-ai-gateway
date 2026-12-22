// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/routing"
	"slices"
	"testing"
)

func setWorkloadModule(t *testing.T, svc *Service, on bool) {
	t.Helper()
	if svc.settings == nil {
		svc.settings = NewMemorySystemSettings()
	}
	val := "false"
	if on {
		val = "true"
	}
	if err := svc.settings.SetSystemSetting(context.Background(), workloadEnabledKey, val, fixedClock()()); err != nil {
		t.Fatal(err)
	}
	svc.invalidateWorkloadModule()
	svc.invalidateAgentsModule() // a real settings write drops both
}

func TestWorkloadModuleDefaultsOff(t *testing.T) {
	svc, _ := newStorageModuleService(t)
	ctx := context.Background()
	if on, err := svc.WorkloadModuleEnabled(ctx); err != nil || on {
		t.Fatalf("WorkloadModuleEnabled = %v, %v, want off", on, err)
	}
	if err := svc.RequireWorkloadModule(ctx); !errors.Is(err, ErrWorkloadModuleDisabled) {
		t.Fatalf("RequireWorkloadModule = %v, want ErrWorkloadModuleDisabled", err)
	}
	if svc.SystemSettingsView(ctx).WorkloadEnabled {
		t.Fatal("DTO shows the switch on by default")
	}
}

func TestRequireWorkloadModuleFailsClosed(t *testing.T) {
	svc, store := newStorageModuleService(t)
	ctx := context.Background()
	setWorkloadModule(t, svc, true)
	if err := svc.RequireWorkloadModule(ctx); err != nil {
		t.Fatalf("RequireWorkloadModule with the switch on = %v, want nil", err)
	}
	store.failing = true
	if err := svc.RequireWorkloadModule(ctx); !errors.Is(err, ErrWorkloadModuleDisabled) {
		t.Fatalf("RequireWorkloadModule on a read error = %v, want ErrWorkloadModuleDisabled", err)
	}
	svc.invalidateWorkloadModule()
	if _, err := svc.WorkloadModuleEnabled(ctx); !errors.Is(err, store.err) {
		t.Fatalf("WorkloadModuleEnabled on a read error = %v, want the read error", err)
	}
}

func TestSystemSettingsWorkloadEnabledRoundTrip(t *testing.T) {
	svc, _ := newStorageModuleService(t)
	ctx := context.Background()
	admin := token("usr_s", "system", "admin")
	if on, err := svc.WorkloadModuleEnabled(ctx); err != nil || on {
		t.Fatalf("initial = %v, %v, want off", on, err)
	}
	on := true
	if _, err := svc.UpdateSystemSettings(ctx, admin, UpdateSystemSettingsRequest{WorkloadEnabled: &on}); err != nil {
		t.Fatalf("UpdateSystemSettings: %v", err)
	}
	if !svc.SystemSettingsView(ctx).WorkloadEnabled {
		t.Fatal("DTO does not show the stored switch")
	}
	if got, err := svc.WorkloadModuleEnabled(ctx); err != nil || !got {
		t.Fatalf("cached read after the write = %v, %v, want on at once", got, err)
	}
	// A request without the field keeps the stored value; switching off is always allowed.
	if _, err := svc.UpdateSystemSettings(ctx, admin, UpdateSystemSettingsRequest{}); err != nil {
		t.Fatal(err)
	}
	if got, _ := svc.WorkloadModuleEnabled(ctx); !got {
		t.Fatal("an unrelated update dropped the switch")
	}
	off := false
	if _, err := svc.UpdateSystemSettings(ctx, admin, UpdateSystemSettingsRequest{WorkloadEnabled: &off}); err != nil {
		t.Fatalf("switch off: %v", err)
	}
	if got, err := svc.WorkloadModuleEnabled(ctx); err != nil || got {
		t.Fatalf("after switch off = %v, %v, want off at once", got, err)
	}
}

func TestSetServerRolesAddWorkloadWhileModuleOff(t *testing.T) {
	f := newAccessFixture(t)
	setWorkloadModule(t, f.e.svc, false)
	ai := []string{routing.ServerRoleAI}
	withWL := []string{routing.ServerRoleAI, routing.ServerRoleWorkload}
	_, err := f.e.svc.SetServerRoles(f.e.ctx, f.system, f.ai.ID, withWL)
	wantErr(t, "add workload while off", err, ErrWorkloadModuleDisabled)

	// Holding the role already: keeping it and removing it stay allowed while off.
	setWorkloadModule(t, f.e.svc, true)
	if _, err := f.e.svc.SetServerRoles(f.e.ctx, f.system, f.ai.ID, withWL); err != nil {
		t.Fatalf("add workload while on: %v", err)
	}
	setWorkloadModule(t, f.e.svc, false)
	dto, err := f.e.svc.SetServerRoles(f.e.ctx, f.system, f.ai.ID, withWL)
	if err != nil || !slices.Equal(dto.Roles, withWL) {
		t.Fatalf("keep workload while off = %v, %v", dto.Roles, err)
	}
	dto, err = f.e.svc.SetServerRoles(f.e.ctx, f.system, f.ai.ID, ai)
	if err != nil || !slices.Equal(dto.Roles, ai) {
		t.Fatalf("remove workload while off = %v, %v", dto.Roles, err)
	}
}

func TestCreateServerWithWorkloadRoleWhileModuleOff(t *testing.T) {
	f := newAccessFixture(t)
	setWorkloadModule(t, f.e.svc, false)
	_, err := createRolesServer(f, "system", []string{routing.ServerRoleWorkload})
	wantErr(t, "create workload while off", err, ErrWorkloadModuleDisabled)
	if _, err := createRolesServer(f, "system", []string{routing.ServerRoleAI}); err != nil {
		t.Fatalf("create ai while off: %v", err)
	}
}
