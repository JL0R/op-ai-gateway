// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/portal"
	"testing"
)

// TestTokenCodexSearchModeHTTP pins the wire shape of the per-token Codex web
// search mode on the user-token create ladder and the PATCH mapper: an unknown
// value is 400 token.codex_search_mode_invalid, a good one round-trips, and an
// omitted key keeps the stored value.
func TestTokenCodexSearchModeHTTP(t *testing.T) {
	env := newRolesEndpointEnv(t)
	rec := doJSON(t, env.srv, env.owner, http.MethodPost, "/api/portal/tokens", `{"name":"n-bad","scopes":["gateway:use"],"codex_search_mode":"sideways"}`)
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "token.codex_search_mode_invalid" {
		t.Fatalf("create bad = %d %s", rec.Code, rec.Body.String())
	}
	var created portal.CreateTokenResponse
	doGroupReq(t, env.srv, env.owner, http.MethodPost, "/api/portal/tokens", map[string]any{"name": "csm-ok", "scopes": []string{"gateway:use"}, "codex_search_mode": "gateway"}, http.StatusCreated, &created)
	if created.Token.CodexSearchMode != "gateway" {
		t.Fatalf("created = %+v", created.Token)
	}
	patch := "/api/portal/tokens/" + created.Token.ID
	if rec := doJSON(t, env.srv, env.owner, http.MethodPatch, patch, `{"codex_search_mode":"sideways"}`); rec.Code != http.StatusBadRequest || errorCode(t, rec) != "token.codex_search_mode_invalid" {
		t.Fatalf("patch bad = %d %s", rec.Code, rec.Body.String())
	}
	var kept portal.TokenDTO
	doGroupReq(t, env.srv, env.owner, http.MethodPatch, patch, map[string]any{"name": "csm-renamed"}, http.StatusOK, &kept)
	if kept.CodexSearchMode != "gateway" {
		t.Fatalf("omitted key changed the mode: %+v", kept)
	}
	var off portal.TokenDTO
	doGroupReq(t, env.srv, env.owner, http.MethodPatch, patch, map[string]any{"codex_search_mode": "off"}, http.StatusOK, &off)
	if off.CodexSearchMode != "off" {
		t.Fatalf("off = %+v", off)
	}
}

// The service-token endpoints carry the same setting and code.
func TestServiceTokenCodexSearchModeHTTP(t *testing.T) {
	s := newServicesTestFixture(t)
	id := createServiceWithDelegates(t, s)
	base := "/api/portal/services/" + id + "/tokens"
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, svcAuthedRequest(http.MethodPost, base, `{"name":"a","codex_search_mode":"sideways"}`, svcAdminSecret))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST bad = %d %s", rec.Code, rec.Body.String())
	}
	assertErrorCode(t, rec, "token.codex_search_mode_invalid")
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, svcAuthedRequest(http.MethodPost, base, `{"name":"ok","codex_search_mode":"vendor"}`, svcAdminSecret))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	var created portal.CreateServiceTokenResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.Token.CodexSearchMode != "vendor" {
		t.Fatalf("created = %+v, %v", created.Token, err)
	}
	patch := base + "/" + created.Token.ID
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, svcAuthedRequest(http.MethodPatch, patch, `{"codex_search_mode":"sideways"}`, svcAdminSecret))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("patch bad = %d %s", rec.Code, rec.Body.String())
	}
	assertErrorCode(t, rec, "token.codex_search_mode_invalid")
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, svcAuthedRequest(http.MethodPatch, patch, `{"codex_search_mode":"off"}`, svcAdminSecret))
	var upd portal.ServiceTokenDTO
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &upd) != nil || upd.CodexSearchMode != "off" {
		t.Fatalf("patch off = %d %s", rec.Code, rec.Body.String())
	}
}
