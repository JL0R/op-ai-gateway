// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/mail"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// sentMail is one message the endpoint tests' mailer received.
type sentMail struct{ to, subject, body string }

type lockedMailer struct {
	mu   sync.Mutex
	sent []sentMail
}

func (m *lockedMailer) Send(_ context.Context, to, subject, body string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sent = append(m.sent, sentMail{to, subject, body})
	return nil
}

// projectsEnv is a server with the files module and SMTP on, a project store, a
// recording mailer and three logged-in users: owner, invitee (a real user whose
// address the tests invite) and stranger.
type projectsEnv struct {
	srv                      *Server
	svc                      *portal.Service
	settings                 portal.SystemSettingsStore
	mailer                   *lockedMailer
	owner, invitee, stranger *http.Cookie
}

func newProjectsEnv(t *testing.T) projectsEnv { return newProjectsEnvFiles(t, true) }

func newProjectsEnvFiles(t *testing.T, filesOn bool) projectsEnv {
	t.Helper()
	settings := portal.NewMemorySystemSettings()
	chats := store.NewMemoryChatStore(1 << 20)
	srv, dir := newAuthTestServerWithDeps(t, nil, func(d *portal.ServiceDeps) {
		d.SystemSettings = settings
		d.Chats, d.FileProjects = chats, store.NewMemoryFileProjectStore(chats)
	})
	ctx := context.Background()
	for k, v := range map[string]string{"files_enabled": strconv.FormatBool(filesOn), "smtp_enabled": "true", "smtp_host": "smtp.example.test"} {
		if err := settings.SetSystemSetting(ctx, k, v, time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	mailer := &lockedMailer{}
	srv.newMailer = func(mail.Config) Mailer { return mailer }
	svc := srv.Portal.(*portal.Service)
	svc.SetFileProjectInviteSender(srv.SendFileProjectInviteEmail)
	seedLoginUser(t, dir, "usr_pown", "pown@example.test", "password-1", "user")
	seedLoginUser(t, dir, "usr_pinv", "Pinv@Example.test", "password-1", "user")
	seedLoginUser(t, dir, "usr_pstr", "pstr@example.test", "password-1", "user")
	return projectsEnv{
		srv: srv, svc: svc, settings: settings, mailer: mailer,
		owner:    loginSession(t, srv, "pown@example.test", "password-1"),
		invitee:  loginSession(t, srv, "pinv@example.test", "password-1"),
		stranger: loginSession(t, srv, "pstr@example.test", "password-1"),
	}
}

func (e projectsEnv) call(t *testing.T, cookie *http.Cookie, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	return doGroupReqRecorder(t, e.srv, cookie, method, path, body)
}

func (e projectsEnv) mails() []sentMail {
	e.svc.WaitFileProjectInviteSends()
	e.mailer.mu.Lock()
	defer e.mailer.mu.Unlock()
	return append([]sentMail(nil), e.mailer.sent...)
}

func (e projectsEnv) create(t *testing.T, name string) portal.FileProjectDTO {
	t.Helper()
	var p portal.FileProjectDTO
	doGroupReq(t, e.srv, e.owner, http.MethodPost, pathPortalFileProjects, map[string]string{"name": name}, http.StatusCreated, &p)
	return p
}

func TestFileProjectEndpointsLifecycle(t *testing.T) {
	e := newProjectsEnv(t)
	p := e.create(t, " Docs ")
	if p.Name != "Docs" || p.Role != "owner" || !strings.HasPrefix(p.ID, "fpr_") || len(p.Members) != 1 || p.Members[0].UserID != "usr_pown" {
		t.Fatalf("created = %+v", p)
	}
	if code := errCodeOf(t, e.srv, e.owner, http.MethodPost, pathPortalFileProjects, map[string]string{"name": "Docs"}, http.StatusConflict); code != "file_projects.name_taken" {
		t.Fatalf("duplicate code = %q", code)
	}
	if code := errCodeOf(t, e.srv, e.owner, http.MethodPost, pathPortalFileProjects, map[string]string{"name": " "}, http.StatusBadRequest); code != "file_projects.name_invalid" {
		t.Fatalf("invalid code = %q", code)
	}
	var renamed portal.FileProjectDTO
	doGroupReq(t, e.srv, e.owner, http.MethodPatch, pathPortalFileProjects+"/"+p.ID, map[string]string{"name": "Papers"}, http.StatusOK, &renamed)
	if renamed.Name != "Papers" {
		t.Fatalf("renamed = %+v", renamed)
	}
	if code := errCodeOf(t, e.srv, e.owner, http.MethodPatch, pathPortalFileProjects+"/"+p.ID, map[string]string{}, http.StatusBadRequest); code == "" {
		t.Fatal("an empty PATCH was accepted")
	}
	var list struct {
		Data []portal.FileProjectDTO `json:"data"`
	}
	doGroupReq(t, e.srv, e.owner, http.MethodGet, pathPortalFileProjects, nil, http.StatusOK, &list)
	if len(list.Data) != 1 || list.Data[0].ID != p.ID {
		t.Fatalf("list = %+v", list)
	}
	doGroupReq(t, e.srv, e.owner, http.MethodDelete, pathPortalFileProjects+"/"+p.ID, nil, http.StatusNoContent, nil)
	doGroupReq(t, e.srv, e.owner, http.MethodGet, pathPortalFileProjects+"/"+p.ID, nil, http.StatusNotFound, nil)
}

func errCodeOf(t *testing.T, srv *Server, cookie *http.Cookie, method, path string, body any, want int) string {
	t.Helper()
	var out struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	doGroupReq(t, srv, cookie, method, path, body, want, &out)
	return out.Error.Code
}

func TestFileProjectNonMemberBodyMatchesUnknownID(t *testing.T) {
	e := newProjectsEnv(t)
	p := e.create(t, "Docs")
	for _, route := range []struct{ method, suffix string }{
		{http.MethodGet, ""},
		{http.MethodPatch, ""},
		{http.MethodDelete, ""},
		{http.MethodGet, "/candidates"},
		{http.MethodGet, "/areas"},
		{http.MethodPost, "/members"},
		{http.MethodPatch, "/members/usr_pown"},
		{http.MethodDelete, "/members/usr_pown"},
		{http.MethodGet, "/invites"},
		{http.MethodPost, "/invites"},
		{http.MethodDelete, "/invites/fpi_x"},
	} {
		body := map[string]string{"name": "X", "role": "reader", "user_id": "usr_pstr", "email": "a@example.test"}
		real := e.call(t, e.stranger, route.method, pathPortalFileProjects+"/"+p.ID+route.suffix, body)
		unknown := e.call(t, e.stranger, route.method, pathPortalFileProjects+"/fpr_unknown"+route.suffix, body)
		if real.Code != http.StatusNotFound || real.Code != unknown.Code || real.Body.String() != unknown.Body.String() {
			t.Errorf("%s %s: stranger got %d %s; unknown id got %d %s", route.method, route.suffix, real.Code, real.Body, unknown.Code, unknown.Body)
		}
	}
}

func TestFileProjectInviteFlow(t *testing.T) {
	e := newProjectsEnv(t)
	p := e.create(t, "Docs")
	invitePath := pathPortalFileProjects + "/" + p.ID + "/invites"

	known := e.call(t, e.owner, http.MethodPost, invitePath, map[string]string{"email": "PINV@example.test", "role": "writer"})
	unknown := e.call(t, e.owner, http.MethodPost, invitePath, map[string]string{"email": "nobody@example.test", "role": "writer"})
	if known.Code != http.StatusAccepted || unknown.Code != http.StatusAccepted {
		t.Fatalf("statuses = %d, %d, want 202 for both (%s / %s)", known.Code, unknown.Code, known.Body, unknown.Body)
	}
	keys := func(rec *httptest.ResponseRecorder) []string {
		var m map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		var out []string
		for k := range m {
			out = append(out, k)
		}
		return out
	}
	if len(keys(known)) != 4 || len(keys(known)) != len(keys(unknown)) {
		t.Fatalf("answers differ in shape: %s vs %s", known.Body, unknown.Body)
	}
	mails := e.mails()
	if len(mails) != 1 || mails[0].to != "pinv@example.test" {
		t.Fatalf("mails = %+v, want exactly one, to the user's own address", mails)
	}
	link := "http://localhost:8080/file-project-invite?token="
	_, token, ok := strings.Cut(mails[0].body, link)
	if !ok {
		t.Fatalf("mail body has no portal link: %q", mails[0].body)
	}
	token, _, _ = strings.Cut(strings.Fields(token)[0], "\n")
	if len(token) != 64 {
		t.Fatalf("token in link = %q", token)
	}
	var list struct {
		Data []portal.FileProjectInviteDTO `json:"data"`
	}
	doGroupReq(t, e.srv, e.owner, http.MethodGet, invitePath, nil, http.StatusOK, &list)
	if len(list.Data) != 2 {
		t.Fatalf("invites = %+v, want both addresses", list.Data)
	}

	accept := pathPortalFileProjectInvites
	if code := errCodeOf(t, e.srv, e.stranger, http.MethodPost, accept, map[string]string{"token": token}, http.StatusNotFound); code != "file_projects.invite_not_found" {
		t.Fatalf("stranger accept code = %q", code)
	}
	var joined portal.FileProjectDTO
	doGroupReq(t, e.srv, e.invitee, http.MethodPost, accept, map[string]string{"token": token}, http.StatusOK, &joined)
	if joined.ID != p.ID || joined.Role != "writer" || len(joined.Members) != 2 {
		t.Fatalf("joined = %+v", joined)
	}
	if code := errCodeOf(t, e.srv, e.invitee, http.MethodPost, accept, map[string]string{"token": token}, http.StatusNotFound); code != "file_projects.invite_not_found" {
		t.Fatalf("second accept code = %q", code)
	}

	// The new writer can read but not manage.
	doGroupReq(t, e.srv, e.invitee, http.MethodGet, pathPortalFileProjects+"/"+p.ID, nil, http.StatusOK, nil)
	if code := errCodeOf(t, e.srv, e.invitee, http.MethodPost, invitePath, map[string]string{"email": "a@example.test", "role": "reader"}, http.StatusForbidden); code != "file_projects.forbidden" {
		t.Fatalf("writer invite code = %q", code)
	}
	// Leaving is DELETE of the own membership.
	doGroupReq(t, e.srv, e.invitee, http.MethodDelete, pathPortalFileProjects+"/"+p.ID+"/members/usr_pinv", nil, http.StatusNoContent, nil)
	doGroupReq(t, e.srv, e.invitee, http.MethodGet, pathPortalFileProjects+"/"+p.ID, nil, http.StatusNotFound, nil)
}

func TestFileProjectInvitePreconditions(t *testing.T) {
	e := newProjectsEnv(t)
	p := e.create(t, "Docs")
	invitePath := pathPortalFileProjects + "/" + p.ID + "/invites"
	if code := errCodeOf(t, e.srv, e.owner, http.MethodPost, invitePath, map[string]string{"email": "nope", "role": "reader"}, http.StatusBadRequest); code != "file_projects.email_invalid" {
		t.Fatalf("code = %q", code)
	}
	for i := 0; i < 20; i++ {
		doGroupReq(t, e.srv, e.owner, http.MethodPost, invitePath, map[string]string{"email": "n" + string(rune('a'+i)) + "@example.test", "role": "reader"}, http.StatusAccepted, nil)
	}
	if code := errCodeOf(t, e.srv, e.owner, http.MethodPost, invitePath, map[string]string{"email": "late@example.test", "role": "reader"}, http.StatusTooManyRequests); code != "file_projects.invite_rate_limited" {
		t.Fatalf("21st code = %q", code)
	}
	if err := e.settings.SetSystemSetting(context.Background(), "smtp_enabled", "false", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if code := errCodeOf(t, e.srv, e.owner, http.MethodPost, invitePath, map[string]string{"email": "x@example.test", "role": "reader"}, http.StatusConflict); code != "file_projects.mail_unavailable" {
		t.Fatalf("SMTP off code = %q", code)
	}
	e.svc.WaitFileProjectInviteSends()
}

func TestFileProjectPlacementAndServerList(t *testing.T) {
	e := newProjectsEnv(t)
	p := e.create(t, "Docs")
	now := time.Now().UTC()
	if err := e.srv.Routes.CreateAIServer(context.Background(), routing.AIServer{
		ID: "srv_p", Name: "Store", Domain: "p.example.test", Status: routing.ServerStatusActive,
		Roles: []string{routing.ServerRoleStorage}, FilesAllowed: true, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	// No agent declares area_store here, so nothing is eligible: the list is empty and a choice is refused.
	var servers struct {
		Data []map[string]string `json:"data"`
	}
	serversPath := pathPortalFileProjects + "/" + p.ID + "/storage-servers"
	doGroupReq(t, e.srv, e.owner, http.MethodGet, serversPath, nil, http.StatusOK, &servers)
	if servers.Data == nil || len(servers.Data) != 0 {
		t.Fatalf("servers = %+v, want an empty list", servers)
	}
	// Only the owner, who may choose, lists the servers.
	if code := errCodeOf(t, e.srv, e.stranger, http.MethodGet, serversPath, nil, http.StatusNotFound); code != "file_projects.not_found" {
		t.Fatalf("a stranger's server list: code %q", code)
	}
	if code := errCodeOf(t, e.srv, e.owner, http.MethodPatch, pathPortalFileProjects+"/"+p.ID, map[string]string{"storage_server_id": "srv_p"}, http.StatusBadRequest); code != "files.default_server_not_allowed" {
		t.Fatalf("placement code = %q", code)
	}
	doGroupReq(t, e.srv, e.owner, http.MethodPatch, pathPortalFileProjects+"/"+p.ID, map[string]string{"storage_server_id": ""}, http.StatusOK, nil)
}

func TestFileProjectRoutesNeedFilesModuleAndMethod(t *testing.T) {
	e := newProjectsEnv(t)
	p := e.create(t, "Docs")
	if rec := e.call(t, e.owner, http.MethodPut, pathPortalFileProjects+"/"+p.ID, nil); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT = %d", rec.Code)
	}
	// The allowed methods are an exact set: a part of one is no method.
	for _, m := range []string{"ATCH", "GE", "ELETE"} {
		if rec := e.call(t, e.owner, m, pathPortalFileProjects+"/"+p.ID, nil); rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%q = %d, want 405", m, rec.Code)
		}
	}
	if rec := e.call(t, e.owner, http.MethodGet, pathPortalFileProjects+"/"+p.ID+"/nowhere", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown sub-route = %d", rec.Code)
	}
	off := newProjectsEnvFiles(t, false)
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, pathPortalFileProjects},
		{http.MethodPost, pathPortalFileProjects},
		{http.MethodGet, pathPortalFileProjects + "/fpr_x"},
		{http.MethodGet, pathPortalFileProjects + "/fpr_x/storage-servers"},
		{http.MethodPost, pathPortalFileProjectInvites},
	} {
		if code := errCodeOf(t, off.srv, off.owner, route.method, route.path, map[string]string{"name": "x"}, http.StatusConflict); code != "files.module_disabled" {
			t.Errorf("%s %s with the module off: code %q", route.method, route.path, code)
		}
	}
}
