// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"errors"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"slices"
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
	e.svc.agentFeatures = fakeAgentFeatures{"srv_ok": {AgentFeatureStorageRole, AgentFeatureAreaStore}}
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
	e.svc.agentFeatures = fakeAgentFeatures{"srv_ok": {AgentFeatureStorageRole, AgentFeatureAreaStore}}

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
	if err != nil || got != (FilesSettings{DefaultServerID: "srv_ok", UserAreaQuotaBytes: 0, ProjectAreaQuotaBytes: DefaultFilesProjectAreaQuotaBytes}) {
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

// A stored default that is no longer eligible (opted out after it was chosen)
// must not block switching files off or changing the quota. The default is
// validated only when files is being enabled or the default is being changed.
func TestDanglingDefaultServerOnlyBlocksEnableOrChange(t *testing.T) {
	e := newGroupTestEnv(t)
	enableStorageModules(t, e.svc)
	sys := token("usr_s", "system", "admin")
	srv := filesServer(t, e, "srv_ok", []string{routing.ServerRoleStorage}, true)
	filesServer(t, e, "srv_other", []string{routing.ServerRoleStorage}, true)
	e.svc.agentFeatures = fakeAgentFeatures{
		"srv_ok":    {AgentFeatureStorageRole, AgentFeatureAreaStore},
		"srv_other": {AgentFeatureStorageRole, AgentFeatureAreaStore},
	}
	on, id := true, "srv_ok"
	if _, err := e.svc.UpdateSystemSettings(e.ctx, sys, UpdateSystemSettingsRequest{FilesEnabled: &on, FilesDefaultStorageServer: &id}); err != nil {
		t.Fatal(err)
	}
	srv.FilesAllowed = false
	if err := e.routes.UpdateAIServer(e.ctx, srv); err != nil {
		t.Fatal(err)
	}
	off, quota := false, int64(5)
	// Switching off, with the unchanged default echoed back, and a quota change.
	if _, err := e.svc.UpdateSystemSettings(e.ctx, sys, UpdateSystemSettingsRequest{FilesEnabled: &off, FilesDefaultStorageServer: &id, FilesUserAreaQuotaBytes: &quota}); err != nil {
		t.Fatalf("switching off with a dangling default = %v, want nil", err)
	}
	// Enabling again validates the stored default, carried or not.
	if _, err := e.svc.UpdateSystemSettings(e.ctx, sys, UpdateSystemSettingsRequest{FilesEnabled: &on}); !errors.Is(err, ErrFilesDefaultServerNotAllowed) {
		t.Fatalf("enabling with a dangling default = %v, want ErrFilesDefaultServerNotAllowed", err)
	}
	if _, err := e.svc.UpdateSystemSettings(e.ctx, sys, UpdateSystemSettingsRequest{FilesEnabled: &on, FilesDefaultStorageServer: &id}); !errors.Is(err, ErrFilesDefaultServerNotAllowed) {
		t.Fatalf("enabling with the dangling default echoed = %v, want ErrFilesDefaultServerNotAllowed", err)
	}
	// Changing the default to another ineligible one is refused; a good one is accepted.
	bad := "srv_missing"
	if _, err := e.svc.UpdateSystemSettings(e.ctx, sys, UpdateSystemSettingsRequest{FilesDefaultStorageServer: &bad}); !errors.Is(err, ErrFilesDefaultServerNotAllowed) {
		t.Fatalf("changing to a missing server = %v, want ErrFilesDefaultServerNotAllowed", err)
	}
	other := "srv_other"
	if _, err := e.svc.UpdateSystemSettings(e.ctx, sys, UpdateSystemSettingsRequest{FilesEnabled: &on, FilesDefaultStorageServer: &other}); err != nil {
		t.Fatalf("enabling with an eligible new default = %v", err)
	}
}

// Flipping the effective files switch changes every storage server's transfer
// document (the areas section), so the documents are republished at once.
func TestFilesFlipRepublishesTransferDocuments(t *testing.T) {
	e := newGroupTestEnv(t)
	enableStorageModules(t, e.svc)
	sys := token("usr_s", "system", "admin")
	filesServer(t, e, "srv_a", []string{routing.ServerRoleStorage}, true)
	filesServer(t, e, "srv_b", []string{routing.ServerRoleStorage}, false)
	e.svc.agentFeatures = fakeAgentFeatures{"srv_a": {AgentFeatureStorageRole, AgentFeatureAreaStore}}
	var pushed []string
	e.svc.SetTransferDocumentChangedHook(func(id string) { pushed = append(pushed, id) })
	update := func(req UpdateSystemSettingsRequest) []string {
		t.Helper()
		pushed = nil
		if _, err := e.svc.UpdateSystemSettings(e.ctx, sys, req); err != nil {
			t.Fatal(err)
		}
		slices.Sort(pushed)
		return pushed
	}
	on, off := true, false
	if got := update(UpdateSystemSettingsRequest{FilesEnabled: &on}); !slices.Equal(got, []string{"srv_a", "srv_b"}) {
		t.Fatalf("enabling files pushed %v, want every server", got)
	}
	if got := update(UpdateSystemSettingsRequest{FilesEnabled: &on}); len(got) != 0 {
		t.Fatalf("an unchanged files switch pushed %v", got)
	}
	id, quota := "srv_a", int64(1)
	if got := update(UpdateSystemSettingsRequest{FilesDefaultStorageServer: &id, FilesUserAreaQuotaBytes: &quota}); len(got) != 0 {
		t.Fatalf("placement settings (not in the document) pushed %v", got)
	}
	if got := update(UpdateSystemSettingsRequest{FilesEnabled: &off}); !slices.Equal(got, []string{"srv_a", "srv_b"}) {
		t.Fatalf("disabling files pushed %v, want every server", got)
	}
	setStorageModules(t, e.svc, false, false)
	e.svc.invalidateFilesModule()
	if got := update(UpdateSystemSettingsRequest{FilesEnabled: &on}); len(got) != 0 {
		t.Fatalf("flipping files while storage is off (no effective change) pushed %v", got)
	}
}

// Ticking files allowed needs an agent that currently declares area_store; an
// unknown declaration counts as missing. Unticking and re-sending true on an
// already allowed server are not refused.
func TestFilesAllowedNeedsAreaStore(t *testing.T) {
	e := newGroupTestEnv(t)
	enableStorageModules(t, e.svc)
	e.svc.fileAreas = store.NewMemoryFileAreaStore()
	e.createUser("usr_s", "system_admin")
	sys := token("usr_s", "system", "admin")
	filesServer(t, e, "srv_bare", []string{routing.ServerRoleStorage}, false)
	filesServer(t, e, "srv_unknown", []string{routing.ServerRoleStorage}, false)
	filesServer(t, e, "srv_store", []string{routing.ServerRoleStorage}, false)
	filesServer(t, e, "srv_was", []string{routing.ServerRoleStorage}, true)
	e.svc.agentFeatures = fakeAgentFeatures{
		"srv_bare":  {AgentFeatureStorageRole},
		"srv_store": {AgentFeatureStorageRole, AgentFeatureAreaStore},
		"srv_was":   {AgentFeatureStorageRole},
	}
	on, off := true, false
	for _, id := range []string{"srv_bare", "srv_unknown"} {
		if _, err := e.svc.UpdateServer(e.ctx, sys, id, UpdateServerRequest{FilesAllowed: &on}); !errors.Is(err, ErrFilesServerLacksAreaStore) {
			t.Fatalf("ticking %s = %v, want ErrFilesServerLacksAreaStore", id, err)
		}
		if srv, err := e.routes.AIServerByID(e.ctx, id); err != nil || srv.FilesAllowed {
			t.Fatalf("%s after the refusal = %+v, %v", id, srv, err)
		}
	}
	dto, err := e.svc.UpdateServer(e.ctx, sys, "srv_store", UpdateServerRequest{FilesAllowed: &on})
	if err != nil || !dto.FilesAllowed || !dto.FilesAreaStore {
		t.Fatalf("ticking a server with area_store = %+v, %v", dto, err)
	}
	// Already allowed, the agent lost the feature: re-sending true is no change.
	dto, err = e.svc.UpdateServer(e.ctx, sys, "srv_was", UpdateServerRequest{FilesAllowed: &on})
	if err != nil || !dto.FilesAllowed || dto.FilesAreaStore {
		t.Fatalf("re-sending true = %+v, %v", dto, err)
	}
	dto, err = e.svc.UpdateServer(e.ctx, sys, "srv_was", UpdateServerRequest{FilesAllowed: &off})
	if err != nil || dto.FilesAllowed {
		t.Fatalf("unticking without area_store = %+v, %v", dto, err)
	}
}

// The default storage server must have an agent that declares area_store.
func TestFilesDefaultServerNeedsAreaStore(t *testing.T) {
	e := newGroupTestEnv(t)
	enableStorageModules(t, e.svc)
	sys := token("usr_s", "system", "admin")
	filesServer(t, e, "srv_bare", []string{routing.ServerRoleStorage}, true)
	filesServer(t, e, "srv_unknown", []string{routing.ServerRoleStorage}, true)
	filesServer(t, e, "srv_store", []string{routing.ServerRoleStorage}, true)
	e.svc.agentFeatures = fakeAgentFeatures{
		"srv_bare":  {AgentFeatureStorageRole},
		"srv_store": {AgentFeatureStorageRole, AgentFeatureAreaStore},
	}
	set := func(id string) error {
		_, err := e.svc.UpdateSystemSettings(e.ctx, sys, UpdateSystemSettingsRequest{FilesDefaultStorageServer: &id})
		return err
	}
	for _, id := range []string{"srv_bare", "srv_unknown"} {
		if err := set(id); !errors.Is(err, ErrFilesDefaultServerNotAllowed) {
			t.Fatalf("default %s = %v, want ErrFilesDefaultServerNotAllowed", id, err)
		}
	}
	if err := set("srv_store"); err != nil {
		t.Fatalf("server with area_store refused: %v", err)
	}
}

// A stored default whose agent lost area_store blocks only enabling files and
// changing the default, never switching files off or a quota change.
func TestDefaultServerLosingAreaStoreOnlyBlocksEnableOrChange(t *testing.T) {
	e := newGroupTestEnv(t)
	enableStorageModules(t, e.svc)
	sys := token("usr_s", "system", "admin")
	filesServer(t, e, "srv_ok", []string{routing.ServerRoleStorage}, true)
	features := fakeAgentFeatures{"srv_ok": {AgentFeatureStorageRole, AgentFeatureAreaStore}}
	e.svc.agentFeatures = features
	on, id := true, "srv_ok"
	if _, err := e.svc.UpdateSystemSettings(e.ctx, sys, UpdateSystemSettingsRequest{FilesEnabled: &on, FilesDefaultStorageServer: &id}); err != nil {
		t.Fatal(err)
	}
	features["srv_ok"] = []string{AgentFeatureStorageRole}
	off, quota := false, int64(5)
	if _, err := e.svc.UpdateSystemSettings(e.ctx, sys, UpdateSystemSettingsRequest{FilesEnabled: &off, FilesDefaultStorageServer: &id, FilesUserAreaQuotaBytes: &quota}); err != nil {
		t.Fatalf("switching off with a default without area_store = %v, want nil", err)
	}
	if _, err := e.svc.UpdateSystemSettings(e.ctx, sys, UpdateSystemSettingsRequest{FilesEnabled: &on}); !errors.Is(err, ErrFilesDefaultServerNotAllowed) {
		t.Fatalf("enabling with a default without area_store = %v, want ErrFilesDefaultServerNotAllowed", err)
	}
}

// ServerDTO.FilesAreaStore reflects the agent's current area_store declaration,
// and is false for a server without the storage role.
func TestServerDTOFilesAreaStore(t *testing.T) {
	e := newGroupTestEnv(t)
	e.createUser("usr_s", "system_admin")
	sys := token("usr_s", "system", "admin")
	filesServer(t, e, "srv_store", []string{routing.ServerRoleStorage}, true)
	filesServer(t, e, "srv_bare", []string{routing.ServerRoleStorage}, true)
	filesServer(t, e, "srv_unknown", []string{routing.ServerRoleStorage}, true)
	filesServer(t, e, "srv_ai", []string{routing.ServerRoleAI}, false)
	e.svc.agentFeatures = fakeAgentFeatures{
		"srv_store": {AgentFeatureStorageRole, AgentFeatureAreaStore},
		"srv_bare":  {AgentFeatureStorageRole},
		// A non-storage server whose agent declares area_store anyway.
		"srv_ai": {AgentFeatureAreaStore},
	}
	for id, want := range map[string]bool{"srv_store": true, "srv_bare": false, "srv_unknown": false, "srv_ai": false} {
		dto, err := e.svc.GetServer(e.ctx, sys, id)
		if err != nil || dto.FilesAreaStore != want {
			t.Fatalf("%s FilesAreaStore = %v (%v), want %v", id, dto.FilesAreaStore, err, want)
		}
	}
}
