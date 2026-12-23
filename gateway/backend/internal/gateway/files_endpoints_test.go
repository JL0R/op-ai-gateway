// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/areas"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/store"
	"strings"
	"testing"
	"time"
)

// filesEnv is the roles environment with the files module on and the stores the
// file-area endpoints read: owner is an admin, stranger a plain user.
type filesEnv struct {
	rolesEndpointEnv
	settings portal.SystemSettingsStore
	areas    *store.MemoryFileAreaStore
	chats    *store.MemoryChatStore
	groups   *store.MemoryChatGroupStore
}

func newFilesEnv(t *testing.T, filesOn bool) filesEnv {
	t.Helper()
	settings := portal.NewMemorySystemSettings()
	areas := store.NewMemoryFileAreaStore()
	chats := store.NewMemoryChatStore(1 << 20)
	groups := store.NewMemoryChatGroupStore(chats)
	cipher, err := capture.New(testCaptureKey)
	if err != nil {
		t.Fatalf("capture.New: %v", err)
	}
	srv, dir := newAuthTestServerWithDeps(t, nil, func(d *portal.ServiceDeps) {
		d.SystemSettings = settings
		d.FileAreas, d.Chats, d.ChatGroups, d.Cipher = areas, chats, groups, cipher
	})
	val := "false"
	if filesOn {
		val = "true"
	}
	if err := settings.SetSystemSetting(context.Background(), "files_enabled", val, time.Time{}); err != nil {
		t.Fatal(err)
	}
	return filesEnv{rolesEndpointEnv: newRolesEndpointEnvOn(t, srv, dir), settings: settings, areas: areas, chats: chats, groups: groups}
}

func (e filesEnv) chat(t *testing.T, id, owner string) {
	t.Helper()
	now := time.Now().UTC()
	if err := e.chats.CreateChat(context.Background(), store.Chat{ID: id, UserID: owner, Title: "t " + id, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
}

func (e filesEnv) area(t *testing.T, id, owner, scope, ref string, quota int64) {
	t.Helper()
	now := time.Now().UTC()
	err := e.areas.CreateFileArea(context.Background(), store.FileArea{
		ID: id, Name: "User files", OwnerKind: portal.AreaOwnerUser, OwnerID: owner, Scope: scope, ScopeRef: ref,
		StorageServerID: e.storageServer, Mode: "shared", QuotaBytes: quota, UsedBytes: 7, DEKSealed: "sealed",
		KeyVersion: capture.KeyVersion, CreatedAt: now, UpdatedAt: now,
	}, store.FileAreaSecret{AreaID: id, Principal: "gateway", Access: "admin", SecretSealed: "sealed", SecretSHA256: "x", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
}

func (e filesEnv) errCode(t *testing.T, cookie *http.Cookie, method, path string, body any, wantStatus int) string {
	t.Helper()
	var out struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	doGroupReq(t, e.srv, cookie, method, path, body, wantStatus, &out)
	return out.Error.Code
}

func TestChatGroupEndpointsCRUD(t *testing.T) {
	env := newFilesEnv(t, true)
	env.chat(t, "chat_1", "usr_stranger")
	env.chat(t, "chat_2", "usr_stranger")
	var g portal.ChatGroupDTO
	doGroupReq(t, env.srv, env.stranger, http.MethodPost, "/api/portal/chat-groups", map[string]string{"name": " Docs "}, http.StatusCreated, &g)
	if g.Name != "Docs" || !strings.HasPrefix(g.ID, "cgr_") || len(g.ChatIDs) != 0 {
		t.Fatalf("created = %+v", g)
	}
	if code := env.errCode(t, env.stranger, http.MethodPost, "/api/portal/chat-groups", map[string]string{"name": "Docs"}, http.StatusConflict); code != "chat_groups.name_taken" {
		t.Fatalf("duplicate code = %q", code)
	}
	if code := env.errCode(t, env.stranger, http.MethodPost, "/api/portal/chat-groups", map[string]string{"name": " "}, http.StatusBadRequest); code != "chat_groups.name_invalid" {
		t.Fatalf("invalid code = %q", code)
	}
	var renamed portal.ChatGroupDTO
	doGroupReq(t, env.srv, env.stranger, http.MethodPatch, "/api/portal/chat-groups/"+g.ID, map[string]string{"name": "Papers"}, http.StatusOK, &renamed)
	if renamed.Name != "Papers" || renamed.ID != g.ID {
		t.Fatalf("renamed = %+v", renamed)
	}
	doGroupReq(t, env.srv, env.stranger, http.MethodPut, "/api/portal/chat-groups/"+g.ID+"/chats",
		map[string][]string{"chat_ids": {"chat_1", "chat_2"}}, http.StatusNoContent, nil)
	if code := env.errCode(t, env.stranger, http.MethodPut, "/api/portal/chat-groups/"+g.ID+"/chats",
		map[string][]string{"chat_ids": {"chat_missing"}}, http.StatusNotFound); code != "chat_groups.chat_not_found" {
		t.Fatalf("unknown chat code = %q", code)
	}
	var list struct {
		Data []portal.ChatGroupDTO `json:"data"`
	}
	doGroupReq(t, env.srv, env.stranger, http.MethodGet, "/api/portal/chat-groups", nil, http.StatusOK, &list)
	if len(list.Data) != 1 || list.Data[0].Name != "Papers" || len(list.Data[0].ChatIDs) != 2 {
		t.Fatalf("list = %+v", list)
	}
	env.area(t, "far_"+strings.Repeat("a", 32), "usr_stranger", portal.AreaScopeAll, "", 100)
	var areas struct {
		Data []portal.MyAreaDTO `json:"data"`
	}
	doGroupReq(t, env.srv, env.stranger, http.MethodGet, "/api/portal/files/areas", nil, http.StatusOK, &areas)
	if len(areas.Data) != 1 || areas.Data[0].Root != "/me" || areas.Data[0].QuotaBytes != 100 {
		t.Fatalf("areas = %+v", areas)
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, "/api/portal/files/areas", nil, http.StatusOK, &areas)
	if len(areas.Data) != 0 {
		t.Fatalf("another user's areas leaked: %+v", areas)
	}
	doGroupReq(t, env.srv, env.stranger, http.MethodDelete, "/api/portal/chat-groups/"+g.ID, nil, http.StatusNoContent, nil)
	if code := env.errCode(t, env.stranger, http.MethodDelete, "/api/portal/chat-groups/"+g.ID, nil, http.StatusNotFound); code != "chat_groups.not_found" {
		t.Fatalf("second delete code = %q", code)
	}
}

func TestChatGroupForeignIs404(t *testing.T) {
	env := newFilesEnv(t, true)
	var g portal.ChatGroupDTO
	doGroupReq(t, env.srv, env.stranger, http.MethodPost, "/api/portal/chat-groups", map[string]string{"name": "Mine"}, http.StatusCreated, &g)
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPatch, "/api/portal/chat-groups/" + g.ID, map[string]string{"name": "Taken"}},
		{http.MethodDelete, "/api/portal/chat-groups/" + g.ID, nil},
		{http.MethodPut, "/api/portal/chat-groups/" + g.ID + "/chats", map[string][]string{"chat_ids": {}}},
		{http.MethodPatch, "/api/portal/chat-groups/cgr_unknown", map[string]string{"name": "x"}},
		{http.MethodDelete, "/api/portal/chat-groups/cgr_unknown", nil},
		{http.MethodPut, "/api/portal/chat-groups/cgr_unknown/chats", map[string][]string{"chat_ids": {}}},
	} {
		if code := env.errCode(t, env.owner, c.method, c.path, c.body, http.StatusNotFound); code != "chat_groups.not_found" {
			t.Errorf("%s %s code = %q, want chat_groups.not_found", c.method, c.path, code)
		}
	}
	var list struct {
		Data []portal.ChatGroupDTO `json:"data"`
	}
	doGroupReq(t, env.srv, env.stranger, http.MethodGet, "/api/portal/chat-groups", nil, http.StatusOK, &list)
	if len(list.Data) != 1 || list.Data[0].Name != "Mine" {
		t.Fatalf("the owner's group changed: %+v", list)
	}
}

func TestFilesEndpointsNeedModule(t *testing.T) {
	env := newFilesEnv(t, false)
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/api/portal/files/areas"},
		{http.MethodGet, "/api/portal/chat-groups"},
		{http.MethodPost, "/api/portal/chat-groups"},
		{http.MethodPatch, "/api/portal/chat-groups/cgr_x"},
		{http.MethodDelete, "/api/portal/chat-groups/cgr_x"},
		{http.MethodPut, "/api/portal/chat-groups/cgr_x/chats"},
	} {
		if code := env.errCode(t, env.stranger, c.method, c.path, nil, http.StatusConflict); code != "files.module_disabled" {
			t.Errorf("%s %s code = %q, want files.module_disabled", c.method, c.path, code)
		}
	}
	// The probe and the admin area list are not gated on the module.
	doGroupReq(t, env.srv, env.stranger, http.MethodGet, "/api/portal/files/enabled", nil, http.StatusOK, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodGet, "/api/admin/files/areas", nil, http.StatusOK, nil)
	// Unauthenticated requests are refused before the module is looked at.
	rec := httptest.NewRecorder()
	env.srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/portal/chat-groups", strings.NewReader("")))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated = %d, want 401", rec.Code)
	}
}

func TestAdminAreasNeedAdminScope(t *testing.T) {
	env := newFilesEnv(t, true)
	env.area(t, "far_"+strings.Repeat("b", 32), "usr_stranger", portal.AreaScopeAll, "", 100)
	if code := env.errCode(t, env.stranger, http.MethodGet, "/api/admin/files/areas", nil, http.StatusForbidden); code == "" {
		t.Fatal("403 without an error code")
	}
	env.errCode(t, env.stranger, http.MethodPatch, "/api/admin/files/areas/far_"+strings.Repeat("b", 32), map[string]int64{"quota_bytes": 5}, http.StatusForbidden)
	var list struct {
		Data []portal.AdminFileAreaDTO `json:"data"`
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, "/api/admin/files/areas", nil, http.StatusOK, &list)
	if len(list.Data) != 1 || list.Data[0].OwnerID != "usr_stranger" || list.Data[0].UsedBytes != 7 {
		t.Fatalf("admin list = %+v", list)
	}
}

func TestAdminQuotaPatch(t *testing.T) {
	env := newFilesEnv(t, true)
	id := "far_" + strings.Repeat("c", 32)
	env.area(t, id, "usr_stranger", portal.AreaScopeAll, "", 100)
	doGroupReq(t, env.srv, env.owner, http.MethodPatch, "/api/admin/files/areas/"+id, map[string]int64{"quota_bytes": 0}, http.StatusNoContent, nil)
	if a, _ := env.areas.FileAreaByID(context.Background(), id); a.QuotaBytes != 0 {
		t.Fatalf("quota = %d, want 0 (unlimited)", a.QuotaBytes)
	}
	doGroupReq(t, env.srv, env.owner, http.MethodPatch, "/api/admin/files/areas/"+id, map[string]int64{"quota_bytes": 4096}, http.StatusNoContent, nil)
	if a, _ := env.areas.FileAreaByID(context.Background(), id); a.QuotaBytes != 4096 {
		t.Fatalf("quota = %d, want 4096", a.QuotaBytes)
	}
	if code := env.errCode(t, env.owner, http.MethodPatch, "/api/admin/files/areas/"+id, map[string]int64{"quota_bytes": -1}, http.StatusBadRequest); code != "files.quota_invalid" {
		t.Fatalf("negative quota code = %q", code)
	}
	if code := env.errCode(t, env.owner, http.MethodPatch, "/api/admin/files/areas/"+id, map[string]string{}, http.StatusBadRequest); code != "files.quota_invalid" {
		t.Fatalf("missing quota code = %q", code)
	}
	if code := env.errCode(t, env.owner, http.MethodPatch, "/api/admin/files/areas/far_unknown", map[string]int64{"quota_bytes": 1}, http.StatusNotFound); code != "files.not_found" {
		t.Fatalf("unknown area code = %q", code)
	}
}

func TestMethodNotAllowed(t *testing.T) {
	env := newFilesEnv(t, true)
	for _, c := range []struct{ method, path, allow string }{
		{http.MethodPost, "/api/portal/files/areas", "GET"},
		{http.MethodPut, "/api/portal/chat-groups", "GET, POST"},
		{http.MethodGet, "/api/portal/chat-groups/cgr_x", "PATCH, DELETE"},
		{http.MethodPost, "/api/portal/chat-groups/cgr_x/chats", "PUT"},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(c.method, c.path, strings.NewReader(""))
		req.AddCookie(env.stranger)
		req.Header.Set(csrfHeaderName, "1")
		env.srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != c.allow {
			t.Errorf("%s %s = %d Allow %q, want 405 %q", c.method, c.path, rec.Code, rec.Header().Get("Allow"), c.allow)
		}
	}
	doGroupReq(t, env.srv, env.owner, http.MethodPut, "/api/admin/files/areas", nil, http.StatusMethodNotAllowed, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodGet, "/api/admin/files/areas/far_x", nil, http.StatusMethodNotAllowed, nil)
	doGroupReq(t, env.srv, env.stranger, http.MethodGet, "/api/portal/chat-groups/cgr_x/other", nil, http.StatusNotFound, nil)
}

// The files.* codes the areas client returns map to their statuses once, so phase 2's
// tools answer consistently.
func TestAreasClientErrorsMapToStatuses(t *testing.T) {
	for _, c := range []struct {
		err    error
		status int
		code   string
	}{
		{areas.ErrInvalidPath, http.StatusBadRequest, "files.invalid_path"},
		{areas.ErrInvalidRange, http.StatusBadRequest, "files.invalid_range"},
		{areas.ErrNotFound, http.StatusNotFound, "files.not_found"},
		{areas.ErrExists, http.StatusConflict, "files.exists"},
		{areas.ErrStale, http.StatusConflict, "files.stale"},
		{areas.ErrReadOnly, http.StatusForbidden, "files.read_only"},
		{areas.ErrQuota, http.StatusInsufficientStorage, "files.quota_exceeded"},
		{areas.ErrTooLarge, http.StatusRequestEntityTooLarge, "files.too_large"},
		{areas.ErrUnavailable, http.StatusServiceUnavailable, "files.storage_unavailable"},
		{portal.ErrFilesKeyRequired, http.StatusConflict, "files.key_required"},
		{portal.ErrFilesNoStorageServer, http.StatusConflict, "files.no_storage_server"},
	} {
		rec := httptest.NewRecorder()
		if !writeMappedError(rec, c.err, nil, 0, "", "") {
			t.Errorf("%v is not in the shared map", c.err)
			continue
		}
		if rec.Code != c.status || !strings.Contains(rec.Body.String(), `"`+c.code+`"`) {
			t.Errorf("%v = %d %s, want %d %s", c.err, rec.Code, rec.Body.String(), c.status, c.code)
		}
	}
}
