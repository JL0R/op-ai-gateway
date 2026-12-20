// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func setMcpSwitch(t *testing.T, settings portal.SystemSettingsStore, on bool) {
	t.Helper()
	val := "false"
	if on {
		val = "true"
	}
	if err := settings.SetSystemSetting(context.Background(), "mcp_enabled", val, time.Time{}); err != nil {
		t.Fatal(err)
	}
}

func newMcpEndpointEnv(t *testing.T) moduleOffEnv {
	t.Helper()
	settings := portal.NewMemorySystemSettings()
	srv, dir := newAuthTestServerWithDeps(t, nil, func(d *portal.ServiceDeps) {
		d.SystemSettings = settings
		d.SettingsVolatile = true
	})
	env := moduleOffEnv{rolesEndpointEnv: newRolesEndpointEnvOn(t, srv, dir), settings: settings}
	setMcpSwitch(t, settings, true)
	return env
}

func TestMcpModuleProbe(t *testing.T) {
	for _, on := range []bool{false, true} {
		env := newMcpEndpointEnv(t) // a fresh service: the switch read is cached for 5 s
		setMcpSwitch(t, env.settings, on)
		var got struct {
			Enabled   bool `json:"enabled"`
			CanManage bool `json:"can_manage_mcp_servers"`
		}
		doGroupReq(t, env.srv, env.stranger, http.MethodGet, "/api/portal/mcp/enabled", nil, http.StatusOK, &got)
		if got.Enabled != on {
			t.Fatalf("probe enabled = %v, want %v", got.Enabled, on)
		}
		if got.CanManage {
			t.Fatal("a stranger must not be told they can manage MCP servers")
		}
		// An admin may manage while the module is on, and never while it is off.
		var admin struct {
			CanManage bool `json:"can_manage_mcp_servers"`
		}
		doGroupReq(t, env.srv, env.owner, http.MethodGet, "/api/portal/mcp/enabled", nil, http.StatusOK, &admin)
		if admin.CanManage != on {
			t.Fatalf("admin can_manage = %v, want %v", admin.CanManage, on)
		}
	}
	env := newMcpEndpointEnv(t)
	doGroupReq(t, env.srv, env.stranger, http.MethodPost, "/api/portal/mcp/enabled", nil, http.StatusMethodNotAllowed, nil)
}

func TestPortalMcpServerRoutes(t *testing.T) {
	env := newMcpEndpointEnv(t)
	do := func(cookie *http.Cookie, method, path, body string) (int, string, []byte) {
		rec := doJSON(t, env.srv, cookie, method, path, body)
		code := ""
		if rec.Code >= 400 {
			code = errorCode(t, rec)
		}
		return rec.Code, code, rec.Body.Bytes()
	}
	const list = "/api/portal/mcp-servers"

	// Status codes per sentinel on create.
	for body, want := range map[string]struct {
		status int
		code   string
	}{
		`{"slug":"a","kind":"builtin_images"}`:                                                                    {400, "mcp.slug_invalid"},
		`{"slug":"has_underscore","kind":"builtin_images"}`:                                                       {400, "mcp.slug_invalid"},
		`{"slug":"good","kind":"nope"}`:                                                                           {400, "mcp.kind_invalid"},
		`{"slug":"good","kind":"container"}`:                                                                      {409, "workload.module_disabled"},
		`{"slug":"good","kind":"builtin_web_search","settings":{"provider":"brave","max_results":99}}`:            {400, "mcp.settings_invalid"},
		`{"slug":"good","kind":"builtin_web_search","settings":{"provider":"brave","domains":["https://x.com"]}}`: {400, "mcp.domain_invalid"},
		`{"slug":"good","kind":"builtin_images","name":"` + strings.Repeat("n", 121) + `"}`:                       {400, "mcp.name_invalid"},
		`{"slug":"good","kind":"builtin_images","description":"` + strings.Repeat("d", 2001) + `"}`:               {400, "mcp.description_invalid"},
	} {
		if code, ec, _ := do(env.owner, http.MethodPost, list, body); code != want.status || ec != want.code {
			t.Fatalf("%s = %d %q, want %d %s", body, code, ec, want.status, want.code)
		}
	}

	// A decode error does not echo the body (it may hold a secret).
	code, ec, raw := do(env.owner, http.MethodPost, list, `{"slug":"good","kind":"builtin_web_search","settings":"sk-leak-me",`)
	if code != http.StatusBadRequest || strings.Contains(string(raw), "sk-leak-me") || ec == "" {
		t.Fatalf("bad json = %d %q %s", code, ec, raw)
	}
	code, _, raw = do(env.owner, http.MethodPost, list, `{"slug":123}`)
	if code != http.StatusBadRequest || strings.Contains(string(raw), "123") {
		t.Fatalf("type error = %d %s, want 400 without echoing the value", code, raw)
	}

	code, _, raw = do(env.owner, http.MethodPost, list, `{"slug":"web-one","name":"Web","kind":"builtin_web_search","settings":{"provider":"brave","brave_api_key":"sk-top-secret","domains":["Example.com"]}}`)
	if code != http.StatusCreated || strings.Contains(string(raw), "sk-top-secret") || strings.Contains(string(raw), "enc:") {
		t.Fatalf("create = %d %s", code, raw)
	}
	var dto portal.McpServerDTO
	if err := json.Unmarshal(raw, &dto); err != nil || dto.ID == "" || !strings.Contains(string(dto.Settings), `"brave_api_key_set":true`) {
		t.Fatalf("dto = %+v %v", dto, err)
	}
	if code, ec, _ := do(env.owner, http.MethodPost, list, `{"slug":"web-one","kind":"builtin_images"}`); code != http.StatusConflict || ec != "mcp.slug_taken" {
		t.Fatalf("dup = %d %q, want 409 mcp.slug_taken", code, ec)
	}

	item := list + "/" + dto.ID
	if code, _, raw := do(env.owner, http.MethodGet, list, ""); code != http.StatusOK || !strings.Contains(string(raw), dto.ID) || strings.Contains(string(raw), "sk-top-secret") {
		t.Fatalf("list = %d %s", code, raw)
	}
	if code, _, _ := do(env.owner, http.MethodGet, item, ""); code != http.StatusOK {
		t.Fatalf("get = %d", code)
	}
	if code, ec, _ := do(env.owner, http.MethodGet, list+"/mcp_missing", ""); code != http.StatusNotFound || ec != "mcp.server_not_found" {
		t.Fatalf("unknown id = %d %q", code, ec)
	}
	if code, ec, _ := do(env.owner, http.MethodPatch, item, `{"slug":"renamed"}`); code != http.StatusBadRequest || ec != "mcp.slug_immutable" {
		t.Fatalf("patch slug = %d %q", code, ec)
	}
	if code, _, raw := do(env.owner, http.MethodPatch, item, `{"enabled":false}`); code != http.StatusOK || !strings.Contains(string(raw), `"enabled":false`) {
		t.Fatalf("patch = %d %s", code, raw)
	}
	if code, _, _ := do(env.owner, http.MethodPut, item, `{}`); code != http.StatusMethodNotAllowed {
		t.Fatalf("put on the item = %d, want 405", code)
	}
	if rec := doJSON(t, env.srv, env.owner, http.MethodGet, item+"/nope", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown sub-route = %d, want 404", rec.Code)
	}

	// Admin scope: a plain user is refused on every method.
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, list, ""},
		{http.MethodPost, list, `{"slug":"zz","kind":"builtin_images"}`},
		{http.MethodGet, item, ""},
		{http.MethodPatch, item, `{}`},
		{http.MethodDelete, item, ""},
		{http.MethodGet, item + "/calls", ""},
		{http.MethodPut, item + "/resource-groups", `{"resource_group_ids":[]}`},
	} {
		if code, ec, _ := do(env.stranger, c.method, c.path, c.body); code != http.StatusForbidden || ec != portal.CodePrincipalForbidden {
			t.Fatalf("stranger %s %s = %d %q, want 403", c.method, c.path, code, ec)
		}
	}

	// Calls listing (GET /mcp-servers/{id}/calls?limit=).
	base := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	for i, id := range []string{"call_1", "call_2", "call_3"} {
		if err := env.srv.Routes.InsertMcpToolCall(context.Background(), routing.McpToolCall{
			ID: id, At: base.Add(time.Duration(i) * time.Minute), ServerID: dto.ID, ServerSlug: "web-one", Tool: "web_search", Outcome: "ok",
		}); err != nil {
			t.Fatal(err)
		}
	}
	var calls struct {
		Data []portal.McpToolCallDTO `json:"data"`
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, item+"/calls", nil, http.StatusOK, &calls)
	if len(calls.Data) != 3 || calls.Data[0].ID != "call_3" || calls.Data[0].ServerSlug != "web-one" {
		t.Fatalf("calls = %+v, want 3 newest first", calls.Data)
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, item+"/calls?limit=2", nil, http.StatusOK, &calls)
	if len(calls.Data) != 2 {
		t.Fatalf("limit=2 returned %d", len(calls.Data))
	}
	for _, bad := range []string{"0", "-1", "abc"} {
		if code, ec, _ := do(env.owner, http.MethodGet, item+"/calls?limit="+bad, ""); code != http.StatusBadRequest || ec != "mcp.limit_invalid" {
			t.Fatalf("limit=%s = %d %q", bad, code, ec)
		}
	}
	if code, ec, _ := do(env.owner, http.MethodGet, list+"/mcp_missing/calls", ""); code != http.StatusNotFound || ec != "mcp.server_not_found" {
		t.Fatalf("calls of an unknown server = %d %q", code, ec)
	}
	if code, _, _ := do(env.owner, http.MethodPost, item+"/calls", `{}`); code != http.StatusMethodNotAllowed {
		t.Fatalf("POST calls = %d, want 405", code)
	}

	// Resource-group links, server side: an unknown group is a 404.
	if code, ec, _ := do(env.owner, http.MethodPut, item+"/resource-groups", `{"resource_group_ids":["rgrp_missing"]}`); code != http.StatusNotFound || ec != portal.CodeResourceGroupNotFound {
		t.Fatalf("link unknown group = %d %q", code, ec)
	}
	if code, _, _ := do(env.owner, http.MethodPut, item+"/resource-groups", `{"resource_group_ids":[]}`); code != http.StatusOK {
		t.Fatalf("empty replace = %d", code)
	}
	// Group side and candidates: the group does not exist for this owner.
	if code, ec, _ := do(env.owner, http.MethodGet, "/api/portal/resource-groups/rgrp_missing/mcp-server-candidates", ""); code != http.StatusNotFound || ec != portal.CodeResourceGroupNotFound {
		t.Fatalf("candidates of an unknown group = %d %q", code, ec)
	}
	if code, ec, _ := do(env.owner, http.MethodPut, "/api/portal/resource-groups/rgrp_missing/mcp-servers", `{"mcp_server_ids":[]}`); code != http.StatusNotFound || ec != portal.CodeResourceGroupNotFound {
		t.Fatalf("group-side link of an unknown group = %d %q", code, ec)
	}

	// My granted servers: none provisioned yet.
	var mine struct {
		Data []portal.McpServerRefDTO `json:"data"`
	}
	doGroupReq(t, env.srv, env.stranger, http.MethodGet, "/api/portal/me/mcp-servers", nil, http.StatusOK, &mine)
	if mine.Data == nil || len(mine.Data) != 0 {
		t.Fatalf("my servers = %#v, want an empty list", mine.Data)
	}

	if code, _, _ := do(env.owner, http.MethodDelete, item, ""); code != http.StatusNoContent {
		t.Fatalf("delete = %d", code)
	}
	if code, ec, _ := do(env.owner, http.MethodDelete, item, ""); code != http.StatusNotFound || ec != "mcp.server_not_found" {
		t.Fatalf("second delete = %d %q", code, ec)
	}

	// Module off: every route answers 409 before any lookup.
	setMcpSwitch(t, env.settings, false)
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, list},
		{http.MethodPost, list},
		{http.MethodGet, item},
		{http.MethodGet, item + "/calls"},
		{http.MethodGet, "/api/portal/me/mcp-servers"},
		{http.MethodGet, "/api/portal/resource-groups/rgrp_x/mcp-server-candidates"},
		{http.MethodPut, "/api/portal/resource-groups/rgrp_x/mcp-servers"},
	} {
		if code, ec, _ := do(env.owner, c.method, c.path, `{}`); code != http.StatusConflict || ec != "mcp.module_disabled" {
			t.Fatalf("module off %s %s = %d %q, want 409 mcp.module_disabled", c.method, c.path, code, ec)
		}
	}
}

func TestPortalMcpSecretNeedsEncryptionKey(t *testing.T) {
	settings := portal.NewMemorySystemSettings()
	srv, dir := newAuthTestServerWithDeps(t, nil, func(d *portal.ServiceDeps) { d.SystemSettings = settings }) // no cipher, not volatile
	env := moduleOffEnv{rolesEndpointEnv: newRolesEndpointEnvOn(t, srv, dir), settings: settings}
	setMcpSwitch(t, settings, true)
	rec := doJSON(t, env.srv, env.owner, http.MethodPost, "/api/portal/mcp-servers", `{"slug":"nokey","kind":"builtin_web_search","settings":{"provider":"brave","brave_api_key":"sk-x"}}`)
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "mcp.secret_key_required" || strings.Contains(rec.Body.String(), "sk-x") {
		t.Fatalf("secret without a key = %d %s", rec.Code, rec.Body.String())
	}
}

func TestTokenMcpCallsRoute(t *testing.T) {
	env := newMcpEndpointEnv(t)
	var created portal.CreateTokenResponse
	doGroupReq(t, env.srv, env.owner, http.MethodPost, "/api/portal/tokens", map[string]any{"name": "mcp-tok", "scopes": []string{"gateway:use"}}, http.StatusCreated, &created)
	if created.Token.McpAccess != "none" || len(created.Token.McpEffectiveServers) != 0 {
		t.Fatalf("created token mcp = %q %v", created.Token.McpAccess, created.Token.McpEffectiveServers)
	}
	base := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	for i, id := range []string{"tc_1", "tc_2", "tc_3"} {
		if err := env.srv.Routes.InsertMcpToolCall(context.Background(), routing.McpToolCall{
			ID: id, At: base.Add(time.Duration(i) * time.Minute), ServerID: "mcp_x", ServerSlug: "web-one", Tool: "web_search", TokenID: created.Token.ID, Outcome: "ok",
		}); err != nil {
			t.Fatal(err)
		}
	}
	path := "/api/portal/tokens/" + created.Token.ID + "/mcp-calls"
	var calls struct {
		Data []portal.McpToolCallDTO `json:"data"`
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, path, nil, http.StatusOK, &calls)
	if len(calls.Data) != 3 || calls.Data[0].ID != "tc_3" {
		t.Fatalf("calls = %+v, want 3 newest first", calls.Data)
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, path+"?limit=2", nil, http.StatusOK, &calls)
	if len(calls.Data) != 2 {
		t.Fatalf("limit=2 returned %d", len(calls.Data))
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, path+"?limit=0", nil, http.StatusBadRequest, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodPost, path, map[string]any{}, http.StatusMethodNotAllowed, nil)
	// A foreign token and an unknown id are the same 404.
	doGroupReq(t, env.srv, env.stranger, http.MethodGet, path, nil, http.StatusNotFound, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodGet, "/api/portal/tokens/tok_missing/mcp-calls", nil, http.StatusNotFound, nil)
	// Patching: bad access and an ungranted selection are 400 with their codes.
	rec := doJSON(t, env.srv, env.owner, http.MethodPatch, "/api/portal/tokens/"+created.Token.ID, `{"mcp_access":"some"}`)
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "token.mcp_access_invalid" {
		t.Fatalf("bad access = %d %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, env.srv, env.owner, http.MethodPatch, "/api/portal/tokens/"+created.Token.ID, `{"mcp_access":"selected","mcp_server_ids":["mcp_nope"]}`)
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "token.mcp_server_not_granted" {
		t.Fatalf("ungranted = %d %s", rec.Code, rec.Body.String())
	}
	// The service-token picker is gated like the service's tokens.
	rec = doJSON(t, env.srv, env.stranger, http.MethodGet, "/api/portal/services/svc_missing/mcp-servers", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("picker of an unknown service = %d", rec.Code)
	}
	setMcpSwitch(t, env.settings, false)
	rec = doJSON(t, env.srv, env.owner, http.MethodGet, path, "")
	if rec.Code != http.StatusConflict || errorCode(t, rec) != "mcp.module_disabled" {
		t.Fatalf("module off = %d %s", rec.Code, rec.Body.String())
	}
}

func TestTokenCreateMcpValidationCodes(t *testing.T) {
	env := newMcpEndpointEnv(t)
	for body, want := range map[string]string{
		`{"name":"t1","scopes":["gateway:use"],"mcp_access":"some"}`:                                   "token.mcp_access_invalid",
		`{"name":"t2","scopes":["gateway:use"],"mcp_access":"selected","mcp_server_ids":["mcp_nope"]}`: "token.mcp_server_not_granted",
	} {
		rec := doJSON(t, env.srv, env.owner, http.MethodPost, "/api/portal/tokens", body)
		if rec.Code != http.StatusBadRequest || errorCode(t, rec) != want {
			t.Fatalf("POST %s = %d %s, want 400 %s", body, rec.Code, rec.Body.String(), want)
		}
	}
	rec := doJSON(t, env.srv, env.owner, http.MethodPost, "/api/portal/tokens/tok_x/mcp-calls", "{}")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST mcp-calls = %d", rec.Code)
	}
	setMcpSwitch(t, env.settings, false)
	rec = doJSON(t, env.srv, env.owner, http.MethodPost, "/api/portal/tokens/tok_x/mcp-calls", "{}")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST mcp-calls with module off = %d, want 405 before 409", rec.Code)
	}
}

func TestPortalMcpServerTestRoute(t *testing.T) {
	env := newMcpEndpointEnv(t)
	var status atomic.Int32
	var gotAuth atomic.Value
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth.Store(r.Header.Get("Authorization"))
		if s := int(status.Load()); s != 0 {
			w.WriteHeader(s)
			_, _ = w.Write([]byte("provider-body-secret"))
			return
		}
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer ts.Close()
	do := func(cookie *http.Cookie, path, body string) (int, string, string) {
		rec := doJSON(t, env.srv, cookie, http.MethodPost, path, body)
		code := ""
		if rec.Code >= 400 {
			code = errorCode(t, rec)
		}
		return rec.Code, code, rec.Body.String()
	}
	code, _, raw := do(env.owner, "/api/portal/mcp-servers", `{"slug":"search","kind":"builtin_web_search","settings":{"provider":"searxng","searxng_url":"`+ts.URL+`","searxng_auth_header":"Bearer stored"}}`)
	if code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, raw)
	}
	var dto portal.McpServerDTO
	_ = json.Unmarshal([]byte(raw), &dto)
	path := "/api/portal/mcp-servers/" + dto.ID + "/test"

	if code, _, raw := do(env.owner, path, ``); code != http.StatusOK || strings.TrimSpace(raw) != `{"ok":true}` || gotAuth.Load() != "Bearer stored" {
		t.Fatalf("stored settings = %d %s (auth %v)", code, raw, gotAuth.Load())
	}
	// Unsaved form values win; an absent secret keeps the stored one.
	if code, _, raw := do(env.owner, path, `{"settings":{"provider":"searxng","searxng_url":"`+ts.URL+`","searxng_auth_header":"Bearer typed"}}`); code != http.StatusOK || !strings.Contains(raw, `"ok":true`) || gotAuth.Load() != "Bearer typed" {
		t.Fatalf("override = %d %s (auth %v)", code, raw, gotAuth.Load())
	}
	if code, _, raw := do(env.owner, path, `{"settings":{"provider":"searxng","searxng_url":"`+ts.URL+`"}}`); code != http.StatusOK || gotAuth.Load() != "Bearer stored" {
		t.Fatalf("absent secret = %d %s (auth %v)", code, raw, gotAuth.Load())
	}
	// A failed test answers 200 with the code and no provider body.
	for st, want := range map[int32]string{401: "provider_auth_failed", 429: "provider_rate_limited", 500: "provider_unavailable"} {
		status.Store(st)
		code, _, raw := do(env.owner, path, ``)
		if code != http.StatusOK || !strings.Contains(raw, `"ok":false`) || !strings.Contains(raw, want) || strings.Contains(raw, "provider-body-secret") {
			t.Fatalf("status %d = %d %s, want %s", st, code, raw, want)
		}
	}
	status.Store(0)
	if code, ec, _ := do(env.owner, path, `{"settings":{"provider":"nope"}}`); code != http.StatusBadRequest || ec != "mcp.settings_invalid" {
		t.Fatalf("invalid override = %d %q", code, ec)
	}
	if code, ec, _ := do(env.owner, "/api/portal/mcp-servers/mcp_missing/test", ``); code != http.StatusNotFound || ec != "mcp.server_not_found" {
		t.Fatalf("unknown id = %d %q", code, ec)
	}
	if code, _, _ := do(env.stranger, path, ``); code != http.StatusForbidden {
		t.Fatalf("non-admin = %d, want 403", code)
	}
	if rec := doJSON(t, env.srv, env.owner, http.MethodGet, path, ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d", rec.Code)
	}
	_, _, img := do(env.owner, "/api/portal/mcp-servers", `{"slug":"pics","kind":"builtin_images"}`)
	var imgDTO portal.McpServerDTO
	_ = json.Unmarshal([]byte(img), &imgDTO)
	if code, ec, _ := do(env.owner, "/api/portal/mcp-servers/"+imgDTO.ID+"/test", ``); code != http.StatusBadRequest || ec != "mcp.kind_invalid" {
		t.Fatalf("images kind = %d %q", code, ec)
	}
	setMcpSwitch(t, env.settings, false)
	if code, ec, _ := do(env.owner, path, ``); code != http.StatusConflict || ec != "mcp.module_disabled" {
		t.Fatalf("module off = %d %q", code, ec)
	}
}

func TestMcpTestUnavailableIsMapped(t *testing.T) {
	rec := httptest.NewRecorder()
	writeMcpError(rec, errMcpTestUnavailable)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "mcp.test_unavailable") {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
}

// TestTokenHostedWebSearchHTTP pins the wire codes of the per-token hosted web
// search setting on the user-token create ladder AND the PATCH mapper: an
// ungranted id is token.mcp_server_not_granted, a granted non-web-search server
// is token.hosted_web_search_kind_invalid (both 400), a granted web search
// server round-trips, and "" clears it.
func TestTokenHostedWebSearchHTTP(t *testing.T) {
	env := newMcpEndpointEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()
	var ws, img portal.McpServerDTO
	doGroupReq(t, env.srv, env.owner, http.MethodPost, "/api/portal/mcp-servers", map[string]any{"slug": "hws-web", "kind": "builtin_web_search", "settings": map[string]any{"provider": "duckduckgo"}}, http.StatusCreated, &ws)
	doGroupReq(t, env.srv, env.owner, http.MethodPost, "/api/portal/mcp-servers", map[string]any{"slug": "hws-img", "kind": "builtin_images"}, http.StatusCreated, &img)
	var granted, ungranted portal.McpServerDTO
	doGroupReq(t, env.srv, env.owner, http.MethodPost, "/api/portal/mcp-servers", map[string]any{"slug": "hws-ungranted", "kind": "builtin_web_search", "settings": map[string]any{"provider": "duckduckgo"}}, http.StatusCreated, &ungranted)
	granted = ws
	if err := env.srv.Routes.CreateResourceGroup(ctx, routing.ResourceGroup{ID: "rgrp_hws", Name: "hws", Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{granted.ID, img.ID} {
		if err := env.srv.Routes.SetResourceGroupMcpServer(ctx, "rgrp_hws", id); err != nil {
			t.Fatal(err)
		}
	}
	if err := env.srv.Routes.SetResourceGroupProvision(ctx, "rgrp_hws", routing.ProvisionKindUser, "usr_owner"); err != nil {
		t.Fatal(err)
	}
	post := func(id string) *httptest.ResponseRecorder {
		return doJSON(t, env.srv, env.owner, http.MethodPost, "/api/portal/tokens", `{"name":"n-`+id+`","scopes":["gateway:use"],"hosted_web_search_server_id":"`+id+`"}`)
	}
	for id, want := range map[string]string{ungranted.ID: "token.mcp_server_not_granted", img.ID: "token.hosted_web_search_kind_invalid"} {
		if rec := post(id); rec.Code != http.StatusBadRequest || errorCode(t, rec) != want {
			t.Fatalf("create %s = %d %s, want 400 %s", id, rec.Code, rec.Body.String(), want)
		}
	}
	var created portal.CreateTokenResponse
	doGroupReq(t, env.srv, env.owner, http.MethodPost, "/api/portal/tokens", map[string]any{"name": "hws-ok", "scopes": []string{"gateway:use"}, "hosted_web_search_server_id": granted.ID}, http.StatusCreated, &created)
	if created.Token.HostedWebSearchServerID != granted.ID || !created.Token.HostedWebSearchActive {
		t.Fatalf("created = %+v", created.Token)
	}
	patch := "/api/portal/tokens/" + created.Token.ID
	for id, want := range map[string]string{ungranted.ID: "token.mcp_server_not_granted", img.ID: "token.hosted_web_search_kind_invalid"} {
		if rec := doJSON(t, env.srv, env.owner, http.MethodPatch, patch, `{"hosted_web_search_server_id":"`+id+`"}`); rec.Code != http.StatusBadRequest || errorCode(t, rec) != want {
			t.Fatalf("patch %s = %d %s, want 400 %s", id, rec.Code, rec.Body.String(), want)
		}
	}
	var cleared portal.TokenDTO
	doGroupReq(t, env.srv, env.owner, http.MethodPatch, patch, map[string]any{"hosted_web_search_server_id": ""}, http.StatusOK, &cleared)
	if cleared.HostedWebSearchServerID != "" || cleared.HostedWebSearchActive {
		t.Fatalf("cleared = %+v", cleared)
	}
}

// The service-token mapper carries the same new sentinel as a 400.
func TestServiceErrorMapperHostedWebSearchKind(t *testing.T) {
	for name, write := range map[string]func(http.ResponseWriter, error){
		"service": func(w http.ResponseWriter, err error) { writePortalServiceError(w, err, "service.token_update_failed") },
		"token":   writePortalTokenError,
	} {
		rec := httptest.NewRecorder()
		write(rec, portal.ErrTokenHostedWebSearchKindInvalid)
		if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "token.hosted_web_search_kind_invalid" {
			t.Fatalf("%s mapper = %d %s", name, rec.Code, rec.Body.String())
		}
	}
}

// A credentials write still contended after its retries is a retryable 409,
// not the generic 500.
func TestWriteMcpErrorMapsCredentialsConflict(t *testing.T) {
	rec := httptest.NewRecorder()
	writeMcpError(rec, portal.ErrMcpCredentialsConflict)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"mcp.credentials_conflict"`) {
		t.Fatalf("answer = %d %s; want 409 mcp.credentials_conflict", rec.Code, rec.Body.String())
	}
}
