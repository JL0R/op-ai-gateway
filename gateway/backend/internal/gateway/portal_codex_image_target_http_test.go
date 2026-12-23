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
	"testing"
	"time"
)

// seedCodexImageTargetMapping adds an image-capable sd-server mapping (id
// map_<serverID>) under serverID. withImage false stores a no verdict instead.
func seedCodexImageTargetMapping(t *testing.T, rs routing.Store, serverID string, withImage bool) string {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	appID, mapID := "app_"+serverID, "map_"+serverID
	if err := rs.CreateApplication(ctx, routing.Application{ID: appID, ServerID: serverID, Type: routing.ProviderStableDiffusionCpp, Port: 8200, Scheme: "http", APIFlavors: []string{routing.APIFlavorOpenAI, routing.APIFlavorOpenAIImages}, Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := rs.CreateMapping(ctx, routing.ModelMapping{ID: mapID, ApplicationID: appID, GatewayModelName: "local-img", AppModelName: "local-img", Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	verdict := routing.CapabilityYes
	if !withImage {
		verdict = routing.CapabilityNo
	}
	if err := rs.UpsertMappingCapabilities(ctx, mapID, []routing.CapabilityRow{{Capability: routing.CapabilityImage, Verdict: verdict, Source: routing.CapabilitySourceManual, CheckedAt: now}}); err != nil {
		t.Fatal(err)
	}
	return mapID
}

// TestTokenCodexImageTargetHTTP pins the wire shape of the per-token Codex image
// target on the user-token create ladder and the PATCH mapper: an unknown value
// is 400 token.codex_image_target_invalid, a mapping that is not an image
// mapping the owner reaches is 400 token.codex_image_mapping_invalid, a good
// mapping and off round-trip with codex_image_target_active true, and a mapping
// deleted afterwards keeps its value with the flag false.
func TestTokenCodexImageTargetHTTP(t *testing.T) {
	env := newRolesEndpointEnv(t)
	good := seedCodexImageTargetMapping(t, env.srv.Routes, env.aiServer, true)
	notImage := seedCodexImageTargetMapping(t, env.srv.Routes, env.dualServer, false)

	post := func(target string) *httptest.ResponseRecorder {
		return doJSON(t, env.srv, env.owner, http.MethodPost, "/api/portal/tokens", `{"name":"n-`+target+`","scopes":["gateway:use"],"codex_image_target":"`+target+`"}`)
	}
	for target, want := range map[string]string{
		"sideways":            "token.codex_image_target_invalid",
		"mapping:map_nowhere": "token.codex_image_mapping_invalid",
		"mapping:" + notImage: "token.codex_image_mapping_invalid",
	} {
		if rec := post(target); rec.Code != http.StatusBadRequest || errorCode(t, rec) != want {
			t.Fatalf("create %q = %d %s, want 400 %s", target, rec.Code, rec.Body.String(), want)
		}
	}
	var created portal.CreateTokenResponse
	doGroupReq(t, env.srv, env.owner, http.MethodPost, "/api/portal/tokens", map[string]any{"name": "cit-ok", "scopes": []string{"gateway:use"}, "codex_image_target": "mapping:" + good}, http.StatusCreated, &created)
	if created.Token.CodexImageTarget != "mapping:"+good || !created.Token.CodexImageTargetActive {
		t.Fatalf("created = %+v", created.Token)
	}
	patch := "/api/portal/tokens/" + created.Token.ID
	for target, want := range map[string]string{"sideways": "token.codex_image_target_invalid", "mapping:" + notImage: "token.codex_image_mapping_invalid"} {
		if rec := doJSON(t, env.srv, env.owner, http.MethodPatch, patch, `{"codex_image_target":"`+target+`"}`); rec.Code != http.StatusBadRequest || errorCode(t, rec) != want {
			t.Fatalf("patch %q = %d %s, want 400 %s", target, rec.Code, rec.Body.String(), want)
		}
	}
	var off portal.TokenDTO
	doGroupReq(t, env.srv, env.owner, http.MethodPatch, patch, map[string]any{"codex_image_target": "off"}, http.StatusOK, &off)
	if off.CodexImageTarget != "off" || !off.CodexImageTargetActive {
		t.Fatalf("off = %+v", off)
	}
	doGroupReq(t, env.srv, env.owner, http.MethodPatch, patch, map[string]any{"codex_image_target": "mapping:" + good}, http.StatusOK, nil)
	if err := env.srv.Routes.DeleteMapping(context.Background(), good); err != nil {
		t.Fatal(err)
	}
	var list portal.TokenListResponse
	doGroupReq(t, env.srv, env.owner, http.MethodGet, "/api/portal/tokens", nil, http.StatusOK, &list)
	found := false
	for _, d := range list.Data {
		if d.ID == created.Token.ID {
			found = true
			if d.CodexImageTarget != "mapping:"+good || d.CodexImageTargetActive {
				t.Fatalf("lapsed dto = %q active=%v", d.CodexImageTarget, d.CodexImageTargetActive)
			}
		}
	}
	if !found {
		t.Fatal("token not listed")
	}
}

// The service-token endpoints carry the same setting and the same two codes.
func TestServiceTokenCodexImageTargetHTTP(t *testing.T) {
	s := newServicesTestFixture(t)
	id := createServiceWithDelegates(t, s)
	now := time.Now().UTC()
	if err := s.Routes.CreateAIServer(context.Background(), routing.AIServer{ID: "srv_cit", Name: "cit", Domain: "cit.test", Status: routing.ServerStatusActive, HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	good := seedCodexImageTargetMapping(t, s.Routes, "srv_cit", true)
	base := "/api/portal/services/" + id + "/tokens"
	for body, want := range map[string]string{
		`{"name":"a","codex_image_target":"sideways"}`:            "token.codex_image_target_invalid",
		`{"name":"b","codex_image_target":"mapping:map_nowhere"}`: "token.codex_image_mapping_invalid",
	} {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, svcAuthedRequest(http.MethodPost, base, body, svcAdminSecret))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("POST %s = %d %s, want 400", body, rec.Code, rec.Body.String())
		}
		assertErrorCode(t, rec, want)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, svcAuthedRequest(http.MethodPost, base, `{"name":"ok","codex_image_target":"mapping:`+good+`"}`, svcAdminSecret))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	var created portal.CreateServiceTokenResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Token.CodexImageTarget != "mapping:"+good || !created.Token.CodexImageTargetActive {
		t.Fatalf("created = %+v", created.Token)
	}
	patch := base + "/" + created.Token.ID
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, svcAuthedRequest(http.MethodPatch, patch, `{"codex_image_target":"sideways"}`, svcAdminSecret))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("patch bogus = %d %s", rec.Code, rec.Body.String())
	}
	assertErrorCode(t, rec, "token.codex_image_target_invalid")
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, svcAuthedRequest(http.MethodPatch, patch, `{"codex_image_target":"off"}`, svcAdminSecret))
	if rec.Code != http.StatusOK {
		t.Fatalf("patch off = %d %s", rec.Code, rec.Body.String())
	}
	var upd portal.ServiceTokenDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &upd); err != nil || upd.CodexImageTarget != "off" {
		t.Fatalf("patched = %+v, %v", upd, err)
	}
}
