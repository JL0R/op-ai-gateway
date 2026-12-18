// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"net/http"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"strings"
	"testing"
)

const endpointContainerImage = "registry.example.test/app@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func newWorkloadContainerEnv(t *testing.T) moduleOffEnv {
	t.Helper()
	settings := portal.NewMemorySystemSettings()
	srv, dir := newAuthTestServerWithDeps(t, nil, func(d *portal.ServiceDeps) {
		d.SystemSettings = settings
		d.SettingsVolatile = true
	})
	env := moduleOffEnv{rolesEndpointEnv: newRolesEndpointEnvOn(t, srv, dir), settings: settings}
	seedWorkloadServer(t, env, "srv_wl", []string{routing.ServerRoleWorkload})
	setWorkloadSwitch(t, settings, true)
	return env
}

func containerBody(mutate func(map[string]any)) string {
	m := map[string]any{
		"slug": "app-one", "name": "App one", "server_id": "srv_wl", "image": endpointContainerImage,
		"port": 8080, "memory_mb": 256, "mode": "on_demand",
	}
	if mutate != nil {
		mutate(m)
	}
	raw, _ := json.Marshal(m)
	return string(raw)
}

func TestPortalWorkloadContainersRoutes(t *testing.T) {
	env := newWorkloadContainerEnv(t)
	do := func(method, path, body string) (int, string, []byte) {
		rec := doJSON(t, env.srv, env.owner, method, path, body)
		code := ""
		if rec.Code >= 400 {
			code = errorCode(t, rec)
		}
		return rec.Code, code, rec.Body.Bytes()
	}

	for body, want := range map[string]string{
		containerBody(func(m map[string]any) { m["image"] = "nginx:1.27" }):               "container.image_digest_required",
		containerBody(func(m map[string]any) { m["slug"] = "Bad_Slug" }):                  "container.slug_invalid",
		containerBody(func(m map[string]any) { delete(m, "port") }):                       "container.port_required_for_on_demand",
		containerBody(func(m map[string]any) { m["memory_mb"] = 1 }):                      "container.memory_required",
		containerBody(func(m map[string]any) { m["mode"] = "x" }):                         "container.mode_invalid",
		containerBody(func(m map[string]any) { m["env"] = map[string]string{"1x": "v"} }): "container.env_invalid",
		containerBody(func(m map[string]any) { m["server_id"] = "srv_missing" }):          "server.not_found",
	} {
		if code, ec, _ := do(http.MethodPost, "/api/portal/workload-containers", body); ec != want {
			t.Fatalf("%s = %d %q, want %s", body, code, ec, want)
		}
	}
	if code, _, _ := do(http.MethodPost, "/api/portal/workload-containers", `{`); code != http.StatusBadRequest {
		t.Fatalf("bad json = %d", code)
	}

	code, _, raw := do(http.MethodPost, "/api/portal/workload-containers", containerBody(nil))
	if code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, raw)
	}
	var dto portal.WorkloadContainerDTO
	if err := json.Unmarshal(raw, &dto); err != nil || dto.ID == "" || dto.URLPath != "/containers/app-one/" {
		t.Fatalf("dto = %+v %v", dto, err)
	}
	if code, ec, _ := do(http.MethodPost, "/api/portal/workload-containers", containerBody(nil)); code != http.StatusBadRequest || ec != "container.slug_taken" {
		t.Fatalf("dup = %d %q", code, ec)
	}

	path := "/api/portal/workload-containers/" + dto.ID
	if code, _, raw := do(http.MethodGet, "/api/portal/workload-containers", ""); code != http.StatusOK || !strings.Contains(string(raw), dto.ID) {
		t.Fatalf("list = %d %s", code, raw)
	}
	if code, _, _ := do(http.MethodGet, path, ""); code != http.StatusOK {
		t.Fatalf("get = %d", code)
	}
	if code, _, _ := do(http.MethodPut, path, containerBody(func(m map[string]any) { m["memory_mb"] = 512 })); code != http.StatusOK {
		t.Fatalf("put = %d", code)
	}
	for action, want := range map[string]string{"start": "force_running", "stop": "force_stopped", "reset": ""} {
		code, _, raw := do(http.MethodPost, path+"/"+action, "")
		var got portal.WorkloadContainerDTO
		_ = json.Unmarshal(raw, &got)
		if code != http.StatusOK || got.AdminState != want {
			t.Fatalf("%s = %d %q", action, code, got.AdminState)
		}
	}
	if code, _, _ := do(http.MethodGet, path+"/start", ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("GET start = %d", code)
	}

	// Unknown id, and a caller without the right, both 404.
	for _, p := range []string{"/api/portal/workload-containers/missing", "/api/portal/workload-containers/missing/start", "/api/portal/workload-containers/missing/secrets"} {
		method := http.MethodGet
		body := ""
		if strings.HasSuffix(p, "/start") {
			method = http.MethodPost
		}
		if strings.HasSuffix(p, "/secrets") {
			method, body = http.MethodPut, `{"set":{"A":"b"}}`
		}
		if code, ec, _ := do(method, p, body); code != http.StatusNotFound || ec != "container.not_found" {
			t.Fatalf("%s %s = %d %q", method, p, code, ec)
		}
	}
	if rec := doJSON(t, env.srv, env.stranger, http.MethodGet, path, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("stranger get = %d", rec.Code)
	}

	// Module off: 409 before any lookup, even for an unknown id.
	setWorkloadSwitch(t, env.settings, false)
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/api/portal/workload-containers"},
		{http.MethodPost, "/api/portal/workload-containers"},
		{http.MethodGet, "/api/portal/workload-containers/missing"},
		{http.MethodPost, "/api/portal/workload-containers/missing/start"},
		{http.MethodPut, "/api/portal/workload-containers/missing/secrets"},
	} {
		if code, ec, _ := do(c.method, c.path, `{}`); code != http.StatusConflict || ec != "workload.module_disabled" {
			t.Fatalf("%s %s = %d %q", c.method, c.path, code, ec)
		}
	}
	setWorkloadSwitch(t, env.settings, true)
	if code, _, _ := do(http.MethodDelete, path, ""); code != http.StatusNoContent {
		t.Fatalf("delete = %d", code)
	}
	if code, _, _ := do(http.MethodGet, path, ""); code != http.StatusNotFound {
		t.Fatalf("get after delete = %d", code)
	}
}

func TestPortalWorkloadContainerSecretsNeverEchoed(t *testing.T) {
	env := newWorkloadContainerEnv(t)
	rec := doJSON(t, env.srv, env.owner, http.MethodPost, "/api/portal/workload-containers", containerBody(nil))
	var dto portal.WorkloadContainerDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	const secret = "top-secret-value-42"
	path := "/api/portal/workload-containers/" + dto.ID + "/secrets"
	rec = doJSON(t, env.srv, env.owner, http.MethodPut, path, `{"set":{"API_KEY":"`+secret+`"}}`)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), secret) || !strings.Contains(rec.Body.String(), "API_KEY") {
		t.Fatalf("set = %d %s", rec.Code, rec.Body.String())
	}
	// Error paths never echo the value either.
	for _, body := range []string{
		`{"set":{"bad name":"` + secret + `"}}`,
		`{"set":{"API_KEY":"` + secret + `"},"clear":`,
	} {
		rec = doJSON(t, env.srv, env.owner, http.MethodPut, path, body)
		if rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), secret) {
			t.Fatalf("error body = %d %s", rec.Code, rec.Body.String())
		}
	}
	rec = doJSON(t, env.srv, env.stranger, http.MethodPut, path, `{"set":{"API_KEY":"`+secret+`"}}`)
	if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), secret) {
		t.Fatalf("stranger = %d %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, env.srv, env.owner, http.MethodGet, "/api/portal/workload-containers/"+dto.ID, "")
	if strings.Contains(rec.Body.String(), secret) || !strings.Contains(rec.Body.String(), `"secret_names":["API_KEY"]`) {
		t.Fatalf("get = %s", rec.Body.String())
	}
}

func TestPortalWorkloadContainerResourceGroupRoutes(t *testing.T) {
	env := newWorkloadContainerEnv(t)
	do := func(cookie *http.Cookie, method, path, body string) (int, string, []byte) {
		rec := doJSON(t, env.srv, cookie, method, path, body)
		code := ""
		if rec.Code >= 400 {
			code = errorCode(t, rec)
		}
		return rec.Code, code, rec.Body.Bytes()
	}
	code, _, raw := do(env.owner, http.MethodPost, "/api/portal/workload-containers", containerBody(nil))
	if code != http.StatusCreated {
		t.Fatalf("create container = %d %s", code, raw)
	}
	var ctr portal.WorkloadContainerDTO
	_ = json.Unmarshal(raw, &ctr)
	code, _, raw = do(env.owner, http.MethodPost, "/api/portal/resource-groups", `{"name":"RG","admin_group_ids":["`+env.adminGroupID+`"]}`)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("create rg = %d %s", code, raw)
	}
	var rg portal.ResourceGroupDTO
	_ = json.Unmarshal(raw, &rg)

	// Container side.
	cpath := "/api/portal/workload-containers/" + ctr.ID + "/resource-groups"
	code, _, raw = do(env.owner, http.MethodPut, cpath, `{"resource_group_ids":["`+rg.ID+`"]}`)
	var got portal.WorkloadContainerDTO
	_ = json.Unmarshal(raw, &got)
	if code != http.StatusOK || len(got.ResourceGroupIDs) != 1 || got.ResourceGroupIDs[0] != rg.ID {
		t.Fatalf("link = %d %s", code, raw)
	}
	if code, ec, _ := do(env.owner, http.MethodPut, cpath, `{"resource_group_ids":["rgrp_ghost"]}`); code != http.StatusNotFound || ec != "resource_group.not_found" {
		t.Fatalf("unknown group = %d %q", code, ec)
	}
	if code, ec, _ := do(env.stranger, http.MethodPut, cpath, `{"resource_group_ids":[]}`); code != http.StatusNotFound || ec != "container.not_found" {
		t.Fatalf("stranger = %d %q", code, ec)
	}
	if code, _, _ := do(env.owner, http.MethodGet, cpath, ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d", code)
	}
	if code, _, _ := do(env.owner, http.MethodPut, cpath, `{`); code != http.StatusBadRequest {
		t.Fatalf("bad json = %d", code)
	}

	// Resource-group side.
	rpath := "/api/portal/resource-groups/" + rg.ID
	code, _, raw = do(env.owner, http.MethodPut, rpath+"/containers", `{"container_ids":[]}`)
	var rgGot portal.ResourceGroupDTO
	_ = json.Unmarshal(raw, &rgGot)
	if code != http.StatusOK || len(rgGot.ContainerIDs) != 0 {
		t.Fatalf("unlink = %d %s", code, raw)
	}
	code, _, raw = do(env.owner, http.MethodPut, rpath+"/containers", `{"container_ids":["`+ctr.ID+`"]}`)
	_ = json.Unmarshal(raw, &rgGot)
	if code != http.StatusOK || len(rgGot.ContainerIDs) != 1 {
		t.Fatalf("relink = %d %s", code, raw)
	}
	if code, ec, _ := do(env.owner, http.MethodPut, rpath+"/containers", `{"container_ids":["ctr_ghost"]}`); code != http.StatusNotFound || ec != "container.not_found" {
		t.Fatalf("unknown container = %d %q", code, ec)
	}
	if code, ec, _ := do(env.stranger, http.MethodPut, rpath+"/containers", `{"container_ids":[]}`); code != http.StatusNotFound || ec != "resource_group.not_found" {
		t.Fatalf("stranger = %d %q", code, ec)
	}
	code, _, raw = do(env.owner, http.MethodGet, rpath+"/container-candidates", "")
	if code != http.StatusOK || !strings.Contains(string(raw), ctr.ID) {
		t.Fatalf("candidates = %d %s", code, raw)
	}
	setWorkloadSwitch(t, env.settings, false)
	if code, ec, _ := do(env.owner, http.MethodPut, rpath+"/containers", `{"container_ids":[]}`); code != http.StatusConflict || ec != "workload.module_disabled" {
		t.Fatalf("module off = %d %q", code, ec)
	}
}
