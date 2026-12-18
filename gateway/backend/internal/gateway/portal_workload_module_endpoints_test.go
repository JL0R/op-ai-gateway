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

func setWorkloadSwitch(t *testing.T, settings portal.SystemSettingsStore, on bool) {
	t.Helper()
	val := "false"
	if on {
		val = "true"
	}
	if err := settings.SetSystemSetting(context.Background(), "workload_enabled", val, time.Time{}); err != nil {
		t.Fatal(err)
	}
}

func TestWorkloadModuleProbe(t *testing.T) {
	for _, on := range []bool{false, true} {
		env := newModuleOffEnv(t, false, false)
		setWorkloadSwitch(t, env.settings, on)
		var got struct {
			Enabled bool `json:"enabled"`
		}
		// Any signed-in user may ask, the module on or off.
		doGroupReq(t, env.srv, env.stranger, http.MethodGet, "/api/portal/workload/enabled", nil, http.StatusOK, &got)
		if got.Enabled != on {
			t.Fatalf("probe enabled = %v, want %v", got.Enabled, on)
		}
	}
	env := newModuleOffEnv(t, false, false)
	doGroupReq(t, env.srv, env.stranger, http.MethodPost, "/api/portal/workload/enabled", nil, http.StatusMethodNotAllowed, nil)
	rec := httptest.NewRecorder()
	env.srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/portal/workload/enabled", strings.NewReader("")))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated probe = %d, want 401", rec.Code)
	}
}

func TestWorkloadModuleProbeReadErrorFailsClosed(t *testing.T) {
	fail := &atomic.Bool{}
	srv, dir := newAuthTestServerWithDeps(t, nil, func(d *portal.ServiceDeps) {
		d.SystemSettings = failingSettings{portal.NewMemorySystemSettings(), fail}
	})
	env := newRolesEndpointEnvOn(t, srv, dir)
	fail.Store(true)
	var got struct {
		Enabled bool `json:"enabled"`
	}
	doGroupReq(t, srv, env.stranger, http.MethodGet, "/api/portal/workload/enabled", nil, http.StatusOK, &got)
	if got.Enabled {
		t.Fatal("probe enabled on a read error, want fail closed")
	}
}

func TestRequireWorkloadModuleAnswers409(t *testing.T) {
	env := newModuleOffEnv(t, false, false)
	guarded := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !env.srv.requireWorkloadModule(w, r) {
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	call := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		guarded.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", strings.NewReader("")))
		return rec
	}
	rec := call()
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"workload.module_disabled"`) {
		t.Fatalf("module off = %d %s, want 409 workload.module_disabled", rec.Code, rec.Body.String())
	}
	setWorkloadSwitch(t, env.settings, true)
	if rec := call(); rec.Code != http.StatusNoContent {
		t.Fatalf("module on = %d, want 204", rec.Code)
	}
}
