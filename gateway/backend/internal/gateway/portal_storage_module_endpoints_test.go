// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/portal"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// moduleOffEnv is the roles environment with both storage switches stored off.
type moduleOffEnv struct {
	rolesEndpointEnv
	settings portal.SystemSettingsStore
}

func newModuleOffEnv(t *testing.T, storage, mirror bool) moduleOffEnv {
	t.Helper()
	settings := portal.NewMemorySystemSettings()
	srv, dir := newAuthTestServerWithDeps(t, nil, func(d *portal.ServiceDeps) { d.SystemSettings = settings })
	env := moduleOffEnv{rolesEndpointEnv: newRolesEndpointEnvOn(t, srv, dir), settings: settings}
	env.set(t, storage, mirror)
	return env
}

func (e moduleOffEnv) set(t *testing.T, storage, mirror bool) {
	t.Helper()
	for k, v := range map[string]bool{"storage_enabled": storage, "mirror_enabled": mirror} {
		val := "false"
		if v {
			val = "true"
		}
		if err := e.settings.SetSystemSetting(context.Background(), k, val, time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
}

func (e moduleOffEnv) code(t *testing.T, method, path string, wantStatus int) string {
	t.Helper()
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	doGroupReq(t, e.srv, e.owner, method, path, nil, wantStatus, &body)
	return body.Error.Code
}

func TestStorageRoutesRefusedWhenModuleOff(t *testing.T) {
	env := newModuleOffEnv(t, false, true)
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/api/portal/storage-servers"},
		{http.MethodGet, "/api/portal/storage-servers/s1/packages"},
		{http.MethodGet, "/api/portal/storage-servers/s1/jobs"},
		{http.MethodPost, "/api/portal/storage-servers/s1/uploads"},
		{http.MethodPost, "/api/portal/storage-servers/s1/hf/imports"},
		{http.MethodPost, "/api/portal/storage-jobs/j1/cancel"},
		{http.MethodGet, "/api/portal/servers/a1/storage-jobs"},
		{http.MethodGet, "/api/portal/servers/a1/installed-packages"},
		{http.MethodGet, "/api/portal/resource-groups/rg1/storage-provisions"},
	} {
		if got := env.code(t, c.method, c.path, http.StatusConflict); got != "storage.module_disabled" {
			t.Errorf("%s %s code = %q, want storage.module_disabled", c.method, c.path, got)
		}
	}
}

func TestMirrorRoutesRefusedWhenModuleOff(t *testing.T) {
	routes := []struct{ method, path string }{
		{http.MethodGet, "/api/portal/mirror/sources"},
		{http.MethodGet, "/api/portal/storage-servers/s1/mirror"},
		{http.MethodPost, "/api/portal/storage-servers/s1/mirror/cache-deletes"},
		{http.MethodGet, "/api/portal/storage-servers/s1/mirror/cache-listings/x"},
		{http.MethodGet, "/api/portal/servers/a1/mirror"},
		{http.MethodPost, "/api/portal/servers/a1/mirror/rotate-key"},
	}
	for _, tc := range []struct {
		name            string
		storage, mirror bool
		want            string
	}{
		{"storage off", false, true, "storage.module_disabled"},
		{"mirror off", true, false, "mirror.module_disabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newModuleOffEnv(t, tc.storage, tc.mirror)
			for _, c := range routes {
				if got := env.code(t, c.method, c.path, http.StatusConflict); got != tc.want {
					t.Errorf("%s %s code = %q, want %s", c.method, c.path, got, tc.want)
				}
			}
		})
	}
}

// The mirror being off leaves the storage routes alone.
func TestStorageRoutesWorkWhileOnlyMirrorOff(t *testing.T) {
	env := newModuleOffEnv(t, true, false)
	doGroupReq(t, env.srv, env.owner, http.MethodGet, "/api/portal/storage-servers", nil, http.StatusOK, nil)
}

func TestStorageModuleGuardAfterAuth(t *testing.T) {
	env := newModuleOffEnv(t, false, false)
	for _, path := range []string{"/api/portal/storage-servers", "/api/portal/mirror/sources", "/api/portal/storage-servers/s1/mirror"} {
		rec := httptest.NewRecorder()
		env.srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, strings.NewReader("")))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("unauthenticated GET %s = %d, want 401", path, rec.Code)
		}
	}
}

func TestStorageModuleProbe(t *testing.T) {
	type probe struct {
		Storage bool `json:"storage_enabled"`
		Mirror  bool `json:"mirror_enabled"`
	}
	for _, tc := range []struct {
		name            string
		storage, mirror bool
		want            probe
	}{
		{"both on", true, true, probe{true, true}},
		{"storage off, mirror stored on", false, true, probe{false, false}},
		{"mirror off", true, false, probe{true, false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newModuleOffEnv(t, tc.storage, tc.mirror)
			var got probe
			// Any signed-in user may ask, the module on or off.
			doGroupReq(t, env.srv, env.stranger, http.MethodGet, "/api/portal/storage/enabled", nil, http.StatusOK, &got)
			if got != tc.want {
				t.Fatalf("probe = %+v, want %+v", got, tc.want)
			}
		})
	}
	env := newModuleOffEnv(t, true, true)
	doGroupReq(t, env.srv, env.stranger, http.MethodPost, "/api/portal/storage/enabled", nil, http.StatusMethodNotAllowed, nil)
	rec := httptest.NewRecorder()
	env.srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/portal/storage/enabled", strings.NewReader("")))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated probe = %d, want 401", rec.Code)
	}
}

func TestServerRolesAddStorageWhileModuleOffIs409(t *testing.T) {
	env := newModuleOffEnv(t, false, false)
	body := map[string]any{"roles": []string{"ai", "storage"}}
	var out struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	doGroupReq(t, env.srv, env.owner, http.MethodPut, "/api/portal/servers/"+env.aiServer+"/roles", body, http.StatusConflict, &out)
	if out.Error.Code != "storage.module_disabled" {
		t.Fatalf("code = %q", out.Error.Code)
	}
}

func TestCreateServerWithStorageRoleWhileModuleOff(t *testing.T) {
	env := newModuleOffEnv(t, false, false)
	create := func(name string, roles []string, want int) string {
		body := map[string]any{
			"name": name, "domain": name + ".example.test", "roles": roles,
			"admin_group_ids": []string{env.adminGroupID},
		}
		var out struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		doGroupReq(t, env.srv, env.owner, http.MethodPost, "/api/portal/servers", body, want, &out)
		return out.Error.Code
	}
	if got := create("st-off", []string{"storage"}, http.StatusConflict); got != "storage.module_disabled" {
		t.Fatalf("code = %q, want storage.module_disabled", got)
	}
	create("ai-off", []string{"ai"}, http.StatusCreated)
	env.set(t, true, false)
	create("st-on", []string{"storage"}, http.StatusCreated)
}

// failingSettings is a settings store whose read fails once fail is set.
type failingSettings struct {
	portal.SystemSettingsStore
	fail *atomic.Bool
}

func (f failingSettings) SystemSettings(ctx context.Context) (map[string]string, error) {
	if f.fail.Load() {
		return nil, context.DeadlineExceeded
	}
	return f.SystemSettingsStore.SystemSettings(ctx)
}

func TestStorageModuleProbeReadErrorFailsClosed(t *testing.T) {
	fail := &atomic.Bool{}
	srv, dir := newAuthTestServerWithDeps(t, nil, func(d *portal.ServiceDeps) {
		d.SystemSettings = failingSettings{portal.NewMemorySystemSettings(), fail}
	})
	env := newRolesEndpointEnvOn(t, srv, dir)
	fail.Store(true)
	var got struct {
		Storage bool `json:"storage_enabled"`
		Mirror  bool `json:"mirror_enabled"`
	}
	doGroupReq(t, srv, env.stranger, http.MethodGet, "/api/portal/storage/enabled", nil, http.StatusOK, &got)
	if got.Storage || got.Mirror {
		t.Fatalf("probe on a read error = %+v, want both false", got)
	}
}

func TestFilesProbeEndpoint(t *testing.T) {
	type probe struct {
		Files bool `json:"files_enabled"`
	}
	for _, tc := range []struct {
		name           string
		storage, files bool
		want           bool
	}{
		{"both on", true, true, true},
		{"files stored on, storage off", false, true, false},
		{"files off", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newModuleOffEnv(t, tc.storage, false)
			val := "false"
			if tc.files {
				val = "true"
			}
			if err := env.settings.SetSystemSetting(context.Background(), "files_enabled", val, time.Time{}); err != nil {
				t.Fatal(err)
			}
			var got probe
			doGroupReq(t, env.srv, env.stranger, http.MethodGet, "/api/portal/files/enabled", nil, http.StatusOK, &got)
			if got.Files != tc.want {
				t.Fatalf("probe = %+v, want files_enabled=%v", got, tc.want)
			}
		})
	}
	env := newModuleOffEnv(t, true, false)
	doGroupReq(t, env.srv, env.stranger, http.MethodPost, "/api/portal/files/enabled", nil, http.StatusMethodNotAllowed, nil)
	rec := httptest.NewRecorder()
	env.srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/portal/files/enabled", strings.NewReader("")))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated probe = %d, want 401", rec.Code)
	}
}

func TestRequireFilesModuleAnswersMasterFirst(t *testing.T) {
	for _, tc := range []struct {
		name           string
		storage, files bool
		wantOK         bool
		wantStatus     int
		wantCode       string
	}{
		{"storage off", false, true, false, http.StatusConflict, "storage.module_disabled"},
		{"files off", true, false, false, http.StatusConflict, "files.module_disabled"},
		{"both on", true, true, true, http.StatusOK, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newModuleOffEnv(t, tc.storage, false)
			val := "false"
			if tc.files {
				val = "true"
			}
			if err := env.settings.SetSystemSetting(context.Background(), "files_enabled", val, time.Time{}); err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			ok := env.srv.requireFilesModule(rec, httptest.NewRequest(http.MethodGet, "/", nil))
			if ok != tc.wantOK || rec.Code != tc.wantStatus || (tc.wantCode != "" && !strings.Contains(rec.Body.String(), tc.wantCode)) {
				t.Fatalf("ok=%v status=%d body=%s, want ok=%v status=%d code=%q", ok, rec.Code, rec.Body.String(), tc.wantOK, tc.wantStatus, tc.wantCode)
			}
		})
	}
}
