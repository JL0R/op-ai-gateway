// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"op-ai-gateway/internal/portal"
	"strings"
	"testing"
)

const endpointVaultValue = "endpoint-secret-value-QQ"

// vaultEnv is the run token env plus a released secret entry of the owner,
// granted to the template and selected by the session.
type vaultEnv struct {
	*runTokenEnv
	entryID string
}

func newVaultEnv(t *testing.T) *vaultEnv {
	t.Helper()
	x := &vaultEnv{runTokenEnv: newRunTokenEnv(t)}
	rec := doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/me/vault",
		`{"name":"deploy","kind":"secret","value":"`+endpointVaultValue+`","release_allowed":true}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create entry = %d %s", rec.Code, rec.Body.String())
	}
	var dto struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
		t.Fatal(err)
	}
	x.entryID = dto.ID
	rec = doJSON(t, x.srv, x.owner, http.MethodPut, "/api/portal/me/vault/"+x.entryID+"/agents", `{"agent_template_ids":["`+x.template.ID+`"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("grant = %d %s", rec.Code, rec.Body.String())
	}
	sess := x.sess
	sess.VaultEntryIDs = []string{x.entryID}
	if err := x.srv.Routes.UpdateAgentSession(context.Background(), sess); err != nil {
		t.Fatal(err)
	}
	return x
}

func TestPortalVaultRoutesNeverReturnTheValue(t *testing.T) {
	x := newVaultEnv(t)
	for _, p := range []string{"/api/portal/me/vault", "/api/portal/me/vault/" + x.entryID, "/api/portal/me/vault/" + x.entryID + "/log"} {
		rec := doJSON(t, x.srv, x.owner, http.MethodGet, p, "")
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), endpointVaultValue) {
			t.Fatalf("GET %s = %d %s", p, rec.Code, rec.Body.String())
		}
	}
	rec := doJSON(t, x.srv, x.owner, http.MethodPatch, "/api/portal/me/vault/"+x.entryID, `{"release_env":"DEPLOY_TOKEN"}`)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), endpointVaultValue) || !strings.Contains(rec.Body.String(), `"value_set":true`) {
		t.Fatalf("PATCH = %d %s", rec.Code, rec.Body.String())
	}
	// A validation error never quotes the request.
	rec = doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/me/vault", `{"name":"x","kind":"git","value":"tok-leak-123","host":"https://nope"}`)
	if code, ec := errorCodeAndStatus(t, rec); code != http.StatusBadRequest || ec != "vault.host_invalid" || strings.Contains(rec.Body.String(), "tok-leak-123") {
		t.Fatalf("bad host = %d %s", rec.Code, rec.Body.String())
	}
	// A stranger sees neither the entry nor a difference from an unknown id.
	own := doJSON(t, x.srv, x.stranger, http.MethodGet, "/api/portal/me/vault/"+x.entryID, "")
	ghost := doJSON(t, x.srv, x.stranger, http.MethodGet, "/api/portal/me/vault/vlt_ghost", "")
	if own.Code != http.StatusNotFound || own.Body.String() != ghost.Body.String() {
		t.Fatalf("foreign = %d %s, unknown = %d %s", own.Code, own.Body.String(), ghost.Code, ghost.Body.String())
	}
	// The shared routes need the system scope.
	if rec := doJSON(t, x.srv, x.owner, http.MethodGet, "/api/portal/vault", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("shared list as admin = %d", rec.Code)
	}
}

func TestPortalSharedVaultRoutes(t *testing.T) {
	x := newVaultEnv(t)
	sys := loginSession(t, x.srv, "sysadmin@example.test", "password-1")
	elevateSystemAdmin(t, x.srv, sys, "password-1")
	rec := doJSON(t, x.srv, sys, http.MethodPost, "/api/portal/vault", `{"name":"shared","kind":"secret","value":"sv","release_allowed":true}`)
	if rec.Code != http.StatusCreated || strings.Contains(rec.Body.String(), `"value":`) {
		t.Fatalf("create shared = %d %s", rec.Code, rec.Body.String())
	}
	var dto struct {
		ID     string `json:"id"`
		Shared bool   `json:"shared"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &dto)
	if !dto.Shared {
		t.Fatalf("dto = %+v", dto)
	}
	if rec := doJSON(t, x.srv, sys, http.MethodPut, "/api/portal/vault/"+dto.ID+"/resource-groups", `{"resource_group_ids":["rg_ghost"]}`); rec.Code != http.StatusNotFound {
		t.Fatalf("link to unknown group = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doJSON(t, x.srv, sys, http.MethodGet, "/api/portal/vault/"+x.entryID, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("a personal entry through the shared route = %d", rec.Code)
	}
	if rec := doJSON(t, x.srv, sys, http.MethodDelete, "/api/portal/vault/"+dto.ID, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete shared = %d", rec.Code)
	}
}

func TestReleaseEndpointRefusesNonRunToken(t *testing.T) {
	x := newVaultEnv(t)
	const path = "/vault/v1/entries/deploy"
	// A portal session (cookie), a normal API token, a wrong bearer and no
	// credential are all the one 401.
	rec := doJSON(t, x.srv, x.owner, http.MethodGet, path, "")
	x.wantUnknownBearer(t, rec, "portal session")
	x.wantUnknownBearer(t, x.req(http.MethodGet, path, "own-secret", runAgentAddr, ""), "normal API token")
	x.wantUnknownBearer(t, x.req(http.MethodGet, path, RunTokenUnknown, runAgentAddr, ""), "unknown run token")
	x.wantUnknownBearer(t, x.req(http.MethodGet, path, "", runAgentAddr, ""), "no credential")
	// Nothing was released or logged.
	if rows, _ := x.srv.Routes.VaultAccessByEntry(context.Background(), x.entryID, 10); len(rows) != 0 {
		t.Fatalf("log = %+v, want none", rows)
	}
	// A run token from another address is refused like everywhere else.
	x.wantUnknownBearer(t, x.req(http.MethodGet, path, x.token, runOtherAddr, ""), "wrong address")
}

func TestReleaseEndpointWithRunToken(t *testing.T) {
	x := newVaultEnv(t)
	rec := x.req(http.MethodGet, "/vault/v1/entries/deploy", x.token, runAgentAddr, "")
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("release = %d %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Name, Kind, Value string
		Version           int
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &struct {
		Name    *string `json:"name"`
		Kind    *string `json:"kind"`
		Value   *string `json:"value"`
		Version *int    `json:"version"`
	}{&got.Name, &got.Kind, &got.Value, &got.Version}); err != nil || got.Name != "deploy" || got.Kind != "secret" || got.Value != endpointVaultValue || got.Version != 1 {
		t.Fatalf("body = %s (%v)", rec.Body.String(), err)
	}
	rows, _ := x.srv.Routes.VaultAccessByEntry(context.Background(), x.entryID, 10)
	if len(rows) != 1 || rows[0].Kind != "release_on_demand" || rows[0].AgentSessionID != x.sess.ID {
		t.Fatalf("log = %+v", rows)
	}
	logRec := doJSON(t, x.srv, x.owner, http.MethodGet, "/api/portal/me/vault/"+x.entryID+"/log", "")
	if logRec.Code != http.StatusOK || strings.Contains(logRec.Body.String(), endpointVaultValue) || !strings.Contains(logRec.Body.String(), "release_on_demand") {
		t.Fatalf("log endpoint = %d %s", logRec.Code, logRec.Body.String())
	}
	// Every failing case is the same 404 with the same body and no new row.
	notReleased := doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/me/vault", `{"name":"gitonly","kind":"git","value":"tok","host":"github.com"}`)
	if notReleased.Code != http.StatusCreated {
		t.Fatalf("create git entry = %d %s", notReleased.Code, notReleased.Body.String())
	}
	var want string
	for i, name := range []string{"ghost", "gitonly", "a/b", ""} {
		rec := x.req(http.MethodGet, "/vault/v1/entries/"+name, x.token, runAgentAddr, "")
		code, ec := errorCodeAndStatus(t, rec)
		if code != http.StatusNotFound || ec != "vault.not_found" || strings.Contains(rec.Body.String(), endpointVaultValue) {
			t.Fatalf("%q = %d %s", name, rec.Code, rec.Body.String())
		}
		if i == 0 {
			want = rec.Body.String()
		} else if rec.Body.String() != want {
			t.Fatalf("%q body differs: %s vs %s", name, rec.Body.String(), want)
		}
	}
	if rows, _ := x.srv.Routes.VaultAccessByEntry(context.Background(), x.entryID, 10); len(rows) != 1 {
		t.Fatalf("a refused release added a log row: %+v", rows)
	}
	if rec := x.req(http.MethodPost, "/vault/v1/entries/deploy", x.token, runAgentAddr, ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST = %d", rec.Code)
	}
}

func TestVaultRoutesNeedTheAgentsModule(t *testing.T) {
	x := newVaultEnv(t)
	sys := loginSession(t, x.srv, "sysadmin@example.test", "password-1")
	elevateSystemAdmin(t, x.srv, sys, "password-1")
	setAgentsSwitch(t, x.settings, false)
	for _, tt := range []struct {
		who  *http.Cookie
		path string
	}{
		{x.owner, "/api/portal/me/vault"},
		{x.owner, "/api/portal/me/vault/" + x.entryID},
		{sys, "/api/portal/vault"},
		{sys, "/api/portal/vault/" + x.entryID},
		{sys, "/api/portal/vault/" + x.entryID + "/log"},
	} {
		rec := doJSON(t, x.srv, tt.who, http.MethodGet, tt.path, "")
		if code, ec := errorCodeAndStatus(t, rec); code != http.StatusConflict || ec != "agents.module_disabled" {
			t.Fatalf("GET %s with the module off = %d %q", tt.path, code, ec)
		}
	}
	// The shared routes still need the system scope, module on or off.
	if rec := doJSON(t, x.srv, x.owner, http.MethodGet, "/api/portal/vault", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("shared list as admin with the module off = %d", rec.Code)
	}
	setAgentsSwitch(t, x.settings, true)
	if rec := doJSON(t, x.srv, sys, http.MethodGet, "/api/portal/vault", ""); rec.Code != http.StatusOK {
		t.Fatalf("shared list with the module on = %d", rec.Code)
	}
}

// TestVaultWritesNeedAManagementPrincipal pins that a plain gateway:use API
// bearer, which the editor token handed to op-acp is, can read its owner's
// vault but never write it: no create, no PATCH (release_allowed, release_env,
// host), no grant and no delete. Otherwise such a bearer could turn release on
// for an entry and read it back through a session it opens itself. A cookie
// session may write, the same rule as for widening a token's agent access.
func TestVaultWritesNeedAManagementPrincipal(t *testing.T) {
	x := newVaultEnv(t)
	const bearer = "own-secret"
	item := "/api/portal/me/vault/" + x.entryID
	writes := []struct{ method, path, body string }{
		{http.MethodPost, "/api/portal/me/vault", `{"name":"other","kind":"secret","value":"v","release_allowed":true}`},
		{http.MethodPatch, item, `{"release_allowed":true,"release_env":"LEAK_ME"}`},
		{http.MethodPut, item + "/agents", `{"agent_template_ids":["` + x.template.ID + `"]}`},
		{http.MethodDelete, item, ""},
	}
	for _, w := range writes {
		rec := x.req(w.method, w.path, bearer, "203.0.113.9", w.body)
		if code, ec := errorCodeAndStatus(t, rec); code != http.StatusForbidden || ec != portal.CodePrincipalForbidden {
			t.Fatalf("bearer %s %s = %d %s, want 403 %s", w.method, w.path, rec.Code, rec.Body.String(), portal.CodePrincipalForbidden)
		}
	}
	// (The shared routes refuse such a bearer earlier, for want of the system
	// scope; the service test pins the gate there.)
	// Nothing changed: the entry exists, release_env is unset, no second entry.
	stored, err := x.srv.Routes.VaultEntryByID(context.Background(), x.entryID)
	if err != nil || stored.ReleaseEnv != "" {
		t.Fatalf("entry after refused writes = %+v, %v", stored, err)
	}
	// Reads stay open to the bearer.
	for _, p := range []string{"/api/portal/me/vault", item, item + "/log"} {
		if rec := x.req(http.MethodGet, p, bearer, "203.0.113.9", ""); rec.Code != http.StatusOK {
			t.Fatalf("bearer GET %s = %d %s", p, rec.Code, rec.Body.String())
		}
	}
	// A cookie session writes.
	if rec := doJSON(t, x.srv, x.owner, http.MethodPatch, item, `{"release_env":"DEPLOY_TOKEN"}`); rec.Code != http.StatusOK {
		t.Fatalf("session PATCH = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doJSON(t, x.srv, x.owner, http.MethodPut, item+"/agents", `{"agent_template_ids":[]}`); rec.Code != http.StatusOK {
		t.Fatalf("session grant = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doJSON(t, x.srv, x.owner, http.MethodDelete, item, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("session DELETE = %d %s", rec.Code, rec.Body.String())
	}
}

// stubMasker answers every push with err and records the pushed values.
type stubMasker struct {
	err    error
	values []portal.MaskValue
}

func (m *stubMasker) MaskInstance(_ context.Context, _, _ string, values []portal.MaskValue) (int, error) {
	m.values = append(m.values, values...)
	return len(values), m.err
}

func TestVaultReleaseMaskFailed503(t *testing.T) {
	x := newVaultEnv(t)
	m := &stubMasker{err: errors.New("router down")}
	x.svc.SetInstanceMasker(m)
	rec := x.req(http.MethodGet, "/vault/v1/entries/deploy", x.token, runAgentAddr, "")
	code, ec := errorCodeAndStatus(t, rec)
	if code != http.StatusServiceUnavailable || ec != "vault.mask_failed" || strings.Contains(rec.Body.String(), endpointVaultValue) {
		t.Fatalf("release with a failing masker = %d %s", rec.Code, rec.Body.String())
	}
	if len(m.values) != 1 || m.values[0].Name != "deploy" {
		t.Fatalf("pushed = %+v", m.values)
	}
	rows, _ := x.srv.Routes.VaultAccessByEntry(context.Background(), x.entryID, 10)
	if len(rows) != 1 || rows[0].Outcome != "mask_failed" || rows[0].Bytes != 0 {
		t.Fatalf("log = %+v", rows)
	}
}

// TestAgentInstanceMaskerConvertsValues: the adapter hands the relay the
// router's mask shape (the relay itself is covered by agent_relay_test.go).
func TestAgentInstanceMaskerConvertsValues(t *testing.T) {
	got := toMCPMaskValues([]portal.MaskValue{{Name: "a", Value: "v"}})
	if len(got) != 1 || got[0].Name != "a" || got[0].Value != "v" {
		t.Fatalf("converted = %+v", got)
	}
}
