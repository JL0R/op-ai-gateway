// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestConsentFlowHTTP(t *testing.T) {
	e := newOAuthGWEnv(t, oauthGWBase)
	cookie := e.login(t, "u1@example.test", "pw-1")
	id := e.requestID(t, oauthGWBase+"/mcp/ws")

	if rec := e.serve(t, http.MethodGet, "/api/portal/oauth/requests/"+id, "", nil, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no session = %d", rec.Code)
	}
	// An API token is not a portal session.
	if rec := e.serve(t, http.MethodGet, "/api/portal/oauth/requests/"+id, "", map[string]string{"Authorization": "Bearer tok_p-secret"}, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("API token = %d %s", rec.Code, rec.Body.String())
	}
	rec := e.serve(t, http.MethodGet, "/api/portal/oauth/requests/"+id, "", nil, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("consent request = %d %s", rec.Code, rec.Body.String())
	}
	var dto struct {
		ClientName   string `json:"client_name"`
		RedirectHost string `json:"redirect_host"`
		Resource     string `json:"resource"`
		ServerSlug   string `json:"server_slug"`
		ParentTokens []struct {
			ID string `json:"id"`
		} `json:"parent_tokens"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &dto)
	if dto.ClientName != "Cli" || dto.RedirectHost != "127.0.0.1" || dto.Resource != oauthGWBase+"/mcp/ws" || dto.ServerSlug != "ws" || len(dto.ParentTokens) != 1 || dto.ParentTokens[0].ID != "tok_p" {
		t.Fatalf("dto = %+v (%s)", dto, rec.Body.String())
	}
	if rec := e.serve(t, http.MethodGet, "/api/portal/oauth/requests/unknown", "", nil, cookie); rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "oauth.request_not_found") {
		t.Fatalf("unknown request = %d %s", rec.Code, rec.Body.String())
	}

	// The decision needs the CSRF header.
	noCSRF := e.serve(t, http.MethodPost, "/api/portal/oauth/requests/"+id+"/decision", `{"allow":true,"parent_token_id":"tok_p"}`, map[string]string{"Content-Type": "application/json"}, cookie)
	if noCSRF.Code != http.StatusForbidden {
		t.Fatalf("decision without CSRF = %d %s", noCSRF.Code, noCSRF.Body.String())
	}
	if rec := e.decide(t, cookie, id, `{"allow":true,"parent_token_id":"tok_q"}`); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "oauth.parent_token_invalid") {
		t.Fatalf("foreign parent = %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.decide(t, cookie, id, `{"allow":`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad JSON = %d", rec.Code)
	}
	rec = e.decide(t, cookie, id, `{"allow":true,"parent_token_id":"tok_p"}`)
	var d struct {
		RedirectURL string `json:"redirect_url"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &d)
	u, _ := url.Parse(d.RedirectURL)
	if rec.Code != http.StatusOK || !strings.HasPrefix(d.RedirectURL, oauthGWRedirect+"?") || u.Query().Get("code") == "" || u.Query().Get("state") != "st-1" || u.Query().Get("iss") != oauthGWBase {
		t.Fatalf("allow = %d %s", rec.Code, rec.Body.String())
	}

	id = e.requestID(t, oauthGWBase+"/mcp")
	rec = e.decide(t, cookie, id, `{"allow":false}`)
	_ = json.Unmarshal(rec.Body.Bytes(), &d)
	u, _ = url.Parse(d.RedirectURL)
	if rec.Code != http.StatusOK || u.Query().Get("error") != "access_denied" || u.Query().Get("state") != "st-1" || u.Query().Get("iss") != oauthGWBase {
		t.Fatalf("deny = %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.serve(t, http.MethodGet, "/api/portal/oauth/requests/"+id+"/decision", "", nil, cookie); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET decision = %d", rec.Code)
	}
}

func TestOAuthGrantEndpoints(t *testing.T) {
	e := newOAuthGWEnv(t, oauthGWBase)
	tr := e.connect(t, oauthGWBase+"/mcp")
	owner := e.login(t, "u1@example.test", "pw-1")
	other := e.login(t, "u2@example.test", "pw-2")

	var list struct {
		Data []struct {
			ID              string `json:"id"`
			ClientName      string `json:"client_name"`
			ParentTokenName string `json:"parent_token_name"`
		} `json:"data"`
	}
	rec := e.serve(t, http.MethodGet, "/api/portal/me/oauth-grants", "", nil, owner)
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if rec.Code != http.StatusOK || len(list.Data) != 1 || list.Data[0].ClientName != "Cli" || list.Data[0].ParentTokenName != "Parent" {
		t.Fatalf("my grants = %d %s", rec.Code, rec.Body.String())
	}
	grantID := list.Data[0].ID
	rec = e.serve(t, http.MethodGet, "/api/portal/tokens/tok_p/oauth-grants", "", nil, owner)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), grantID) {
		t.Fatalf("token grants = %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.serve(t, http.MethodGet, "/api/portal/tokens/tok_p/oauth-grants", "", nil, other); rec.Code != http.StatusNotFound {
		t.Fatalf("foreign token grants = %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.serve(t, http.MethodGet, "/api/portal/me/oauth-grants", "", nil, other); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), grantID) {
		t.Fatalf("other user's list = %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.serve(t, http.MethodDelete, "/api/portal/me/oauth-grants/"+grantID, "", map[string]string{csrfHeaderName: "1"}, other); rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "oauth.grant_not_found") {
		t.Fatalf("foreign delete = %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.serve(t, http.MethodDelete, "/api/portal/me/oauth-grants/"+grantID, "", nil, owner); rec.Code != http.StatusForbidden {
		t.Fatalf("delete without CSRF = %d", rec.Code)
	}
	if got := e.mcpStatus(t, "/mcp", tr.AccessToken); got != http.StatusOK {
		t.Fatalf("before disconnect = %d", got)
	}
	if rec := e.serve(t, http.MethodDelete, "/api/portal/me/oauth-grants/"+grantID, "", map[string]string{csrfHeaderName: "1"}, owner); rec.Code != http.StatusNoContent {
		t.Fatalf("disconnect = %d %s", rec.Code, rec.Body.String())
	}
	if got := e.mcpStatus(t, "/mcp", tr.AccessToken); got != http.StatusUnauthorized {
		t.Fatalf("after disconnect = %d", got)
	}
}

func TestAdminUsersOAuthGrantCount(t *testing.T) {
	e := newOAuthGWEnv(t, oauthGWBase)
	e.connect(t, oauthGWBase+"/mcp")
	seedLoginUser(t, e.dir, "usr_sys", "sys@example.test", "pw-sys", "system_admin")
	admin := e.login(t, "sys@example.test", "pw-sys")
	if rec := e.serve(t, http.MethodPost, "/api/portal/system-admin-mode", `{"password":"pw-sys"}`, map[string]string{csrfHeaderName: "1", "Content-Type": "application/json"}, admin); rec.Code != http.StatusOK {
		t.Fatalf("elevate = %d %s", rec.Code, rec.Body.String())
	}
	rec := e.serve(t, http.MethodGet, "/api/admin/users", "", nil, admin)
	var out struct {
		Data []struct {
			ID              string `json:"id"`
			OAuthGrantCount int    `json:"oauth_grant_count"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	counts := map[string]int{}
	for _, u := range out.Data {
		counts[u.ID] = u.OAuthGrantCount
	}
	if rec.Code != http.StatusOK || counts["usr_1"] != 1 || counts["usr_2"] != 0 || !strings.Contains(rec.Body.String(), `"oauth_grant_count":0`) {
		t.Fatalf("admin users = %d %s", rec.Code, rec.Body.String())
	}
}
