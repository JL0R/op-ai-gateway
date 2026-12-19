// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"errors"
	"op-ai-gateway/internal/mcpconf"
	"testing"
)

// grantWebSearch creates a web search server linked into rgLinked.
func (m *mcpFixture) grantWebSearch(t *testing.T, slug string) McpServerDTO {
	t.Helper()
	ws := m.create(t, slug, mcpconf.KindWebSearch, webSettings(""))
	if err := m.s.routes.SetResourceGroupMcpServer(m.ctx, m.rgLinked.ID, ws.ID); err != nil {
		t.Fatal(err)
	}
	return ws
}

func TestTokenHostedWebSearchValidation(t *testing.T) {
	m := newMcpFixture(t)
	a, _ := m.grantTwo(t) // images servers
	ws := m.grantWebSearch(t, "ws-1")
	ungranted := m.create(t, "ws-ungranted", mcpconf.KindWebSearch, webSettings(""))
	owner := token("usr_pdirect")
	mk := func(id string) (CreateTokenResponse, error) {
		return m.s.CreateToken(m.ctx, owner, CreateTokenRequest{Name: "n-" + id, Scopes: []string{"gateway:use"}, HostedWebSearchServerID: sp(id)})
	}
	if _, err := mk(ungranted.ID); !errors.Is(err, ErrTokenMcpServerNotGranted) {
		t.Fatalf("create ungranted = %v", err)
	}
	if _, err := mk("srv_unknown"); !errors.Is(err, ErrTokenMcpServerNotGranted) {
		t.Fatalf("create unknown = %v", err)
	}
	if _, err := mk(a.ID); !errors.Is(err, ErrTokenHostedWebSearchKindInvalid) {
		t.Fatalf("create images = %v", err)
	}
	resp, err := mk(ws.ID)
	if err != nil || resp.Token.HostedWebSearchServerID != ws.ID || !resp.Token.HostedWebSearchActive {
		t.Fatalf("create ok = %+v, %v", resp.Token, err)
	}
	id := resp.Token.ID
	if _, err := m.s.UpdateToken(m.ctx, owner, id, UpdateTokenRequest{HostedWebSearchServerID: sp(ungranted.ID)}); !errors.Is(err, ErrTokenMcpServerNotGranted) {
		t.Fatalf("update ungranted = %v", err)
	}
	if _, err := m.s.UpdateToken(m.ctx, owner, id, UpdateTokenRequest{HostedWebSearchServerID: sp(a.ID)}); !errors.Is(err, ErrTokenHostedWebSearchKindInvalid) {
		t.Fatalf("update images = %v", err)
	}
	// nil keeps, "" clears.
	if upd, err := m.s.UpdateToken(m.ctx, owner, id, UpdateTokenRequest{}); err != nil || upd.HostedWebSearchServerID != ws.ID {
		t.Fatalf("keep = %+v, %v", upd, err)
	}
	if upd, err := m.s.UpdateToken(m.ctx, owner, id, UpdateTokenRequest{HostedWebSearchServerID: sp("")}); err != nil || upd.HostedWebSearchServerID != "" || upd.HostedWebSearchActive {
		t.Fatalf("clear = %+v, %v", upd, err)
	}

	// Service tokens: same rules against the service's grant.
	m.ensureService(t)
	sys := m.f.system
	if _, err := m.s.CreateServiceToken(m.ctx, sys, "svc_linked", CreateServiceTokenRequest{Name: "bad", HostedWebSearchServerID: sp(a.ID)}); !errors.Is(err, ErrTokenHostedWebSearchKindInvalid) {
		t.Fatalf("service create images = %v", err)
	}
	if _, err := m.s.CreateServiceToken(m.ctx, sys, "svc_linked", CreateServiceTokenRequest{Name: "bad2", HostedWebSearchServerID: sp(ungranted.ID)}); !errors.Is(err, ErrTokenMcpServerNotGranted) {
		t.Fatalf("service create ungranted = %v", err)
	}
	st, err := m.s.CreateServiceToken(m.ctx, sys, "svc_linked", CreateServiceTokenRequest{Name: "ok", HostedWebSearchServerID: sp(ws.ID)})
	if err != nil || st.Token.HostedWebSearchServerID != ws.ID || !st.Token.HostedWebSearchActive {
		t.Fatalf("service create ok = %+v, %v", st.Token, err)
	}
	if _, err := m.s.UpdateServiceToken(m.ctx, sys, "svc_linked", st.Token.ID, UpdateServiceTokenRequest{HostedWebSearchServerID: sp(a.ID)}); !errors.Is(err, ErrTokenHostedWebSearchKindInvalid) {
		t.Fatalf("service update images = %v", err)
	}
	if _, err := m.s.UpdateServiceToken(m.ctx, sys, "svc_linked", st.Token.ID, UpdateServiceTokenRequest{HostedWebSearchServerID: sp(ungranted.ID)}); !errors.Is(err, ErrTokenMcpServerNotGranted) {
		t.Fatalf("service update ungranted = %v", err)
	}
	if upd, err := m.s.UpdateServiceToken(m.ctx, sys, "svc_linked", st.Token.ID, UpdateServiceTokenRequest{HostedWebSearchServerID: sp("")}); err != nil || upd.HostedWebSearchServerID != "" {
		t.Fatalf("service clear = %+v, %v", upd, err)
	}
}

func TestTokenHostedWebSearchIndependentOfMcpAccess(t *testing.T) {
	m := newMcpFixture(t)
	ws := m.grantWebSearch(t, "ws-1")
	dto := m.newUserToken(t, CreateTokenRequest{McpAccess: sp("none"), HostedWebSearchServerID: sp(ws.ID)})
	if dto.McpAccess != "none" || dto.HostedWebSearchServerID != ws.ID || !dto.HostedWebSearchActive || len(dto.McpEffectiveServers) != 0 {
		t.Fatalf("dto = %+v", dto)
	}
}

func TestHostedWebSearchActiveFlag(t *testing.T) {
	m := newMcpFixture(t)
	ws := m.grantWebSearch(t, "ws-1")
	owner := token("usr_pdirect")
	tok := m.newUserToken(t, CreateTokenRequest{HostedWebSearchServerID: sp(ws.ID)})
	if !tok.HostedWebSearchActive {
		t.Fatalf("not active: %+v", tok)
	}
	off := false
	if _, err := m.s.UpdateMcpServer(m.ctx, m.f.owner, ws.ID, McpServerRequest{Enabled: &off}); err != nil {
		t.Fatal(err)
	}
	list, err := m.s.ListTokens(m.ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	var got *TokenDTO
	for i := range list.Data {
		if list.Data[i].ID == tok.ID {
			got = &list.Data[i]
		}
	}
	if got == nil || got.HostedWebSearchActive || got.HostedWebSearchServerID != ws.ID {
		t.Fatalf("lapsed dto = %+v", got)
	}
	// A plain rename (and writing the stored id back) never fails on a lapsed setting.
	name := "renamed"
	upd, err := m.s.UpdateToken(m.ctx, owner, tok.ID, UpdateTokenRequest{Name: &name, HostedWebSearchServerID: sp(ws.ID)})
	if err != nil || upd.Name != "renamed" || upd.HostedWebSearchServerID != ws.ID || upd.HostedWebSearchActive {
		t.Fatalf("rename of a lapsed setting = %+v, %v", upd, err)
	}
	// Service token twin.
	m.ensureService(t)
	sys := m.f.system
	on := true
	if _, err := m.s.UpdateMcpServer(m.ctx, m.f.owner, ws.ID, McpServerRequest{Enabled: &on}); err != nil {
		t.Fatal(err)
	}
	st, err := m.s.CreateServiceToken(m.ctx, sys, "svc_linked", CreateServiceTokenRequest{Name: "st", HostedWebSearchServerID: sp(ws.ID)})
	if err != nil || !st.Token.HostedWebSearchActive {
		t.Fatalf("service create = %+v, %v", st.Token, err)
	}
	if _, err := m.s.UpdateMcpServer(m.ctx, m.f.owner, ws.ID, McpServerRequest{Enabled: &off}); err != nil {
		t.Fatal(err)
	}
	sname := "st2"
	su, err := m.s.UpdateServiceToken(m.ctx, sys, "svc_linked", st.Token.ID, UpdateServiceTokenRequest{Name: &sname, HostedWebSearchServerID: sp(ws.ID)})
	if err != nil || su.HostedWebSearchActive || su.HostedWebSearchServerID != ws.ID {
		t.Fatalf("service rename lapsed = %+v, %v", su, err)
	}
}

func TestMcpGrantedServer(t *testing.T) {
	m := newMcpFixture(t)
	ws := m.grantWebSearch(t, "ws-1")
	other := m.create(t, "ws-other", mcpconf.KindWebSearch, webSettings(""))
	p := token("usr_pdirect")
	if srv, err := m.s.McpGrantedServer(m.ctx, p, ws.ID); err != nil || srv.ID != ws.ID {
		t.Fatalf("granted = %+v, %v", srv, err)
	}
	for _, id := range []string{other.ID, "nope", ""} {
		if _, err := m.s.McpGrantedServer(m.ctx, p, id); !errors.Is(err, ErrMcpServerNotFound) {
			t.Fatalf("McpGrantedServer(%q) = %v", id, err)
		}
	}
}
