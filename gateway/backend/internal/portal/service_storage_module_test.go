// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"sort"
	"testing"
	"time"
)

func TestParseStorageModuleFlags(t *testing.T) {
	cases := []struct {
		name      string
		in        map[string]string
		want      StorageModuleFlags
		effective bool
	}{
		{"empty", map[string]string{}, StorageModuleFlags{}, false},
		{"storage only", map[string]string{"storage_enabled": "true"}, StorageModuleFlags{Storage: true}, false},
		{"padded and numeric", map[string]string{"storage_enabled": " TRUE ", "mirror_enabled": "1"}, StorageModuleFlags{Storage: true, Mirror: true}, true},
		{"unparseable", map[string]string{"storage_enabled": "yes"}, StorageModuleFlags{}, false},
		{"mirror without master", map[string]string{"mirror_enabled": "true"}, StorageModuleFlags{Mirror: true}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseStorageModuleFlags(tc.in)
			if got != tc.want {
				t.Fatalf("flags = %+v, want %+v", got, tc.want)
			}
			if got.MirrorEffective() != tc.effective {
				t.Fatalf("MirrorEffective = %v, want %v", got.MirrorEffective(), tc.effective)
			}
		})
	}
}

type flakySettings struct {
	*MemorySystemSettings
	failing bool
	err     error
}

func (f *flakySettings) SystemSettings(ctx context.Context) (map[string]string, error) {
	if f.failing {
		return nil, f.err
	}
	return f.MemorySystemSettings.SystemSettings(ctx)
}

func newStorageModuleService(t *testing.T) (*Service, *flakySettings) {
	t.Helper()
	store := &flakySettings{MemorySystemSettings: NewMemorySystemSettings(), err: errors.New("settings store down")}
	return NewService(ServiceDeps{SystemSettings: store, Clock: fixedClock()}), store
}

func TestStorageModuleFlagsReadError(t *testing.T) {
	svc, store := newStorageModuleService(t)
	store.failing = true
	ctx := context.Background()
	if _, err := svc.StorageModuleFlags(ctx); !errors.Is(err, store.err) {
		t.Fatalf("StorageModuleFlags error = %v, want the read error", err)
	}
	if err := svc.RequireStorageModule(ctx); !errors.Is(err, ErrStorageModuleDisabled) {
		t.Fatalf("RequireStorageModule = %v, want ErrStorageModuleDisabled (fail closed)", err)
	}
}

func TestRequireMirrorModuleMasterFirst(t *testing.T) {
	svc, store := newStorageModuleService(t)
	ctx := context.Background()
	set := func(storage, mirror string) {
		t.Helper()
		for k, v := range map[string]string{storageEnabledKey: storage, mirrorEnabledKey: mirror} {
			if err := store.SetSystemSetting(ctx, k, v, fixedClock()()); err != nil {
				t.Fatal(err)
			}
		}
	}
	set("false", "true")
	if err := svc.RequireMirrorModule(ctx); !errors.Is(err, ErrStorageModuleDisabled) {
		t.Fatalf("storage off, mirror on = %v, want ErrStorageModuleDisabled", err)
	}
	set("true", "false")
	if err := svc.RequireMirrorModule(ctx); !errors.Is(err, ErrMirrorModuleDisabled) {
		t.Fatalf("storage on, mirror off = %v, want ErrMirrorModuleDisabled", err)
	}
	set("true", "true")
	if err := svc.RequireMirrorModule(ctx); err != nil {
		t.Fatalf("both on = %v, want nil", err)
	}
	if err := svc.RequireStorageModule(ctx); err != nil {
		t.Fatalf("RequireStorageModule with storage on = %v, want nil", err)
	}
}

func TestStorageModuleFlagsCacheInvalidatedOnSettingsWrite(t *testing.T) {
	svc, store := newStorageModuleService(t)
	ctx := context.Background()
	admin := token("usr_s", "system", "admin")

	if flags, err := svc.storageModuleFlagsCached(ctx); err != nil || flags.Storage {
		t.Fatalf("initial cached read = %+v, %v, want off", flags, err)
	}
	on := true
	if _, err := svc.UpdateSystemSettings(ctx, admin, UpdateSystemSettingsRequest{StorageEnabled: &on}); err != nil {
		t.Fatalf("UpdateSystemSettings: %v", err)
	}
	if flags, err := svc.storageModuleFlagsCached(ctx); err != nil || !flags.Storage {
		t.Fatalf("cached read after the write = %+v, %v, want on at once", flags, err)
	}

	// A failed read is reported and not retained. The storage policy pass the
	// write started on its own goroutine reads the store: let it finish first.
	svc.waitPolicySideEffects()
	svc.invalidateStorageModuleFlags()
	store.failing = true
	if _, err := svc.storageModuleFlagsCached(ctx); err == nil {
		t.Fatal("cached read of a failing store returned no error")
	}
	store.failing = false
	if flags, err := svc.storageModuleFlagsCached(ctx); err != nil || !flags.Storage {
		t.Fatalf("cached read after recovery = %+v, %v, want the stored on (failure not retained)", flags, err)
	}
}

func TestSystemSettingsStorageModuleRoundTrip(t *testing.T) {
	svc, _ := newStorageModuleService(t)
	ctx := context.Background()
	admin := token("usr_s", "system", "admin")
	on := true
	if _, err := svc.UpdateSystemSettings(ctx, admin, UpdateSystemSettingsRequest{StorageEnabled: &on, MirrorEnabled: &on}); err != nil {
		t.Fatalf("PUT: %v", err)
	}
	got := svc.SystemSettingsView(ctx)
	if !got.StorageEnabled || !got.MirrorEnabled {
		t.Fatalf("GET = %+v, want both on", got)
	}
	if _, err := svc.UpdateSystemSettings(ctx, admin, UpdateSystemSettingsRequest{}); err != nil {
		t.Fatalf("PUT with nils: %v", err)
	}
	got = svc.SystemSettingsView(ctx)
	if !got.StorageEnabled || !got.MirrorEnabled {
		t.Fatalf("GET after nil PUT = %+v, want both kept", got)
	}
}

type switchEnv struct {
	svc     *Service
	store   *flakySettings
	routes  *routing.MemoryStore
	changed []string
	ctx     context.Context
	admin   auth.Token
}

func newSwitchEnv(t *testing.T, storage, mirror bool) *switchEnv {
	t.Helper()
	store := &flakySettings{MemorySystemSettings: NewMemorySystemSettings(), err: errors.New("settings store down")}
	routes := routing.NewMemoryStore()
	e := &switchEnv{store: store, routes: routes, ctx: context.Background(), admin: token("usr_s", "system", "admin")}
	e.svc = NewService(ServiceDeps{SystemSettings: store, Routes: routes, Clock: fixedClock()})
	e.svc.SetTransferDocumentChangedHook(func(id string) { e.changed = append(e.changed, id) })
	for _, id := range []string{"srv_a", "srv_b"} {
		if err := routes.CreateAIServer(e.ctx, routing.AIServer{ID: id, Name: id, Domain: id + ".test", Status: routing.ServerStatusActive, CreatedAt: time.Unix(1, 0), UpdatedAt: time.Unix(1, 0)}); err != nil {
			t.Fatal(err)
		}
	}
	e.set(t, storageEnabledKey, storage)
	e.set(t, mirrorEnabledKey, mirror)
	return e
}

func (e *switchEnv) set(t *testing.T, key string, v bool) {
	t.Helper()
	if err := e.store.SetSystemSetting(e.ctx, key, map[bool]string{true: "true", false: "false"}[v], fixedClock()()); err != nil {
		t.Fatal(err)
	}
}

func (e *switchEnv) put(req UpdateSystemSettingsRequest) error {
	_, err := e.svc.UpdateSystemSettings(e.ctx, e.admin, req)
	e.svc.waitPolicySideEffects()
	return err
}

func (e *switchEnv) queueCopy(t *testing.T) {
	t.Helper()
	if err := e.routes.CreateStorageJob(e.ctx, routing.StorageJob{ID: "sjb_1", Kind: routing.StorageJobUpload, State: routing.StorageJobQueued, SourceServerID: "srv_a", CreatedAt: time.Unix(1, 0)}); err != nil {
		t.Fatal(err)
	}
}

func (e *switchEnv) queuePrefill(t *testing.T) {
	t.Helper()
	if err := e.routes.CreateMirrorPrefillRun(e.ctx, routing.MirrorPrefillRun{ID: "mpfr_1", State: routing.MirrorPrefillQueued, TriggerKind: routing.MirrorPrefillTriggerManual, CreatedAt: time.Unix(1, 0)}); err != nil {
		t.Fatal(err)
	}
}

func (e *switchEnv) queueCacheDelete(t *testing.T) {
	t.Helper()
	if err := e.routes.CreateMirrorCacheDelete(e.ctx, routing.MirrorCacheDelete{ID: "mcd_1", ServerID: "srv_a", SourceName: "pypi", State: routing.MirrorCacheDeleteQueued, CreatedAt: time.Unix(1, 0)}); err != nil {
		t.Fatal(err)
	}
}

func (e *switchEnv) stored(key string) string {
	v, _ := e.store.SystemSettings(e.ctx)
	return v[key]
}

func TestStorageSwitchOffRefusedWhileJobActive(t *testing.T) {
	e := newSwitchEnv(t, true, false)
	e.queueCopy(t)
	off := false
	if err := e.put(UpdateSystemSettingsRequest{StorageEnabled: &off}); !errors.Is(err, ErrStorageModuleInUse) {
		t.Fatalf("err = %v, want ErrStorageModuleInUse", err)
	}
	if e.stored(storageEnabledKey) != "true" {
		t.Fatalf("stored storage_enabled = %q, want true", e.stored(storageEnabledKey))
	}
}

func TestMirrorSwitchOffRefusedWhilePrefillActive(t *testing.T) {
	e := newSwitchEnv(t, true, true)
	e.queuePrefill(t)
	off := false
	if err := e.put(UpdateSystemSettingsRequest{MirrorEnabled: &off}); !errors.Is(err, ErrMirrorModuleInUse) {
		t.Fatalf("mirror off = %v, want ErrMirrorModuleInUse", err)
	}
	if err := e.put(UpdateSystemSettingsRequest{StorageEnabled: &off}); !errors.Is(err, ErrMirrorModuleInUse) {
		t.Fatalf("storage off with active prefill = %v, want ErrMirrorModuleInUse", err)
	}
	if e.stored(mirrorEnabledKey) != "true" || e.stored(storageEnabledKey) != "true" {
		t.Fatal("a refused PUT changed a stored switch")
	}
}

func TestStorageSwitchOffAllowedWhenIdle(t *testing.T) {
	e := newSwitchEnv(t, true, true)
	off := false
	if err := e.put(UpdateSystemSettingsRequest{StorageEnabled: &off}); err != nil {
		t.Fatalf("idle switch off = %v", err)
	}
	if e.stored(storageEnabledKey) != "false" {
		t.Fatalf("stored = %q, want false", e.stored(storageEnabledKey))
	}
}

func TestStorageSwitchUnrelatedPutDoesNotReadFlags(t *testing.T) {
	e := newSwitchEnv(t, true, true)
	e.queueCopy(t)
	e.store.failing = true
	if _, err := e.svc.checkStorageModuleSwitches(e.ctx, UpdateSystemSettingsRequest{}); err != nil {
		t.Fatalf("empty request read the store: %v", err)
	}
	off := false
	if _, err := e.svc.checkStorageModuleSwitches(e.ctx, UpdateSystemSettingsRequest{StorageEnabled: &off}); !errors.Is(err, e.store.err) {
		t.Fatalf("read failure = %v, want the read error", err)
	}
}

func TestStorageModuleFlipRepublishesDocuments(t *testing.T) {
	e := newSwitchEnv(t, false, false)
	on := true
	if err := e.put(UpdateSystemSettingsRequest{StorageEnabled: &on}); err != nil {
		t.Fatal(err)
	}
	sort.Strings(e.changed)
	if len(e.changed) != 2 || e.changed[0] != "srv_a" || e.changed[1] != "srv_b" {
		t.Fatalf("republished = %v, want both servers", e.changed)
	}
	e.changed = nil
	if err := e.put(UpdateSystemSettingsRequest{StorageEnabled: &on}); err != nil {
		t.Fatal(err)
	}
	// Mirror flips while storage is on change the effective mirror: republish.
	mir := true
	if err := e.put(UpdateSystemSettingsRequest{MirrorEnabled: &mir}); err != nil {
		t.Fatal(err)
	}
	if len(e.changed) != 2 {
		t.Fatalf("effective mirror flip republished %v, want 2 servers", e.changed)
	}
	e.changed = nil
	theme := "default"
	if err := e.put(UpdateSystemSettingsRequest{Theme: &theme}); err != nil {
		t.Fatal(err)
	}
	if len(e.changed) != 0 {
		t.Fatalf("unrelated PUT republished %v", e.changed)
	}
}

func TestMirrorSwitchOffRefusedWhileCacheDeleteActive(t *testing.T) {
	e := newSwitchEnv(t, true, true)
	e.queueCacheDelete(t)
	off := false
	if err := e.put(UpdateSystemSettingsRequest{MirrorEnabled: &off}); !errors.Is(err, ErrMirrorModuleInUse) {
		t.Fatalf("mirror off with active cache delete = %v, want ErrMirrorModuleInUse", err)
	}
	if e.stored(mirrorEnabledKey) != "true" {
		t.Fatalf("stored mirror_enabled = %q, want true", e.stored(mirrorEnabledKey))
	}
}

func TestStorageModuleFlipOffRepublishesAndRawMirrorFlipDoesNot(t *testing.T) {
	e := newSwitchEnv(t, true, true)
	off := false
	if err := e.put(UpdateSystemSettingsRequest{StorageEnabled: &off}); err != nil {
		t.Fatal(err)
	}
	sort.Strings(e.changed)
	if len(e.changed) != 2 || e.changed[0] != "srv_a" || e.changed[1] != "srv_b" {
		t.Fatalf("storage off republished %v, want both servers", e.changed)
	}
	// With storage off a raw mirror flip leaves the effective mirror off: no republish.
	e.changed = nil
	if err := e.put(UpdateSystemSettingsRequest{MirrorEnabled: &off}); err != nil {
		t.Fatal(err)
	}
	on := true
	if err := e.put(UpdateSystemSettingsRequest{MirrorEnabled: &on}); err != nil {
		t.Fatal(err)
	}
	if len(e.changed) != 0 {
		t.Fatalf("raw mirror flip with storage off republished %v", e.changed)
	}
}
