// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"errors"
	"testing"
)

// TestCodexSearchModeValidation pins the per-token Codex web search mode on user
// and service tokens: it defaults to auto, only auto, gateway, vendor and off
// are accepted, nil keeps the stored value on update and "" returns it to auto.
func TestCodexSearchModeValidation(t *testing.T) {
	m := newMcpFixture(t)
	owner := token("usr_pdirect")

	if dto := m.newUserToken(t, CreateTokenRequest{}); dto.CodexSearchMode != "auto" {
		t.Fatalf("default mode = %q, want auto", dto.CodexSearchMode)
	}
	for _, v := range []string{"bogus", "OFF", "mapping:x"} {
		if _, err := m.s.CreateToken(m.ctx, owner, CreateTokenRequest{Name: "n-" + v, Scopes: []string{"gateway:use"}, CodexSearchMode: sp(v)}); !errors.Is(err, ErrTokenCodexSearchModeInvalid) {
			t.Errorf("create %q = %v, want ErrTokenCodexSearchModeInvalid", v, err)
		}
	}
	for v, want := range map[string]string{"": "auto", "auto": "auto", "gateway": "gateway", "vendor": "vendor", "off": "off"} {
		resp, err := m.s.CreateToken(m.ctx, owner, CreateTokenRequest{Name: "ok-" + v, Scopes: []string{"gateway:use"}, CodexSearchMode: sp(v)})
		if err != nil || resp.Token.CodexSearchMode != want {
			t.Errorf("create %q = %q, %v; want %q", v, resp.Token.CodexSearchMode, err, want)
		}
	}

	dto := m.newUserToken(t, CreateTokenRequest{Name: "upd", CodexSearchMode: sp("vendor")})
	if upd, err := m.s.UpdateToken(m.ctx, owner, dto.ID, UpdateTokenRequest{}); err != nil || upd.CodexSearchMode != "vendor" {
		t.Fatalf("keep = %+v, %v", upd, err)
	}
	if _, err := m.s.UpdateToken(m.ctx, owner, dto.ID, UpdateTokenRequest{CodexSearchMode: sp("nope")}); !errors.Is(err, ErrTokenCodexSearchModeInvalid) {
		t.Fatalf("update bogus = %v", err)
	}
	if upd, err := m.s.UpdateToken(m.ctx, owner, dto.ID, UpdateTokenRequest{CodexSearchMode: sp("gateway")}); err != nil || upd.CodexSearchMode != "gateway" {
		t.Fatalf("set gateway = %+v, %v", upd, err)
	}
	if upd, err := m.s.UpdateToken(m.ctx, owner, dto.ID, UpdateTokenRequest{CodexSearchMode: sp("")}); err != nil || upd.CodexSearchMode != "auto" {
		t.Fatalf("clear = %+v, %v", upd, err)
	}

	m.ensureService(t)
	sys := m.f.system
	if _, err := m.s.CreateServiceToken(m.ctx, sys, "svc_linked", CreateServiceTokenRequest{Name: "bad", CodexSearchMode: sp("zzz")}); !errors.Is(err, ErrTokenCodexSearchModeInvalid) {
		t.Fatalf("service create bogus = %v", err)
	}
	st, err := m.s.CreateServiceToken(m.ctx, sys, "svc_linked", CreateServiceTokenRequest{Name: "ok", CodexSearchMode: sp("gateway")})
	if err != nil || st.Token.CodexSearchMode != "gateway" {
		t.Fatalf("service create ok = %+v, %v", st.Token, err)
	}
	if _, err := m.s.UpdateServiceToken(m.ctx, sys, "svc_linked", st.Token.ID, UpdateServiceTokenRequest{CodexSearchMode: sp("zzz")}); !errors.Is(err, ErrTokenCodexSearchModeInvalid) {
		t.Fatalf("service update bogus = %v", err)
	}
	if upd, err := m.s.UpdateServiceToken(m.ctx, sys, "svc_linked", st.Token.ID, UpdateServiceTokenRequest{}); err != nil || upd.CodexSearchMode != "gateway" {
		t.Fatalf("service keep = %+v, %v", upd, err)
	}
	if upd, err := m.s.UpdateServiceToken(m.ctx, sys, "svc_linked", st.Token.ID, UpdateServiceTokenRequest{CodexSearchMode: sp("off")}); err != nil || upd.CodexSearchMode != "off" {
		t.Fatalf("service off = %+v, %v", upd, err)
	}
}
