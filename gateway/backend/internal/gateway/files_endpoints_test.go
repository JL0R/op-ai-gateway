// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/areas"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/mcpgw/files"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/store"
	"runtime"
	"slices"
	"strings"
	"sync"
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

func TestAdminRetentionPatch(t *testing.T) {
	env := newFilesEnv(t, true)
	id := "far_" + strings.Repeat("d", 32)
	env.area(t, id, "usr_stranger", portal.AreaScopeAll, "", 100)
	path := "/api/admin/files/areas/" + id
	get := func() store.FileArea {
		a, err := env.areas.FileAreaByID(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	day := int64(86400)
	band := func(v *int64) any {
		if v == nil {
			return nil
		}
		return *v
	}
	want := func(step string, quota int64, all, hourly, daily any) {
		t.Helper()
		a := get()
		if a.QuotaBytes != quota || band(a.RetentionAllSeconds) != all || band(a.RetentionHourlySeconds) != hourly || band(a.RetentionDailySeconds) != daily {
			t.Fatalf("%s: quota %d, retention %v %v %v; want %d, %v %v %v", step, a.QuotaBytes,
				band(a.RetentionAllSeconds), band(a.RetentionHourlySeconds), band(a.RetentionDailySeconds), quota, all, hourly, daily)
		}
	}
	// Retention alone; the absent hourly band stays (at its default).
	doGroupReq(t, env.srv, env.owner, http.MethodPatch, path, map[string]any{"retention_all_seconds": 3600, "retention_daily_seconds": 90 * day}, http.StatusNoContent, nil)
	want("retention patch", 100, int64(3600), nil, 90*day)
	// One band: the absent ones keep their stored values (daily stays 90 d).
	doGroupReq(t, env.srv, env.owner, http.MethodPatch, path, map[string]any{"retention_all_seconds": 7200}, http.StatusNoContent, nil)
	want("one-band patch", 100, int64(7200), nil, 90*day)
	// Validation runs on the merged bands: 60 d hourly is valid only below
	// the stored 90 d daily band (the default daily band is 30 d).
	doGroupReq(t, env.srv, env.owner, http.MethodPatch, path, map[string]any{"retention_hourly_seconds": 60 * day}, http.StatusNoContent, nil)
	want("merged-valid patch", 100, int64(7200), 60*day, 90*day)
	// Quota alone leaves the retention.
	doGroupReq(t, env.srv, env.owner, http.MethodPatch, path, map[string]any{"quota_bytes": 5}, http.StatusNoContent, nil)
	want("quota patch", 5, int64(7200), 60*day, 90*day)
	// Both; null resets a band to its default, the others stay.
	doGroupReq(t, env.srv, env.owner, http.MethodPatch, path, map[string]any{"quota_bytes": 6, "retention_all_seconds": nil}, http.StatusNoContent, nil)
	want("combined patch", 6, nil, 60*day, 90*day)

	for _, body := range []map[string]any{
		{"retention_all_seconds": -1},
		{"retention_daily_seconds": 30 * day}, // below the stored 60 d hourly band
		{"retention_daily_seconds": nil},      // the 30 d default, below it too
		{"retention_all_seconds": 61 * day},   // above the stored hourly band
		{"retention_hourly_seconds": 7200, "retention_all_seconds": 7201},
		{"quota_bytes": 9, "retention_daily_seconds": 60},         // a valid quota with invalid bands
		{"quota_bytes": 9, "retention_hourly_seconds": 100 * day}, // above the stored daily band
	} {
		if code := env.errCode(t, env.owner, http.MethodPatch, path, body, http.StatusBadRequest); code != "files.retention_invalid" {
			t.Errorf("%v code = %q, want files.retention_invalid", body, code)
		}
	}
	for _, body := range []map[string]any{
		{"quota_bytes": -1, "retention_all_seconds": 60},
		{},
		{"quota_bytes": nil},
	} {
		if code := env.errCode(t, env.owner, http.MethodPatch, path, body, http.StatusBadRequest); code != "files.quota_invalid" {
			t.Errorf("%v code = %q, want files.quota_invalid", body, code)
		}
	}
	// Nothing was stored by a refused patch: neither the quota of a mixed
	// one nor the retention next to a negative quota.
	want("after the refused patches", 6, nil, 60*day, 90*day)
	env.errCode(t, env.stranger, http.MethodPatch, path, map[string]any{"retention_all_seconds": 60}, http.StatusForbidden)
}

// The portal's default retention is the area client's.
func TestFileAreaRetentionDefaults(t *testing.T) {
	if got := FileAreaRetention(store.FileArea{}); got != areas.DefaultRetention {
		t.Fatalf("default retention = %+v, want %+v", got, areas.DefaultRetention)
	}
	all, hourly := int64(60), int64(120)
	got := FileAreaRetention(store.FileArea{RetentionAllSeconds: &all, RetentionHourlySeconds: &hourly})
	if got != (areas.Retention{All: time.Minute, Hourly: 2 * time.Minute, Daily: areas.DefaultRetention.Daily}) {
		t.Fatalf("retention = %+v", got)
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
		{areas.ErrLeased, http.StatusConflict, "files.leased"},
		{portal.ErrFilesRetentionInvalid, http.StatusBadRequest, "files.retention_invalid"},
		{portal.ErrFilesConflict, http.StatusConflict, "files.conflict"},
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

// TestNoStorageServerNamesTheProjectServer: a project whose own storage server
// stopped being eligible gets files.no_storage_server with that server named;
// any other no_storage_server keeps the generic message.
func TestNoStorageServerNamesTheProjectServer(t *testing.T) {
	rec := httptest.NewRecorder()
	writeMappedError(rec, fmt.Errorf("ensure: %w", &portal.ProjectStorageServerError{Server: "Project box"}), nil, 0, "", "")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"files.no_storage_server"`) ||
		!strings.Contains(rec.Body.String(), `\"Project box\"`) {
		t.Fatalf("project server refusal = %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	writeMappedError(rec, portal.ErrFilesNoStorageServer, nil, 0, "", "")
	if !strings.Contains(rec.Body.String(), noDefaultStorageServerMsg) {
		t.Fatalf("generic refusal = %s", rec.Body.String())
	}
}

// panelFake is the panel routes' file system in memory: one tree per area, a
// version id per write, and a sink that counts a file named /big.bin instead of
// keeping it.
type panelFake struct {
	mu       sync.Mutex
	files    map[string][]byte
	versions map[string]string
	sizes    map[string]int64
	seq      int
	writers  []string
	peakHeap uint64
	noSeq    bool
}

func newPanelFake() *panelFake {
	return &panelFake{files: map[string][]byte{}, versions: map[string]string{}, sizes: map[string]int64{}}
}

func (f *panelFake) key(areaID, p string) string { return areaID + p }

func (f *panelFake) node(areaID, p string) (areas.Node, bool) {
	k := f.key(areaID, p)
	v, ok := f.versions[k]
	if !ok {
		return areas.Node{}, false
	}
	return areas.Node{Path: p, Type: "file", Size: f.sizes[k], MTime: time.Unix(100, 0).UTC(), VersionID: v, FileID: "file_secret", Chunks: []string{"chunk_secret"}}, true
}

func (f *panelFake) Stat(_ context.Context, areaID, p string) (areas.Node, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if n, ok := f.node(areaID, p); ok {
		return n, nil
	}
	return areas.Node{}, areas.ErrNotFound
}

func (f *panelFake) List(_ context.Context, areaID, _ string, _ int) ([]areas.Node, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []areas.Node
	for k := range f.versions {
		if p, ok := strings.CutPrefix(k, areaID); ok {
			n, _ := f.node(areaID, p)
			out = append(out, n)
		}
	}
	return out, nil
}

func (f *panelFake) ReadRange(context.Context, string, string, int64, int64) ([]byte, areas.Node, error) {
	return nil, areas.Node{}, areas.ErrNotFound
}

func (f *panelFake) Open(_ context.Context, areaID, p string) (io.ReadCloser, areas.Node, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, ok := f.node(areaID, p)
	if !ok {
		return nil, areas.Node{}, areas.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(f.files[f.key(areaID, p)])), n, nil
}

func (f *panelFake) put(areaID, p string, size int64) areas.Node {
	f.seq++
	k := f.key(areaID, p)
	f.versions[k] = fmt.Sprintf("ver_%d", f.seq)
	f.sizes[k] = size
	n, _ := f.node(areaID, p)
	return n
}

func (f *panelFake) Write(_ context.Context, areaID, p string, r io.Reader, o areas.WriteOptions) (areas.WriteResult, error) {
	var body []byte
	var size int64
	if p == "/big.bin" {
		buf := make([]byte, 32<<10)
		for {
			n, err := r.Read(buf)
			size += int64(n)
			var ms runtime.MemStats
			if size%(8<<20) < int64(n) {
				runtime.ReadMemStats(&ms)
				f.mu.Lock()
				f.peakHeap = max(f.peakHeap, ms.HeapAlloc)
				f.mu.Unlock()
			}
			if err != nil {
				break
			}
		}
	} else {
		var err error
		if body, err = io.ReadAll(r); err != nil {
			return areas.WriteResult{}, err
		}
		size = int64(len(body))
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writers = append(f.writers, o.Writer)
	cur, exists := f.node(areaID, p)
	switch {
	case exists && o.BaseVersion == "":
		return areas.WriteResult{}, areas.ErrExists
	case exists && o.BaseVersion != "*" && o.BaseVersion != cur.VersionID:
		cp := strings.TrimSuffix(p, ".txt") + " (conflict).txt"
		f.files[f.key(areaID, cp)] = body
		n := f.put(areaID, cp, size)
		return areas.WriteResult{Node: n, ConflictPath: cp}, nil
	}
	f.files[f.key(areaID, p)] = body
	return areas.WriteResult{Node: f.put(areaID, p, size)}, nil
}

func (f *panelFake) Mkdir(_ context.Context, _, p, _ string) (areas.Node, error) {
	return areas.Node{Path: p, Type: "dir", MTime: time.Unix(100, 0).UTC(), VersionID: "ver_dir", FileID: "file_secret"}, nil
}

func (f *panelFake) Move(_ context.Context, areaID, from, to, _ string) (areas.Node, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, ok := f.node(areaID, from)
	if !ok {
		return areas.Node{}, areas.ErrNotFound
	}
	k, nk := f.key(areaID, from), f.key(areaID, to)
	f.files[nk], f.versions[nk], f.sizes[nk] = f.files[k], f.versions[k], f.sizes[k]
	delete(f.versions, k)
	n.Path = to
	return n, nil
}

func (f *panelFake) Delete(_ context.Context, areaID, p, base, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, ok := f.node(areaID, p)
	if !ok {
		return areas.ErrNotFound
	}
	if base != "*" && base != n.VersionID {
		return areas.ErrStale
	}
	delete(f.versions, f.key(areaID, p))
	return nil
}

func (f *panelFake) Seq(string) (uint64, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.noSeq {
		return 0, false
	}
	return uint64(f.seq), true
}

func (f *panelFake) Snapshots(context.Context, string) ([]areas.Snapshot, error) {
	return []areas.Snapshot{{Seq: 7, Time: time.Unix(50, 0).UTC()}}, nil
}

func (f *panelFake) ListAt(context.Context, string, uint64, string, int) ([]areas.Node, error) {
	return nil, nil
}

func (f *panelFake) OpenAt(context.Context, string, uint64, string) (io.ReadCloser, areas.Node, error) {
	return io.NopCloser(strings.NewReader("old")), areas.Node{Path: "/a.txt", Type: "file", Size: 3}, nil
}

func (f *panelFake) Versions(context.Context, string, string) ([]areas.Version, error) {
	return []areas.Version{{VersionID: "ver_1", Seq: 3, Time: time.Unix(60, 0).UTC(), Size: 2, Writer: "Ann"}}, nil
}

func (f *panelFake) RestoreAt(context.Context, string, uint64, string, string, string) (areas.RestoreResult, error) {
	return areas.RestoreResult{Restored: 1, ConflictPaths: []string{"/a (conflict).txt"}}, nil
}

// panelEnv is the files environment with the panel routes served from memory.
func panelEnv(t *testing.T) (filesEnv, *panelFake) {
	t.Helper()
	env := newFilesEnv(t, true)
	fake := newPanelFake()
	env.srv.Portal = &filePortal{API: env.srv.Portal}
	env.srv.filePanel = fake
	return env, fake
}

func panelReq(env filesEnv, method, target string, body io.Reader) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, body)
	req.AddCookie(env.stranger)
	if method != http.MethodGet {
		req.Header.Set(csrfHeaderName, "1")
	}
	rec := httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	return rec
}

func TestFilesRoutesRoundTrip(t *testing.T) {
	env, _ := panelEnv(t)
	rec := panelReq(env, http.MethodPut, "/api/portal/files/content?path=/me/a.txt", strings.NewReader("hello"))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body)
	}
	var put struct {
		Node         map[string]any `json:"node"`
		ConflictPath string         `json:"conflict_path"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &put); err != nil || put.ConflictPath != "" || put.Node["path"] != "/me/a.txt" || put.Node["size"] != float64(5) {
		t.Fatalf("PUT body = %s (%v)", rec.Body, err)
	}
	for _, secret := range []string{"far_", "file_secret", "chunk_secret"} {
		if strings.Contains(rec.Body.String(), secret) {
			t.Fatalf("PUT body leaks %q: %s", secret, rec.Body)
		}
	}
	var list struct {
		Data []map[string]any `json:"data"`
	}
	rec = panelReq(env, http.MethodGet, "/api/portal/files/list?path=/me", nil)
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || rec.Code != 200 || len(list.Data) != 1 || list.Data[0]["path"] != "/me/a.txt" {
		t.Fatalf("list = %d %s", rec.Code, rec.Body)
	}
	rec = panelReq(env, http.MethodGet, "/api/portal/files/content?path=/me/a.txt", nil)
	if rec.Code != 200 || rec.Body.String() != "hello" {
		t.Fatalf("content = %d %q", rec.Code, rec.Body)
	}
	version, _ := put.Node["version"].(string)
	rec = panelReq(env, http.MethodPost, "/api/portal/files/delete", strings.NewReader(`{"path":"/me/a.txt","base_version":"`+version+`"}`))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body)
	}
	if rec = panelReq(env, http.MethodGet, "/api/portal/files/stat?path=/me/a.txt", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("stat after delete = %d", rec.Code)
	}
	rec = panelReq(env, http.MethodGet, "/api/portal/files/roots", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"path":"/me"`) || !strings.Contains(rec.Body.String(), `"writable":true`) {
		t.Fatalf("roots = %d %s", rec.Code, rec.Body)
	}
}

func TestFilesRoutesHistory(t *testing.T) {
	env, _ := panelEnv(t)
	panelReq(env, http.MethodPut, "/api/portal/files/content?path=/me/a.txt", strings.NewReader("now"))
	rec := panelReq(env, http.MethodGet, "/api/portal/files/snapshots?root=/me", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"seq":7`) {
		t.Fatalf("snapshots = %d %s", rec.Code, rec.Body)
	}
	rec = panelReq(env, http.MethodGet, "/api/portal/files/versions?path=/me/a.txt", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"writer":"Ann"`) {
		t.Fatalf("versions = %d %s", rec.Code, rec.Body)
	}
	rec = panelReq(env, http.MethodGet, "/api/portal/files/content?path=/me/a.txt&seq=7", nil)
	if rec.Code != 200 || rec.Body.String() != "old" {
		t.Fatalf("content at seq = %d %q", rec.Code, rec.Body)
	}
	rec = panelReq(env, http.MethodPost, "/api/portal/files/restore", strings.NewReader(`{"path":"/me/a.txt","seq":7}`))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"restored":1`) || !strings.Contains(rec.Body.String(), `"/me/a (conflict).txt"`) {
		t.Fatalf("restore = %d %s", rec.Code, rec.Body)
	}
}

func TestUploadStreamsWithoutBuffering(t *testing.T) {
	env, fake := panelEnv(t)
	const total = 64 << 20
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	base := ms.HeapAlloc
	pr, pw := io.Pipe()
	go func() {
		chunk := make([]byte, 64<<10)
		for n := 0; n < total; n += len(chunk) {
			if _, err := pw.Write(chunk); err != nil {
				return
			}
		}
		_ = pw.Close()
	}()
	rec := panelReq(env, http.MethodPut, "/api/portal/files/content?path=/me/big.bin", pr)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body)
	}
	var out struct {
		Node struct {
			Size int64 `json:"size"`
		} `json:"node"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Node.Size != total {
		t.Fatalf("size = %d, want %d (%v)", out.Node.Size, total, err)
	}
	fake.mu.Lock()
	peak := fake.peakHeap
	fake.mu.Unlock()
	if peak > base && peak-base > 32<<20 {
		t.Fatalf("heap grew by %d MiB during the upload", (peak-base)>>20)
	}
}

func TestContentHeadersAreSafe(t *testing.T) {
	env, _ := panelEnv(t)
	panelReq(env, http.MethodPut, "/api/portal/files/content?path=/me/x.html", strings.NewReader("<html><script>alert(1)</script></html>"))
	panelReq(env, http.MethodPut, "/api/portal/files/content?path=/me/n.txt", strings.NewReader("plain words"))
	rec := panelReq(env, http.MethodGet, "/api/portal/files/content?path=/me/x.html&inline=1", nil)
	h := rec.Header()
	if rec.Code != 200 || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Content-Security-Policy") != "sandbox" ||
		!strings.HasPrefix(h.Get("Content-Disposition"), "attachment") || h.Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("html headers = %d %v", rec.Code, h)
	}
	rec = panelReq(env, http.MethodGet, "/api/portal/files/content?path=/me/n.txt&inline=1", nil)
	if got := rec.Header().Get("Content-Disposition"); got != "inline" {
		t.Fatalf("inline text disposition = %q", got)
	}
	rec = panelReq(env, http.MethodGet, "/api/portal/files/content?path=/me/n.txt", nil)
	if got := rec.Header().Get("Content-Disposition"); !strings.HasPrefix(got, "attachment") {
		t.Fatalf("default disposition = %q", got)
	}
}

func TestFilesRoutesForeignChatIs404(t *testing.T) {
	env := newFilesEnv(t, true)
	env.chat(t, "chat_theirs", "usr_stranger")
	req := func(chat string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/api/portal/files/list?path=/chat&chat_id="+chat, nil)
		r.AddCookie(env.owner)
		rec := httptest.NewRecorder()
		env.srv.ServeHTTP(rec, r)
		return rec
	}
	a, b := req("chat_theirs"), req("chat_unknown")
	if a.Code != http.StatusNotFound || a.Body.String() != b.Body.String() || errorCode(t, a) != "files.not_found" || b.Code != http.StatusNotFound {
		t.Fatalf("foreign = %d %s, unknown = %d %s", a.Code, a.Body, b.Code, b.Body)
	}
}

func TestStalePutReturnsConflictPath(t *testing.T) {
	env, _ := panelEnv(t)
	panelReq(env, http.MethodPut, "/api/portal/files/content?path=/me/a.txt", strings.NewReader("one"))
	rec := panelReq(env, http.MethodPut, "/api/portal/files/content?path=/me/a.txt&base_version=ver_0", strings.NewReader("two"))
	var out struct {
		ConflictPath string `json:"conflict_path"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != 200 || out.ConflictPath != "/me/a (conflict).txt" {
		t.Fatalf("stale PUT = %d %s", rec.Code, rec.Body)
	}
}

func TestFilesRoutesRefuseReadOnlyRootBeforeBody(t *testing.T) {
	env, fake := panelEnv(t)
	env.srv.Portal = &readOnlyPortal{API: env.srv.Portal}
	body := &panelBodyProbe{}
	rec := panelReq(env, http.MethodPut, "/api/portal/files/content?path=/me/a.txt", body)
	if rec.Code != http.StatusForbidden || errorCode(t, rec) != "files.read_only" || body.read || len(fake.writers) != 0 {
		t.Fatalf("read-only PUT = %d %s (body read %v)", rec.Code, rec.Body, body.read)
	}
}

type readOnlyPortal struct{ portal.API }

func (readOnlyPortal) FileRoots(context.Context, string, string) ([]portal.AreaRoot, error) {
	return []portal.AreaRoot{{Path: "/me", Scope: portal.AreaScopeAll, AreaID: "far_me"}}, nil
}

type panelBodyProbe struct{ read bool }

func (r *panelBodyProbe) Read([]byte) (int, error) { r.read = true; return 0, io.EOF }

func TestFilesRoutesNeedModuleAndMethod(t *testing.T) {
	env := newFilesEnv(t, false)
	for _, p := range []string{"roots", "list", "stat", "content", "snapshots", "versions"} {
		if code := env.errCode(t, env.stranger, http.MethodGet, "/api/portal/files/"+p, nil, http.StatusConflict); code != "files.module_disabled" {
			t.Errorf("GET %s code = %q", p, code)
		}
	}
	env = newFilesEnv(t, true)
	rec := panelReq(env, http.MethodGet, "/api/portal/files/delete", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET delete = %d", rec.Code)
	}
}

func TestEditRefusalsMapToConflict(t *testing.T) {
	for err, code := range map[error]string{files.ErrEditAmbiguous: "files.edit_ambiguous", files.ErrEditNoMatch: "files.edit_no_match"} {
		rec := httptest.NewRecorder()
		writeFilesError(rec, err)
		if rec.Code != http.StatusConflict || errorCode(t, rec) != code {
			t.Errorf("%v = %d %s, want 409 %s", err, rec.Code, rec.Body, code)
		}
	}
}

// assertNodeAnswer checks a node answer has exactly the six fields.
func assertNodeAnswer(t *testing.T, rec *httptest.ResponseRecorder, wantPath string) {
	t.Helper()
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("answer = %d %s (%v)", rec.Code, rec.Body, err)
	}
	if len(got) != 6 || got["path"] != wantPath {
		t.Fatalf("node = %v, want six fields at %s", got, wantPath)
	}
	for _, k := range []string{"path", "type", "size", "mtime", "exec", "version"} {
		if _, ok := got[k]; !ok {
			t.Fatalf("node lacks %q: %v", k, got)
		}
	}
}

func TestFilesRoutesMkdirAndMove(t *testing.T) {
	env, _ := panelEnv(t)
	panelReq(env, http.MethodPut, "/api/portal/files/content?path=/me/a.txt", strings.NewReader("x"))
	assertNodeAnswer(t, panelReq(env, http.MethodPost, "/api/portal/files/mkdir", strings.NewReader(`{"path":"/me/docs"}`)), "/me/docs")
	assertNodeAnswer(t, panelReq(env, http.MethodPost, "/api/portal/files/move", strings.NewReader(`{"from":"/me/a.txt","to":"/me/docs/b.txt"}`)), "/me/docs/b.txt")
	rec := panelReq(env, http.MethodPost, "/api/portal/files/move", strings.NewReader(`{"from":"/me/docs/b.txt","to":"/me/groups/Docs/b.txt"}`))
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "files.cross_root" {
		t.Fatalf("cross-root move = %d %s", rec.Code, rec.Body)
	}
}

func TestContentInlineOnlyForTextAndImages(t *testing.T) {
	env, _ := panelEnv(t)
	svg := `<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`
	panelReq(env, http.MethodPut, "/api/portal/files/content?path=/me/i.svg", strings.NewReader(svg))
	panelReq(env, http.MethodPut, "/api/portal/files/content?path=/me/noext", strings.NewReader(svg))
	png := "\x89PNG\r\n\x1a\n" + strings.Repeat("\x00", 32)
	panelReq(env, http.MethodPut, "/api/portal/files/content?path=/me/p.png", strings.NewReader(png))
	for _, p := range []string{"i.svg", "noext"} {
		rec := panelReq(env, http.MethodGet, "/api/portal/files/content?path=/me/"+p+"&inline=1", nil)
		h := rec.Header()
		if !strings.HasPrefix(h.Get("Content-Disposition"), "attachment") || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Content-Security-Policy") != "sandbox" {
			t.Fatalf("%s inline=1 headers = %v", p, h)
		}
	}
	rec := panelReq(env, http.MethodGet, "/api/portal/files/content?path=/me/p.png&inline=1", nil)
	if rec.Header().Get("Content-Disposition") != "inline" || rec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("png headers = %v", rec.Header())
	}
}

type ensureCountingPortal struct {
	portal.API
	ensured int
}

func (p *ensureCountingPortal) EnsureArea(ctx context.Context, c portal.AreaCaller, kind, id, scope, ref string) (store.FileArea, error) {
	p.ensured++
	return p.API.EnsureArea(ctx, c, kind, id, scope, ref)
}

func TestFilesRoutesForeignChatPutCreatesNoArea(t *testing.T) {
	env := newFilesEnv(t, true)
	env.chat(t, "chat_theirs", "usr_stranger")
	cp := &ensureCountingPortal{API: env.srv.Portal}
	env.srv.Portal = cp
	fake := newPanelFake()
	env.srv.filePanel = fake
	req := httptest.NewRequest(http.MethodPut, "/api/portal/files/content?path=/chat/a.txt&chat_id=chat_theirs", strings.NewReader("x"))
	req.AddCookie(env.owner)
	req.Header.Set(csrfHeaderName, "1")
	rec := httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound || errorCode(t, rec) != "files.not_found" || cp.ensured != 0 || len(fake.writers) != 0 {
		t.Fatalf("foreign PUT = %d %s, ensured %d", rec.Code, rec.Body, cp.ensured)
	}
}

// Opting a server in to files without area_store is a 409 with its own code;
// the default-server refusal names the agent requirement.
func TestFilesServerEligibilityErrorsMap(t *testing.T) {
	rec := httptest.NewRecorder()
	if !writeMappedError(rec, portal.ErrFilesServerLacksAreaStore, nil, 0, "", "") {
		t.Fatal("ErrFilesServerLacksAreaStore is not in the shared map")
	}
	if rec.Code != http.StatusConflict || errorCode(t, rec) != "files.server_lacks_area_store" ||
		!strings.Contains(rec.Body.String(), "storage_areas_dir") || !strings.Contains(rec.Body.String(), "0.40.0") {
		t.Fatalf("lacks area_store = %d %s", rec.Code, rec.Body)
	}
	rec = httptest.NewRecorder()
	writeMappedError(rec, portal.ErrFilesDefaultServerNotAllowed, nil, 0, "", "")
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "files.default_server_not_allowed" || !strings.Contains(rec.Body.String(), "area_store") {
		t.Fatalf("default not allowed = %d %s", rec.Code, rec.Body)
	}
}

// The panel answers a files refusal with the refusal's own detail, not a
// generic "module not available": for the default placement the accurate
// "not set or cannot hold areas" sentence, for a project its server's name.
func TestFilesPanelRefusalCarriesItsDetail(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		want string
	}{
		{"default", portal.ErrFilesNoStorageServer, noDefaultStorageServerMsg},
		{"project", fmt.Errorf("ensure: %w", &portal.ProjectStorageServerError{Server: "Project box"}), `the project's storage server \"Project box\" cannot hold file areas now`},
	} {
		t.Run(c.name, func(t *testing.T) {
			env, _ := panelEnv(t)
			env.srv.Portal.(*filePortal).off = c.err
			rec := panelReq(env, http.MethodGet, "/api/portal/files/list?path=/me", nil)
			if rec.Code != http.StatusConflict || errorCode(t, rec) != "files.no_storage_server" {
				t.Fatalf("list = %d %s", rec.Code, rec.Body)
			}
			if body := rec.Body.String(); !strings.Contains(body, c.want) || strings.Contains(body, "the files module is not available") {
				t.Fatalf("refusal message = %s, want %q", body, c.want)
			}
		})
	}
}

// TestRootsCarryTheirSeq pins that every root names its area's journal seq,
// so the panel can tell from one roots call whether a root changed.
func TestRootsCarryTheirSeq(t *testing.T) {
	env, _ := panelEnv(t)
	seqOf := func() float64 {
		t.Helper()
		rec := panelReq(env, http.MethodGet, "/api/portal/files/roots", nil)
		var out struct {
			Data []map[string]any `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("roots = %d %s", rec.Code, rec.Body)
		}
		for _, r := range out.Data {
			if r["path"] == "/me" {
				seq, ok := r["seq"].(float64)
				if !ok {
					t.Fatalf("/me has no seq: %s", rec.Body)
				}
				return seq
			}
		}
		t.Fatalf("no /me root: %s", rec.Body)
		return 0
	}
	before := seqOf()
	if rec := panelReq(env, http.MethodPut, "/api/portal/files/content?path=/me/a.txt", strings.NewReader("hello")); rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body)
	}
	if after := seqOf(); after <= before {
		t.Fatalf("seq %v after a write, was %v", after, before)
	}
}

// TestRootsWithoutReadableSeqStillListed pins that a root with no current
// cached tree (never listed, evicted, or stale) is listed without a seq, and
// a root without an area reads seq 0.
func TestRootsWithoutReadableSeqStillListed(t *testing.T) {
	env, fake := panelEnv(t)
	if rec := panelReq(env, http.MethodPut, "/api/portal/files/content?path=/me/a.txt", strings.NewReader("x")); rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body)
	}
	fake.mu.Lock()
	fake.noSeq = true
	fake.mu.Unlock()
	rec := panelReq(env, http.MethodGet, "/api/portal/files/roots", nil)
	var out struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK || len(out.Data) != 2 {
		t.Fatalf("roots = %d %s", rec.Code, rec.Body)
	}
	for _, r := range out.Data {
		_, has := r["seq"]
		switch r["path"] {
		case "/me":
			if has {
				t.Fatalf("/me carries a seq it could not read: %s", rec.Body)
			}
		default:
			if r["seq"] != float64(0) {
				t.Fatalf("%v without an area: seq %v, want 0", r["path"], r["seq"])
			}
		}
	}
}

// grantingPanel is panelFake behind a storage server that serves an area only
// once AwaitArea waited for its grant.
type grantingPanel struct {
	*panelFake
	awaitErr error
	awaited  []string
	waiters  []portal.AreaCaller
}

func (g *grantingPanel) AwaitArea(ctx context.Context, areaID string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	c, _ := ctx.Value(areaCallerKey{}).(portal.AreaCaller)
	g.waiters = append(g.waiters, c)
	if g.awaitErr != nil {
		return g.awaitErr
	}
	g.awaited = append(g.awaited, areaID)
	return nil
}

func (g *grantingPanel) served(areaID string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Contains(g.awaited, areaID)
}

func (g *grantingPanel) Write(ctx context.Context, areaID, p string, r io.Reader, o areas.WriteOptions) (areas.WriteResult, error) {
	if !g.served(areaID) {
		return areas.WriteResult{}, areas.ErrUnavailable
	}
	return g.panelFake.Write(ctx, areaID, p, r, o)
}

func (g *grantingPanel) Mkdir(ctx context.Context, areaID, p, w string) (areas.Node, error) {
	if !g.served(areaID) {
		return areas.Node{}, areas.ErrUnavailable
	}
	return g.panelFake.Mkdir(ctx, areaID, p, w)
}

func grantingPanelEnv(t *testing.T) (filesEnv, *grantingPanel) {
	t.Helper()
	env, fake := panelEnv(t)
	g := &grantingPanel{panelFake: fake}
	env.srv.filePanel = g
	return env, g
}

// The panel's first upload and first mkdir into a root without an area wait
// until the storage server serves the new area; a root that has its area
// does not wait again.
func TestPanelFirstChangeWaitsForTheAreasGrant(t *testing.T) {
	first := map[string]func(filesEnv) *httptest.ResponseRecorder{
		"upload": func(env filesEnv) *httptest.ResponseRecorder {
			return panelReq(env, http.MethodPut, "/api/portal/files/content?path=/me/a.txt", strings.NewReader("hello"))
		},
		"mkdir": func(env filesEnv) *httptest.ResponseRecorder {
			return panelReq(env, http.MethodPost, "/api/portal/files/mkdir", strings.NewReader(`{"path":"/me/docs"}`))
		},
	}
	for name, do := range first {
		t.Run(name, func(t *testing.T) {
			env, g := grantingPanelEnv(t)
			if rec := do(env); rec.Code != http.StatusOK {
				t.Fatalf("first %s = %d %s", name, rec.Code, rec.Body)
			}
			if rec := panelReq(env, http.MethodPut, "/api/portal/files/content?path=/me/b.txt", strings.NewReader("x")); rec.Code != http.StatusOK {
				t.Fatalf("second change = %d %s", rec.Code, rec.Body)
			}
			if !slices.Equal(g.awaited, []string{"far_me"}) {
				t.Fatalf("waited for %v, want once for far_me", g.awaited)
			}
			if len(g.waiters) != 1 || g.waiters[0].UserID == "" {
				t.Fatalf("waited as %+v, want the session user", g.waiters)
			}
		})
	}
}

func TestPanelFirstChangeFailsWhenTheAreaIsNeverServed(t *testing.T) {
	env, g := grantingPanelEnv(t)
	g.awaitErr = areas.ErrUnavailable
	rec := panelReq(env, http.MethodPost, "/api/portal/files/mkdir", strings.NewReader(`{"path":"/me/docs"}`))
	if rec.Code != http.StatusServiceUnavailable || errorCode(t, rec) != "files.storage_unavailable" {
		t.Fatalf("mkdir = %d %s, want 503 files.storage_unavailable", rec.Code, rec.Body)
	}
}
