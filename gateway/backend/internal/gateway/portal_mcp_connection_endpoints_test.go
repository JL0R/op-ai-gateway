// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"strings"
	"testing"
	"time"
)

func TestPortalMcpConnectionRoutes(t *testing.T) {
	env := newMcpEndpointEnv(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	const list = "/api/portal/me/mcp-connections"

	// A per_user server with one required field, granted to the stranger user.
	settings := `{"transport":"http","identity":"per_user","user_credentials":[{"name":"api_key","label":"API key","env":"API_KEY","required":true}]}`
	srv, err := env.srv.Routes.CreateMcpServer(ctx, routing.McpServer{
		ID: "mcp_pu", Slug: "peruser", Name: "Per user", Kind: "container", Enabled: true, Settings: json.RawMessage(settings), CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.srv.Routes.CreateResourceGroup(ctx, routing.ResourceGroup{ID: "rg_pu", Name: "rg", Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := env.srv.Routes.SetResourceGroupMcpServer(ctx, "rg_pu", srv.ID); err != nil {
		t.Fatal(err)
	}
	if err := env.srv.Routes.SetResourceGroupProvision(ctx, "rg_pu", routing.ProvisionKindUser, "usr_stranger"); err != nil {
		t.Fatal(err)
	}

	var got struct {
		Data []portal.McpConnectionDTO `json:"data"`
	}
	doGroupReq(t, env.srv, env.stranger, http.MethodGet, list, nil, http.StatusOK, &got)
	if len(got.Data) != 1 || got.Data[0].ServerID != srv.ID || len(got.Data[0].Fields) != 1 || got.Data[0].Fields[0].Set {
		t.Fatalf("connections = %+v", got.Data)
	}
	// The owner is not provisioned: an empty list, not null.
	var none struct {
		Data []portal.McpConnectionDTO `json:"data"`
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, list, nil, http.StatusOK, &none)
	if none.Data == nil || len(none.Data) != 0 {
		t.Fatalf("ungranted = %#v, want an empty list", none.Data)
	}

	// Write: the value never comes back, only the set flag.
	rec := doJSON(t, env.srv, env.stranger, http.MethodPut, list+"/"+srv.ID, `{"values":{"api_key":"sk-never-echo"}}`)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "sk-never-echo") || strings.Contains(rec.Body.String(), "enc:") {
		t.Fatalf("put = %d %s", rec.Code, rec.Body.String())
	}
	var dto portal.McpConnectionDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil || dto.ServerID != srv.ID || !dto.Fields[0].Set {
		t.Fatalf("put dto = %+v, %v", dto, err)
	}
	row, err := env.srv.Routes.McpUserCredentials(ctx, "usr_stranger", srv.ID)
	if err != nil || row.Version != 1 {
		t.Fatalf("stored = %+v, %v", row, err)
	}
	doGroupReq(t, env.srv, env.stranger, http.MethodPut, list+"/"+srv.ID, map[string]any{"values": map[string]any{"api_key": nil}}, http.StatusOK, &dto)
	if !dto.Fields[0].Set {
		t.Fatalf("null did not keep the value: %+v", dto)
	}
	doGroupReq(t, env.srv, env.stranger, http.MethodPut, list+"/"+srv.ID, map[string]any{"values": map[string]any{"api_key": ""}}, http.StatusOK, &dto)
	if dto.Fields[0].Set {
		t.Fatalf("empty string did not clear the value: %+v", dto)
	}

	do := func(cookie *http.Cookie, method, path, body string) (int, string, string) {
		rec := doJSON(t, env.srv, cookie, method, path, body)
		code := ""
		if rec.Code >= 400 {
			code = errorCode(t, rec)
		}
		return rec.Code, code, rec.Body.String()
	}
	if code, ec, _ := do(env.stranger, http.MethodPut, list+"/"+srv.ID, `{"values":{"other":"x"}}`); code != http.StatusBadRequest || ec != "mcp.credentials_invalid" {
		t.Fatalf("undeclared field = %d %q", code, ec)
	}
	if code, ec, _ := do(env.owner, http.MethodPut, list+"/"+srv.ID, `{"values":{"api_key":"x"}}`); code != http.StatusNotFound || ec != "mcp.server_not_found" {
		t.Fatalf("not granted = %d %q", code, ec)
	}
	if code, ec, _ := do(env.stranger, http.MethodPut, list+"/mcp_ghost", `{"values":{}}`); code != http.StatusNotFound || ec != "mcp.server_not_found" {
		t.Fatalf("unknown = %d %q", code, ec)
	}
	if code, _, _ := do(env.stranger, http.MethodGet, list+"/"+srv.ID, ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("GET item = %d, want 405", code)
	}
	if code, _, _ := do(env.stranger, http.MethodPost, list, `{}`); code != http.StatusMethodNotAllowed {
		t.Fatalf("POST list = %d, want 405", code)
	}
	if rec := doJSON(t, env.srv, env.stranger, http.MethodPut, list+"/"+srv.ID+"/x", `{}`); rec.Code != http.StatusNotFound {
		t.Fatalf("sub-path = %d, want 404", rec.Code)
	}
	// A decode error never echoes the body (it may hold a credential).
	if code, _, body := do(env.stranger, http.MethodPut, list+"/"+srv.ID, `{"values":{"api_key":"sk-leak-me",`); code != http.StatusBadRequest || strings.Contains(body, "sk-leak-me") {
		t.Fatalf("bad json = %d %s", code, body)
	}
	// No session: refused before anything is read.
	if rec := doJSON(t, env.srv, &http.Cookie{Name: "none", Value: "x"}, http.MethodGet, list, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no session = %d, want 401", rec.Code)
	}
	setMcpSwitch(t, env.settings, false)
	for _, c := range []struct{ method, path string }{{http.MethodGet, list}, {http.MethodPut, list + "/" + srv.ID}} {
		if code, ec, _ := do(env.stranger, c.method, c.path, `{"values":{}}`); code != http.StatusConflict || ec != "mcp.module_disabled" {
			t.Fatalf("module off %s %s = %d %q", c.method, c.path, code, ec)
		}
	}
}
