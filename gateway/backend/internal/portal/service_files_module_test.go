// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"errors"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"testing"
)

func setFilesSetting(t *testing.T, svc *Service, key, value string) {
	t.Helper()
	if err := svc.settings.SetSystemSetting(t.Context(), key, value, fixedClock()()); err != nil {
		t.Fatal(err)
	}
	svc.invalidateFilesModule()
}

func TestFilesModuleNeedsStorage(t *testing.T) {
	e := newGroupTestEnv(t)
	svc := e.svc
	setStorageModules(t, svc, false, false)
	setFilesSetting(t, svc, filesEnabledKey, "true")
	flags, err := svc.FilesModuleFlags(e.ctx)
	if err != nil || flags.Effective() {
		t.Fatalf("flags = %+v, %v; want not effective while storage is off", flags, err)
	}
	if err := svc.RequireFilesModule(e.ctx); !errors.Is(err, ErrStorageModuleDisabled) {
		t.Fatalf("RequireFilesModule = %v, want ErrStorageModuleDisabled", err)
	}
	setStorageModules(t, svc, true, false)
	svc.invalidateFilesModule()
	if err := svc.RequireFilesModule(e.ctx); err != nil {
		t.Fatalf("RequireFilesModule (on, on) = %v, want nil", err)
	}
	setFilesSetting(t, svc, filesEnabledKey, "false")
	if err := svc.RequireFilesModule(e.ctx); !errors.Is(err, ErrFilesModuleDisabled) {
		t.Fatalf("RequireFilesModule (storage on, files off) = %v, want ErrFilesModuleDisabled", err)
	}
}

func filesServer(t *testing.T, e *groupTestEnv, id string, roles []string, allowed bool) routing.AIServer {
	t.Helper()
	return mustCreateAIServer(t, e, routing.AIServer{ID: id, Name: id, Domain: id + ".example.test", Roles: roles, FilesAllowed: allowed})
}

func TestFilesDefaultServerMustBeAllowed(t *testing.T) {
	e := newGroupTestEnv(t)
	enableStorageModules(t, e.svc)
	sys := token("usr_s", "system", "admin")
	filesServer(t, e, "srv_ok", []string{routing.ServerRoleStorage}, true)
	filesServer(t, e, "srv_off", []string{routing.ServerRoleStorage}, false)
	filesServer(t, e, "srv_ai", []string{routing.ServerRoleAI}, true)
	set := func(id string) error {
		_, err := e.svc.UpdateSystemSettings(e.ctx, sys, UpdateSystemSettingsRequest{FilesDefaultStorageServer: &id})
		return err
	}
	for _, id := range []string{"srv_off", "srv_ai", "srv_missing"} {
		if err := set(id); !errors.Is(err, ErrFilesDefaultServerNotAllowed) {
			t.Fatalf("default %s = %v, want ErrFilesDefaultServerNotAllowed", id, err)
		}
	}
	if err := set("srv_ok"); err != nil {
		t.Fatalf("allowed server refused: %v", err)
	}
	if err := set(""); err != nil {
		t.Fatalf("clearing the default refused: %v", err)
	}
	neg := int64(-1)
	if _, err := e.svc.UpdateSystemSettings(e.ctx, sys, UpdateSystemSettingsRequest{FilesUserAreaQuotaBytes: &neg}); !errors.Is(err, ErrFilesQuotaInvalid) {
		t.Fatalf("negative quota = %v, want ErrFilesQuotaInvalid", err)
	}
}

func TestFilesSettingsRoundTripInSystemSettings(t *testing.T) {
	e := newGroupTestEnv(t)
	enableStorageModules(t, e.svc)
	sys := token("usr_s", "system", "admin")
	filesServer(t, e, "srv_ok", []string{routing.ServerRoleStorage}, true)

	dto := e.svc.SystemSettingsView(e.ctx)
	if dto.FilesEnabled || dto.FilesDefaultStorageServer != "" || dto.FilesUserAreaQuotaBytes != 10737418240 {
		t.Fatalf("defaults = %v %q %d", dto.FilesEnabled, dto.FilesDefaultStorageServer, dto.FilesUserAreaQuotaBytes)
	}
	on, id, quota := true, "srv_ok", int64(0)
	dto, err := e.svc.UpdateSystemSettings(e.ctx, sys, UpdateSystemSettingsRequest{FilesEnabled: &on, FilesDefaultStorageServer: &id, FilesUserAreaQuotaBytes: &quota})
	if err != nil {
		t.Fatal(err)
	}
	if !dto.FilesEnabled || dto.FilesDefaultStorageServer != "srv_ok" || dto.FilesUserAreaQuotaBytes != 0 {
		t.Fatalf("after write = %v %q %d", dto.FilesEnabled, dto.FilesDefaultStorageServer, dto.FilesUserAreaQuotaBytes)
	}
	if err := e.svc.RequireFilesModule(e.ctx); err != nil {
		t.Fatalf("RequireFilesModule after enabling = %v (cache not invalidated?)", err)
	}
	got, err := e.svc.FilesSettings(e.ctx)
	if err != nil || got != (FilesSettings{DefaultServerID: "srv_ok", UserAreaQuotaBytes: 0}) {
		t.Fatalf("FilesSettings = %+v, %v", got, err)
	}
}

func TestServerWithAreasRefusesOptOutRoleRemovalAndDelete(t *testing.T) {
	e := newGroupTestEnv(t)
	enableStorageModules(t, e.svc)
	areas := store.NewMemoryFileAreaStore()
	e.svc.fileAreas = areas
	e.createUser("usr_s", "system_admin")
	sys := token("usr_s", "system", "admin")
	filesServer(t, e, "srv_busy", []string{routing.ServerRoleAI, routing.ServerRoleStorage}, true)
	filesServer(t, e, "srv_idle", []string{routing.ServerRoleAI, routing.ServerRoleStorage}, true)
	area := store.FileArea{ID: "far_" + "0123456789abcdef0123456789abcdef", OwnerKind: "user", OwnerID: "usr_x", Scope: "user", StorageServerID: "srv_busy"}
	if err := areas.CreateFileArea(e.ctx, area, store.FileAreaSecret{}); err != nil {
		t.Fatal(err)
	}

	off := false
	if _, err := e.svc.UpdateServer(e.ctx, sys, "srv_busy", UpdateServerRequest{FilesAllowed: &off}); !errors.Is(err, ErrFilesServerInUse) {
		t.Fatalf("opt-out = %v, want ErrFilesServerInUse", err)
	}
	if _, err := e.svc.SetServerRoles(e.ctx, sys, "srv_busy", []string{routing.ServerRoleAI}); !errors.Is(err, ErrFilesServerInUse) {
		t.Fatalf("role removal = %v, want ErrFilesServerInUse", err)
	}
	if _, err := e.svc.DeleteServer(e.ctx, sys, "srv_busy", false); !errors.Is(err, ErrFilesServerInUse) {
		t.Fatalf("delete = %v, want ErrFilesServerInUse", err)
	}
	// The refusals changed nothing.
	if srv, err := e.routes.AIServerByID(e.ctx, "srv_busy"); err != nil || !srv.FilesAllowed || !srv.HasRole(routing.ServerRoleStorage) {
		t.Fatalf("server after refusals = %+v, %v", srv, err)
	}
	// A server without areas keeps all three freedoms, and opting in is exposed.
	dto, err := e.svc.UpdateServer(e.ctx, sys, "srv_idle", UpdateServerRequest{FilesAllowed: &off})
	if err != nil || dto.FilesAllowed {
		t.Fatalf("idle opt-out = %+v, %v", dto, err)
	}
	if _, err := e.svc.SetServerRoles(e.ctx, sys, "srv_idle", []string{routing.ServerRoleAI}); err != nil {
		t.Fatalf("idle role removal: %v", err)
	}
	if _, err := e.svc.DeleteServer(e.ctx, sys, "srv_idle", false); err != nil {
		t.Fatalf("idle delete: %v", err)
	}
}
