// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"testing"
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

	// A failed read is reported and not retained.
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
