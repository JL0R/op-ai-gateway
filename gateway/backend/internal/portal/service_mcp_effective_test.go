// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"slices"
	"testing"
	"time"
)

func slugsOf(list []routing.McpServer) []string {
	out := []string{}
	for _, s := range list {
		out = append(out, s.Slug)
	}
	return out
}

func refSlugs(list []McpServerRefDTO) []string {
	out := []string{}
	for _, s := range list {
		out = append(out, s.Slug)
	}
	return out
}

// grantTwo creates servers a and b, both linked into rgLinked.
func (m *mcpFixture) grantTwo(t *testing.T) (a, b McpServerDTO) {
	t.Helper()
	a = m.create(t, "srv-a", mcpconf.KindImages, nil)
	b = m.create(t, "srv-b", mcpconf.KindImages, nil)
	for _, id := range []string{a.ID, b.ID} {
		if err := m.s.routes.SetResourceGroupMcpServer(m.ctx, m.rgLinked.ID, id); err != nil {
			t.Fatal(err)
		}
	}
	return a, b
}

func (m *mcpFixture) newUserToken(t *testing.T, req CreateTokenRequest) TokenDTO {
	t.Helper()
	if req.Name == "" {
		req.Name = "tok"
	}
	req.Scopes = []string{"gateway:use"}
	resp, err := m.s.CreateToken(m.ctx, token("usr_pdirect"), req)
	if err != nil {
		t.Fatalf("CreateToken: %v", err)
	}
	return resp.Token
}

func sp(v string) *string       { return &v }
func ssp(v ...string) *[]string { return &v }

func TestTokenMcpAccessDefaultsToNone(t *testing.T) {
	m := newMcpFixture(t)
	m.grantTwo(t)
	dto := m.newUserToken(t, CreateTokenRequest{})
	if dto.McpAccess != "none" || dto.McpServerIDs == nil || len(dto.McpServerIDs) != 0 || dto.McpEffectiveServers == nil || len(dto.McpEffectiveServers) != 0 {
		t.Fatalf("default dto = %q %#v %#v", dto.McpAccess, dto.McpServerIDs, dto.McpEffectiveServers)
	}
	// A record stored before the column existed (empty value) reads as none.
	rec := store.TokenRecord{ID: "tok_legacy", UserID: "usr_pdirect", Name: "legacy", Status: store.TokenStatusActive, Scopes: `["gateway:use"]`, SecretHash: "h", CreatedAt: m.e.now, UpdatedAt: m.e.now}
	if err := m.s.tokens.CreatePlainToken(m.ctx, rec, "legacy-secret"); err != nil {
		t.Fatal(err)
	}
	list, err := m.s.ListTokens(m.ctx, token("usr_pdirect"))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range list.Data {
		if d.ID == "tok_legacy" && (d.McpAccess != "none" || len(d.McpEffectiveServers) != 0) {
			t.Fatalf("legacy token = %q %v", d.McpAccess, d.McpEffectiveServers)
		}
	}
	// all shows the whole grant.
	upd, err := m.s.UpdateToken(m.ctx, token("usr_pdirect"), dto.ID, UpdateTokenRequest{McpAccess: sp("all")})
	if err != nil || upd.McpAccess != "all" || !slices.Equal(refSlugs(upd.McpEffectiveServers), []string{"srv-a", "srv-b"}) {
		t.Fatalf("all = %+v, %v", upd, err)
	}
}

func TestTokenMcpSelectedIntersectsGrant(t *testing.T) {
	m := newMcpFixture(t)
	a, b := m.grantTwo(t)
	owner := token("usr_pdirect")
	dto := m.newUserToken(t, CreateTokenRequest{McpAccess: sp("selected"), McpServerIDs: ssp(b.ID)})
	if !slices.Equal(refSlugs(dto.McpEffectiveServers), []string{"srv-b"}) || !slices.Equal(dto.McpServerIDs, []string{b.ID}) {
		t.Fatalf("selected dto = %+v", dto)
	}
	m.changes.take()
	// Unlink b's group: effective empties, the selection stays listed.
	if err := m.s.routes.RemoveResourceGroupMcpServer(m.ctx, m.rgLinked.ID, b.ID); err != nil {
		t.Fatal(err)
	}
	upd, err := m.s.UpdateToken(m.ctx, owner, dto.ID, UpdateTokenRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(upd.McpEffectiveServers) != 0 || !slices.Equal(upd.McpServerIDs, []string{b.ID}) || upd.McpAccess != "selected" {
		t.Fatalf("after unlink = %+v", upd)
	}
	if ch := m.changes.take(); len(ch) != 0 {
		t.Fatalf("an unrelated update fired %+v", ch)
	}
	// Changing the selection fires the hook for the token.
	upd, err = m.s.UpdateToken(m.ctx, owner, dto.ID, UpdateTokenRequest{McpServerIDs: ssp(a.ID)})
	if err != nil || !slices.Equal(refSlugs(upd.McpEffectiveServers), []string{"srv-a"}) {
		t.Fatalf("reselect = %+v, %v", upd, err)
	}
	if ch := m.changes.take(); len(ch) != 1 || !slices.Equal(ch[0].TokenIDs, []string{dto.ID}) {
		t.Fatalf("hook = %+v", ch)
	}
	// nil keeps the selection; access none empties effective but keeps ids.
	upd, err = m.s.UpdateToken(m.ctx, owner, dto.ID, UpdateTokenRequest{McpAccess: sp("none")})
	if err != nil || len(upd.McpEffectiveServers) != 0 || !slices.Equal(upd.McpServerIDs, []string{a.ID}) {
		t.Fatalf("none = %+v, %v", upd, err)
	}
	if ch := m.changes.take(); len(ch) != 1 {
		t.Fatalf("access change hook = %+v", ch)
	}
}

func TestTokenMcpSelectingUngrantedIsRefused(t *testing.T) {
	m := newMcpFixture(t)
	m.grantTwo(t)
	c := m.create(t, "srv-c", mcpconf.KindImages, nil) // enabled, not linked anywhere
	owner := token("usr_pdirect")
	_, err := m.s.CreateToken(m.ctx, owner, CreateTokenRequest{Name: "x", Scopes: []string{"gateway:use"}, McpAccess: sp("selected"), McpServerIDs: ssp(c.ID)})
	if !errors.Is(err, ErrTokenMcpServerNotGranted) {
		t.Fatalf("create ungranted = %v", err)
	}
	if _, err := m.s.CreateToken(m.ctx, owner, CreateTokenRequest{Name: "x", Scopes: []string{"gateway:use"}, McpServerIDs: ssp("mcp_nonexistent")}); !errors.Is(err, ErrTokenMcpServerNotGranted) {
		t.Fatalf("create unknown id = %v", err)
	}
	if list, _ := m.s.ListTokens(m.ctx, owner); len(list.Data) != 1 {
		t.Fatalf("a refused create left a token behind: %d rows", len(list.Data))
	}
	dto := m.newUserToken(t, CreateTokenRequest{})
	if _, err := m.s.UpdateToken(m.ctx, owner, dto.ID, UpdateTokenRequest{McpAccess: sp("selected"), McpServerIDs: ssp(c.ID)}); !errors.Is(err, ErrTokenMcpServerNotGranted) {
		t.Fatalf("update ungranted = %v", err)
	}
	if _, err := m.s.UpdateToken(m.ctx, owner, dto.ID, UpdateTokenRequest{McpAccess: sp("some")}); !errors.Is(err, ErrTokenMcpAccessInvalid) {
		t.Fatalf("access some = %v", err)
	}
	// A refused update wrote nothing, not even the other fields of the request.
	name := "renamed"
	if _, err := m.s.UpdateToken(m.ctx, owner, dto.ID, UpdateTokenRequest{Name: &name, McpAccess: sp("some")}); !errors.Is(err, ErrTokenMcpAccessInvalid) {
		t.Fatal(err)
	}
	rec, _ := m.s.tokens.TokenByID(m.ctx, dto.ID)
	if rec.Name == "renamed" || rec.McpAccess != "" && rec.McpAccess != "none" {
		t.Fatalf("refused update persisted: %+v", rec)
	}
	// A user cannot select a server only another principal is granted.
	if _, err := m.s.CreateToken(m.ctx, token("usr_punlink"), CreateTokenRequest{Name: "y", Scopes: []string{"gateway:use"}, McpServerIDs: ssp(m.grantedID(t))}); !errors.Is(err, ErrTokenMcpServerNotGranted) {
		t.Fatalf("foreign grant = %v", err)
	}
}

func (m *mcpFixture) grantedID(t *testing.T) string {
	t.Helper()
	g, err := m.s.McpGrantedServers(m.ctx, token("usr_pdirect"))
	if err != nil || len(g) == 0 {
		t.Fatalf("granted = %v, %v", g, err)
	}
	return g[0].ID
}

func (m *mcpFixture) ensureService(t *testing.T) {
	t.Helper()
	err := m.s.routes.CreateService(m.ctx, routing.Service{ID: "svc_linked", Name: "Linked", Status: routing.ServerStatusActive, SystemGroupID: m.f.sg.ID, CreatedAt: m.e.now, UpdatedAt: m.e.now})
	if err != nil {
		t.Fatal(err)
	}
}

func TestServiceTokenMcpAccess(t *testing.T) {
	m := newMcpFixture(t)
	a, _ := m.grantTwo(t)
	m.ensureService(t) // svc_linked is granted only through its direct service provision
	sys := m.f.system
	resp, err := m.s.CreateServiceToken(m.ctx, sys, "svc_linked", CreateServiceTokenRequest{Name: "st"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Token.McpAccess != "none" || len(resp.Token.McpEffectiveServers) != 0 || resp.Token.McpServerIDs == nil {
		t.Fatalf("default = %+v", resp.Token)
	}
	upd, err := m.s.UpdateServiceToken(m.ctx, sys, "svc_linked", resp.Token.ID, UpdateServiceTokenRequest{McpAccess: sp("selected"), McpServerIDs: ssp(a.ID)})
	if err != nil || !slices.Equal(refSlugs(upd.McpEffectiveServers), []string{"srv-a"}) {
		t.Fatalf("selected = %+v, %v", upd, err)
	}
	if ch := m.changes.take(); len(ch) == 0 || !slices.Equal(ch[len(ch)-1].TokenIDs, []string{resp.Token.ID}) {
		t.Fatalf("hook = %+v", ch)
	}
	// Refused: not granted to the service (a user-only grant does not count), bad access.
	other := m.create(t, "srv-other", mcpconf.KindImages, nil)
	if err := m.s.routes.SetResourceGroupMcpServer(m.ctx, m.rgOther.ID, other.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.s.UpdateServiceToken(m.ctx, sys, "svc_linked", resp.Token.ID, UpdateServiceTokenRequest{McpServerIDs: ssp(other.ID)}); !errors.Is(err, ErrTokenMcpServerNotGranted) {
		t.Fatalf("ungranted = %v", err)
	}
	if _, err := m.s.CreateServiceToken(m.ctx, sys, "svc_linked", CreateServiceTokenRequest{Name: "bad", McpAccess: sp("x")}); !errors.Is(err, ErrTokenMcpAccessInvalid) {
		t.Fatalf("bad access = %v", err)
	}
	created, err := m.s.CreateServiceToken(m.ctx, sys, "svc_linked", CreateServiceTokenRequest{Name: "st2", McpAccess: sp("all")})
	if err != nil || !slices.Equal(refSlugs(created.Token.McpEffectiveServers), []string{"srv-a", "srv-b"}) {
		t.Fatalf("create all = %+v, %v", created.Token, err)
	}
	list, err := m.s.ListServiceTokens(m.ctx, sys, "svc_linked")
	if err != nil || len(list) != 2 {
		t.Fatal(list, err)
	}
	picker, err := m.s.ServiceMcpServers(m.ctx, sys, "svc_linked")
	if err != nil || !slices.Equal(refSlugs(picker), []string{"srv-a", "srv-b"}) {
		t.Fatalf("picker = %+v, %v", picker, err)
	}
	if _, err := m.s.ServiceMcpServers(m.ctx, m.f.stranger, "svc_linked"); !errors.Is(err, ErrServiceNotFound) {
		t.Fatalf("stranger picker = %v", err)
	}
}

type failingTokenSelection struct{ TokenRepository }

func (failingTokenSelection) TokenMcpServers(context.Context, string) ([]string, error) {
	return nil, errMcpStore
}

func TestMcpEffectiveServersStoreErrorFailsClosed(t *testing.T) {
	m := newMcpFixture(t)
	m.grantTwo(t)
	p := auth.Token{ID: "tok_x", UserID: "usr_pdirect", McpAccess: auth.McpAccessSelected}
	m.s.tokens = failingTokenSelection{TokenRepository: m.s.tokens}
	got, err := m.s.McpEffectiveServers(m.ctx, p, false)
	if !errors.Is(err, errMcpStore) || got != nil {
		t.Fatalf("selection failure = %v, %v", got, err)
	}
	m.s.routes = failingMcpLinks{Store: m.s.routes}
	for _, access := range []string{auth.McpAccessAll, auth.McpAccessSelected} {
		p.McpAccess = access
		if got, err := m.s.McpEffectiveServers(m.ctx, p, false); !errors.Is(err, errMcpStore) || got != nil {
			t.Fatalf("%s with failing grant = %v, %v", access, got, err)
		}
	}
	if got, err := m.s.McpEffectiveServers(m.ctx, p, true); !errors.Is(err, errMcpStore) || got != nil {
		t.Fatalf("fullGrant with failing grant = %v, %v", got, err)
	}
}

func TestMcpEffectiveServersIsLive(t *testing.T) {
	m := newMcpFixture(t)
	a, b := m.grantTwo(t)
	live := m.newUserToken(t, CreateTokenRequest{McpAccess: sp("selected"), McpServerIDs: ssp(a.ID, b.ID)})
	p := auth.Token{ID: live.ID, UserID: "usr_pdirect", McpAccess: auth.McpAccessSelected}
	first, err := m.s.McpEffectiveServers(m.ctx, p, false)
	if err != nil || !slices.Equal(slugsOf(first), []string{"srv-a", "srv-b"}) {
		t.Fatalf("first = %v, %v", slugsOf(first), err)
	}
	off := false
	if _, err := m.s.UpdateMcpServer(m.ctx, m.f.owner, b.ID, McpServerRequest{Enabled: &off}); err != nil {
		t.Fatal(err)
	}
	second, err := m.s.McpEffectiveServers(m.ctx, p, false)
	if err != nil || !slices.Equal(slugsOf(second), []string{"srv-a"}) {
		t.Fatalf("second = %v, %v", slugsOf(second), err)
	}
	if none, _ := m.s.McpEffectiveServers(m.ctx, auth.Token{ID: live.ID, UserID: "usr_pdirect"}, false); len(none) != 0 || none == nil {
		t.Fatalf("none = %#v", none)
	}
	if full, _ := m.s.McpEffectiveServers(m.ctx, auth.Token{UserID: "usr_pdirect"}, true); !slices.Equal(slugsOf(full), []string{"srv-a"}) {
		t.Fatalf("fullGrant = %v", slugsOf(full))
	}
}

func TestTokenMcpCallsService(t *testing.T) {
	m := newMcpFixture(t)
	m.grantTwo(t)
	owner := token("usr_pdirect")
	tok := m.newUserToken(t, CreateTokenRequest{})
	for i, id := range []string{"c1", "c2", "c3"} {
		if err := m.s.routes.InsertMcpToolCall(m.ctx, routing.McpToolCall{ID: id, At: m.e.now.Add(durMin(i)), ServerID: "x", ServerSlug: "a", Tool: "t", TokenID: tok.ID, Outcome: "ok"}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := m.s.TokenMcpCalls(m.ctx, owner, tok.ID, 0)
	if err != nil || len(got) != 3 || got[0].ID != "c3" {
		t.Fatalf("calls = %+v, %v", got, err)
	}
	if got, _ := m.s.TokenMcpCalls(m.ctx, owner, tok.ID, 2); len(got) != 2 {
		t.Fatalf("limit 2 = %d", len(got))
	}
	for _, p := range []auth.Token{token("usr_punlink"), m.f.stranger} {
		if _, err := m.s.TokenMcpCalls(m.ctx, p, tok.ID, 0); !errors.Is(err, ErrTokenNotFound) {
			t.Fatalf("foreign = %v", err)
		}
	}
	if _, err := m.s.TokenMcpCalls(m.ctx, owner, "tok_missing", 0); !errors.Is(err, ErrTokenNotFound) {
		t.Fatalf("missing = %v", err)
	}
	if _, err := m.s.TokenMcpCalls(m.ctx, owner, ChatSessionTokenID, 0); !errors.Is(err, ErrTokenNotFound) {
		t.Fatalf("chat = %v", err)
	}
}

func durMin(i int) time.Duration { return time.Duration(i) * time.Minute }

func TestTokenMcpLapsedSelectionSurvivesWriteBack(t *testing.T) {
	m := newMcpFixture(t)
	a, b := m.grantTwo(t)
	c := m.create(t, "srv-c", mcpconf.KindImages, nil) // never granted
	owner := token("usr_pdirect")
	tok := m.newUserToken(t, CreateTokenRequest{McpAccess: sp("selected"), McpServerIDs: ssp(b.ID)})
	if err := m.s.routes.RemoveResourceGroupMcpServer(m.ctx, m.rgLinked.ID, b.ID); err != nil {
		t.Fatal(err)
	}
	name := "renamed"
	upd, err := m.s.UpdateToken(m.ctx, owner, tok.ID, UpdateTokenRequest{Name: &name, McpServerIDs: ssp(b.ID)})
	if err != nil || upd.Name != "renamed" || !slices.Equal(upd.McpServerIDs, []string{b.ID}) || len(upd.McpEffectiveServers) != 0 {
		t.Fatalf("write-back of a lapsed selection = %+v, %v", upd, err)
	}
	// Adding a new id still needs the grant; adding a granted one works.
	if _, err := m.s.UpdateToken(m.ctx, owner, tok.ID, UpdateTokenRequest{McpServerIDs: ssp(b.ID, c.ID)}); !errors.Is(err, ErrTokenMcpServerNotGranted) {
		t.Fatalf("new ungranted id = %v", err)
	}
	if upd, err = m.s.UpdateToken(m.ctx, owner, tok.ID, UpdateTokenRequest{McpServerIDs: ssp(a.ID, b.ID)}); err != nil || !slices.Equal(refSlugs(upd.McpEffectiveServers), []string{"srv-a"}) {
		t.Fatalf("add granted = %+v, %v", upd, err)
	}

	// Same for a service token.
	m.ensureService(t)
	sys := m.f.system
	if err := m.s.routes.SetResourceGroupMcpServer(m.ctx, m.rgLinked.ID, b.ID); err != nil {
		t.Fatal(err)
	}
	resp, err := m.s.CreateServiceToken(m.ctx, sys, "svc_linked", CreateServiceTokenRequest{Name: "st", McpAccess: sp("selected"), McpServerIDs: ssp(b.ID)})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.s.routes.RemoveResourceGroupMcpServer(m.ctx, m.rgLinked.ID, b.ID); err != nil {
		t.Fatal(err)
	}
	sname := "st-renamed"
	if _, err := m.s.UpdateServiceToken(m.ctx, sys, "svc_linked", resp.Token.ID, UpdateServiceTokenRequest{Name: &sname, McpServerIDs: ssp(b.ID)}); err != nil {
		t.Fatalf("service write-back = %v", err)
	}
	if _, err := m.s.UpdateServiceToken(m.ctx, sys, "svc_linked", resp.Token.ID, UpdateServiceTokenRequest{McpServerIDs: ssp(b.ID, c.ID)}); !errors.Is(err, ErrTokenMcpServerNotGranted) {
		t.Fatalf("service new ungranted = %v", err)
	}
}

type failingReplace struct{ TokenRepository }

func (failingReplace) ReplaceTokenMcpServers(context.Context, string, []string) error {
	return errMcpStore
}

func TestTokenCreateCompensatesFailedSelection(t *testing.T) {
	m := newMcpFixture(t)
	a, _ := m.grantTwo(t)
	m.ensureService(t)
	real := m.s.tokens
	m.s.tokens = failingReplace{TokenRepository: real}
	owner := token("usr_pdirect")
	req := CreateTokenRequest{Name: "orphan", Scopes: []string{"gateway:use"}, McpAccess: sp("selected"), McpServerIDs: ssp(a.ID)}
	if _, err := m.s.CreateToken(m.ctx, owner, req); !errors.Is(err, errMcpStore) {
		t.Fatalf("create = %v", err)
	}
	if _, err := m.s.CreateServiceToken(m.ctx, m.f.system, "svc_linked", CreateServiceTokenRequest{Name: "orphan", McpAccess: sp("selected"), McpServerIDs: ssp(a.ID)}); !errors.Is(err, errMcpStore) {
		t.Fatalf("service create = %v", err)
	}
	m.s.tokens = real
	if list, _ := m.s.ListTokens(m.ctx, owner); len(list.Data) != 1 { // the chat row only
		t.Fatalf("orphan user token left: %d rows", len(list.Data))
	}
	if list, _ := m.s.ListServiceTokens(m.ctx, m.f.system, "svc_linked"); len(list) != 0 {
		t.Fatalf("orphan service token left: %d", len(list))
	}
	// The same name can be used again.
	if _, err := m.s.CreateToken(m.ctx, owner, req); err != nil {
		t.Fatalf("retry = %v", err)
	}
}

func TestTokenReadFailsOnSelectionStoreError(t *testing.T) {
	m := newMcpFixture(t)
	m.grantTwo(t)
	owner := token("usr_pdirect")
	tok := m.newUserToken(t, CreateTokenRequest{})
	m.s.tokens = failingTokenSelection{TokenRepository: m.s.tokens}
	if _, err := m.s.ListTokens(m.ctx, owner); !errors.Is(err, errMcpStore) {
		t.Fatalf("list = %v", err)
	}
	if _, err := m.s.RotateToken(m.ctx, owner, tok.ID, RotateTokenRequest{}); !errors.Is(err, errMcpStore) {
		t.Fatalf("rotate = %v", err)
	}
}

type failingCalls struct{ routing.Store }

func (failingCalls) McpToolCallsByToken(context.Context, string, int) ([]routing.McpToolCall, error) {
	return nil, errMcpStore
}

func TestTokenMcpCallsStoreErrorIsNotNotFound(t *testing.T) {
	m := newMcpFixture(t)
	owner := token("usr_pdirect")
	tok := m.newUserToken(t, CreateTokenRequest{})
	m.s.routes = failingCalls{Store: m.s.routes}
	if _, err := m.s.TokenMcpCalls(m.ctx, owner, tok.ID, 0); !errors.Is(err, errMcpStore) || errors.Is(err, ErrTokenNotFound) {
		t.Fatalf("calls read failure = %v", err)
	}
}

// TestInferenceBearerCannotWidenMcpAccess: MCP access decides which servers
// (per-user ones included, acting with the user's stored credentials) a token
// reaches, so widening it is a management action. An inference-only bearer
// can neither widen its own token, nor a sibling, nor mint a wider one, nor
// set a hosted web search server; narrowing stays open to it. A portal
// session (no token id) and an admin-scope bearer may widen.
func TestInferenceBearerCannotWidenMcpAccess(t *testing.T) {
	m := newMcpFixture(t)
	a, b := m.grantTwo(t)
	ws := m.create(t, "web", mcpconf.KindWebSearch, webSettings(""))
	if err := m.s.routes.SetResourceGroupMcpServer(m.ctx, m.rgLinked.ID, ws.ID); err != nil {
		t.Fatal(err)
	}
	session := token("usr_pdirect")
	self := m.newUserToken(t, CreateTokenRequest{Name: "self"})
	sibling := m.newUserToken(t, CreateTokenRequest{Name: "sibling", McpAccess: sp("selected"), McpServerIDs: ssp(a.ID)})
	bearer := auth.Token{ID: self.ID, UserID: "usr_pdirect", Scopes: []string{"gateway:use"}}

	widen := []struct {
		name string
		id   string
		req  UpdateTokenRequest
	}{
		{"self none to all", self.ID, UpdateTokenRequest{McpAccess: sp("all")}},
		{"self none to selected", self.ID, UpdateTokenRequest{McpAccess: sp("selected"), McpServerIDs: ssp(a.ID)}},
		{"self adds ids", self.ID, UpdateTokenRequest{McpServerIDs: ssp(a.ID)}},
		{"self hosted web search", self.ID, UpdateTokenRequest{HostedWebSearchServerID: sp(ws.ID)}},
		{"sibling selected to all", sibling.ID, UpdateTokenRequest{McpAccess: sp("all")}},
		{"sibling adds an id", sibling.ID, UpdateTokenRequest{McpServerIDs: ssp(a.ID, b.ID)}},
	}
	for _, tc := range widen {
		if _, err := m.s.UpdateToken(m.ctx, bearer, tc.id, tc.req); !errors.Is(err, ErrPrincipalForbidden) {
			t.Errorf("%s: err = %v, want ErrPrincipalForbidden", tc.name, err)
		}
	}
	for _, id := range []string{self.ID, sibling.ID} {
		rec, _ := m.s.tokens.TokenByID(m.ctx, id)
		want := map[string]string{self.ID: "", sibling.ID: "selected"}[id]
		if rec.McpAccess != want && !(want == "" && rec.McpAccess == "none") || rec.HostedWebSearchServerID != "" {
			t.Fatalf("a refused widening persisted on %s: %+v", id, rec)
		}
		if ids, _ := m.s.tokens.TokenMcpServers(m.ctx, id); id == sibling.ID && !slices.Equal(ids, []string{a.ID}) {
			t.Fatalf("sibling selection = %v", ids)
		}
	}
	for _, req := range []CreateTokenRequest{
		{Name: "minted-all", Scopes: []string{"gateway:use"}, McpAccess: sp("all")},
		{Name: "minted-sel", Scopes: []string{"gateway:use"}, McpAccess: sp("selected"), McpServerIDs: ssp(a.ID)},
		{Name: "minted-ws", Scopes: []string{"gateway:use"}, HostedWebSearchServerID: sp(ws.ID)},
	} {
		if _, err := m.s.CreateToken(m.ctx, bearer, req); !errors.Is(err, ErrPrincipalForbidden) {
			t.Errorf("create %s: err = %v, want ErrPrincipalForbidden", req.Name, err)
		}
	}
	// Writing the DTO back unchanged, narrowing and a plain create stay open.
	if _, err := m.s.UpdateToken(m.ctx, bearer, sibling.ID, UpdateTokenRequest{McpAccess: sp("selected"), McpServerIDs: ssp(a.ID)}); err != nil {
		t.Fatalf("unchanged write-back: %v", err)
	}
	if _, err := m.s.UpdateToken(m.ctx, bearer, sibling.ID, UpdateTokenRequest{McpServerIDs: ssp()}); err != nil {
		t.Fatalf("narrowing the selection: %v", err)
	}
	if _, err := m.s.UpdateToken(m.ctx, bearer, sibling.ID, UpdateTokenRequest{McpAccess: sp("none")}); err != nil {
		t.Fatalf("narrowing to none: %v", err)
	}
	if _, err := m.s.CreateToken(m.ctx, bearer, CreateTokenRequest{Name: "plain", Scopes: []string{"gateway:use"}, McpAccess: sp("none")}); err != nil {
		t.Fatalf("plain create: %v", err)
	}
	// A session and an admin-scope bearer may widen.
	if _, err := m.s.UpdateToken(m.ctx, session, self.ID, UpdateTokenRequest{McpAccess: sp("all"), HostedWebSearchServerID: sp(ws.ID)}); err != nil {
		t.Fatalf("session widening: %v", err)
	}
	admin := auth.Token{ID: sibling.ID, UserID: "usr_pdirect", Scopes: []string{"gateway:use", "admin"}}
	if _, err := m.s.UpdateToken(m.ctx, admin, sibling.ID, UpdateTokenRequest{McpAccess: sp("all")}); err != nil {
		t.Fatalf("admin bearer widening: %v", err)
	}
	// An all token narrowed to selected stays open (selected is a subset).
	if _, err := m.s.UpdateToken(m.ctx, bearer, self.ID, UpdateTokenRequest{McpAccess: sp("selected"), HostedWebSearchServerID: sp("")}); err != nil {
		t.Fatalf("all to selected: %v", err)
	}
}

// TestInferenceBearerCannotWidenServiceTokenMcpAccess: the same rule for
// service tokens.
func TestInferenceBearerCannotWidenServiceTokenMcpAccess(t *testing.T) {
	m := newMcpFixture(t)
	a, _ := m.grantTwo(t)
	m.ensureService(t)
	sys := m.f.system
	resp, err := m.s.CreateServiceToken(m.ctx, sys, "svc_linked", CreateServiceTokenRequest{Name: "st"})
	if err != nil {
		t.Fatal(err)
	}
	bearer := sys
	bearer.ID = "tok_sys_bearer"
	bearer.Scopes = []string{"gateway:use", "system"}
	if _, err := m.s.UpdateServiceToken(m.ctx, bearer, "svc_linked", resp.Token.ID, UpdateServiceTokenRequest{McpAccess: sp("all")}); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("update widening = %v, want ErrPrincipalForbidden", err)
	}
	if _, err := m.s.UpdateServiceToken(m.ctx, bearer, "svc_linked", resp.Token.ID, UpdateServiceTokenRequest{McpServerIDs: ssp(a.ID)}); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("update adding ids = %v, want ErrPrincipalForbidden", err)
	}
	if _, err := m.s.CreateServiceToken(m.ctx, bearer, "svc_linked", CreateServiceTokenRequest{Name: "st2", McpAccess: sp("all")}); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("create widening = %v, want ErrPrincipalForbidden", err)
	}
	if _, err := m.s.UpdateServiceToken(m.ctx, sys, "svc_linked", resp.Token.ID, UpdateServiceTokenRequest{McpAccess: sp("all")}); err != nil {
		t.Fatalf("session widening: %v", err)
	}
	if _, err := m.s.UpdateServiceToken(m.ctx, bearer, "svc_linked", resp.Token.ID, UpdateServiceTokenRequest{McpAccess: sp("none")}); err != nil {
		t.Fatalf("narrowing: %v", err)
	}
}

// TestTokenDTOSkipsMcpReadsWhileModuleOff: with the MCP module off nothing is
// reachable, so the token DTO shows an empty effective set and an inactive
// hosted web search without reading the grant, and a failing grant read
// cannot fail the token list. The stored selection is still read and shown,
// so a client writing the DTO back keeps it.
func TestTokenDTOSkipsMcpReadsWhileModuleOff(t *testing.T) {
	m := newMcpFixture(t)
	a, _ := m.grantTwo(t)
	ws := m.create(t, "web", mcpconf.KindWebSearch, webSettings(""))
	if err := m.s.routes.SetResourceGroupMcpServer(m.ctx, m.rgLinked.ID, ws.ID); err != nil {
		t.Fatal(err)
	}
	dto := m.newUserToken(t, CreateTokenRequest{McpAccess: sp("selected"), McpServerIDs: ssp(a.ID), HostedWebSearchServerID: sp(ws.ID)})
	if len(dto.McpEffectiveServers) != 1 || !dto.HostedWebSearchActive {
		t.Fatalf("module on: %+v", dto)
	}
	setMcpModule(t, m.s, false)
	m.s.invalidateMcpModule()
	list, err := m.s.ListTokens(m.ctx, token("usr_pdirect"))
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(list.Data, func(d TokenDTO) bool { return d.ID == dto.ID })
	if i < 0 {
		t.Fatalf("token missing from %+v", list.Data)
	}
	got := list.Data[i]
	if got.McpAccess != "selected" || !slices.Equal(got.McpServerIDs, []string{a.ID}) || got.McpEffectiveServers == nil ||
		len(got.McpEffectiveServers) != 0 || got.HostedWebSearchActive || got.HostedWebSearchServerID != ws.ID {
		t.Fatalf("module off: access %q ids %v effective %v hosted %v/%q", got.McpAccess, got.McpServerIDs, got.McpEffectiveServers, got.HostedWebSearchActive, got.HostedWebSearchServerID)
	}
}

// countingMcpReads counts the per-id and the list reads of MCP servers.
type countingMcpReads struct {
	routing.Store
	byID, lists int
}

func (c *countingMcpReads) McpServer(ctx context.Context, id string) (routing.McpServer, error) {
	c.byID++
	return c.Store.McpServer(ctx, id)
}

func (c *countingMcpReads) McpServers(ctx context.Context) ([]routing.McpServer, error) {
	c.lists++
	return c.Store.McpServers(ctx)
}

// TestMcpGrantedServersReadsServersOnce: the granted set (on the hot path of
// every /mcp request and re-check) reads the server rows in one list read,
// not one read per linked server; disabled and unlinked servers stay out.
func TestMcpGrantedServersReadsServersOnce(t *testing.T) {
	m := newMcpFixture(t)
	m.grantTwo(t)
	off := m.create(t, "srv-off", mcpconf.KindImages, nil)
	if err := m.s.routes.SetResourceGroupMcpServer(m.ctx, m.rgLinked.ID, off.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.s.UpdateMcpServer(m.ctx, m.f.system, off.ID, McpServerRequest{Enabled: ptr(false)}); err != nil {
		t.Fatal(err)
	}
	m.create(t, "srv-unlinked", mcpconf.KindImages, nil)
	reads := &countingMcpReads{Store: m.s.routes}
	m.s.routes = reads
	got, err := m.s.McpGrantedServers(m.ctx, token("usr_pdirect"))
	if err != nil || !slices.Equal(slugsOf(got), []string{"srv-a", "srv-b"}) {
		t.Fatalf("granted = %v, %v", slugsOf(got), err)
	}
	if reads.byID != 0 || reads.lists != 1 {
		t.Fatalf("reads: %d by id, %d lists; want one list read", reads.byID, reads.lists)
	}
}
