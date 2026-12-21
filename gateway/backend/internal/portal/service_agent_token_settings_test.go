// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"slices"
	"testing"
)

// agentTokenFixture: the agent template fixture plus two operator templates
// provisioned to usr_pdirect (the token owner), one that is not, and vault
// entries of several owners.
type agentTokenFixture struct {
	*agentTemplateFixture
	owner                      auth.Token
	tplA, tplB, tplOff         AgentTemplateDTO
	ownEntry, foreignEntry     routing.VaultEntry
	sharedLinked, sharedUnlink routing.VaultEntry
}

func newAgentTokenFixture(t *testing.T) *agentTokenFixture {
	t.Helper()
	x := &agentTokenFixture{agentTemplateFixture: newAgentTemplateFixture(t), owner: token("usr_pdirect")}
	x.tplA = x.create(t, x.wlCM, x.input("alpha"))
	x.tplB = x.create(t, x.wlCM, x.input("beta"))
	x.tplOff = x.create(t, x.wlCM, x.input("off"))
	for _, d := range []AgentTemplateDTO{x.tplA, x.tplB} {
		if _, err := x.s.SetAgentTemplateResourceGroups(x.ctx, x.f.system, d.ID, []string{x.rgLinked.ID}); err != nil {
			t.Fatal(err)
		}
	}
	mk := func(id, name string, owner *string) routing.VaultEntry {
		e, err := x.s.routes.CreateVaultEntry(x.ctx, routing.VaultEntry{ID: id, OwnerUserID: owner, Name: name, Kind: routing.VaultKindSecret, Value: "enc:x", Version: 1})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	me, other := "usr_pdirect", "usr_other"
	x.ownEntry = mk("vlt_own", "own", &me)
	x.foreignEntry = mk("vlt_foreign", "foreign", &other)
	x.sharedLinked = mk("vlt_shared_linked", "shared-linked", nil)
	x.sharedUnlink = mk("vlt_shared_unlinked", "shared-unlinked", nil)
	if err := x.s.routes.SetVaultEntryResourceGroups(x.ctx, x.sharedLinked.ID, []string{x.rgLinked.ID}); err != nil {
		t.Fatal(err)
	}
	return x
}

func (x *agentTokenFixture) newToken(t *testing.T, req CreateTokenRequest) TokenDTO {
	t.Helper()
	if req.Name == "" {
		req.Name = "tok"
	}
	req.Scopes = []string{"gateway:use"}
	resp, err := x.s.CreateToken(x.ctx, x.owner, req)
	if err != nil {
		t.Fatalf("CreateToken: %v", err)
	}
	return resp.Token
}

// principalOf is the bearer principal a request with the stored token has.
func (x *agentTokenFixture) principalOf(t *testing.T, id string) auth.Token {
	t.Helper()
	rec, err := x.s.tokens.TokenByID(x.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return x.s.authTokenFromRecord(x.ctx, rec)
}

func (x *agentTokenFixture) usableIDs(t *testing.T, p auth.Token) []string {
	t.Helper()
	list, err := x.s.UsableAgentTemplates(x.ctx, p)
	if err != nil || list == nil {
		t.Fatalf("UsableAgentTemplates = %v, %v", list, err)
	}
	ids := []string{}
	for _, d := range list {
		ids = append(ids, d.ID)
	}
	slices.Sort(ids)
	return ids
}

func TestAgentAccessNarrowsGrant(t *testing.T) {
	x := newAgentTokenFixture(t)
	both := []string{x.tplA.ID, x.tplB.ID}
	slices.Sort(both)

	none := x.newToken(t, CreateTokenRequest{Name: "none"})
	if none.AgentAccess != "none" || len(none.AgentTemplateIDs) != 0 || len(none.VaultEntryIDs) != 0 {
		t.Fatalf("default DTO = %+v", none)
	}
	all := x.newToken(t, CreateTokenRequest{Name: "all", AgentAccess: sp("all")})
	sel := x.newToken(t, CreateTokenRequest{Name: "sel", AgentAccess: sp("selected"), AgentTemplateIDs: ssp(x.tplA.ID)})
	if sel.AgentAccess != "selected" || !slices.Equal(sel.AgentTemplateIDs, []string{x.tplA.ID}) {
		t.Fatalf("selected DTO = %+v", sel)
	}

	// A portal session (no token id) keeps the whole usable set.
	if got := x.usableIDs(t, x.owner); !slices.Equal(got, both) {
		t.Fatalf("session = %v, want %v", got, both)
	}
	if got := x.usableIDs(t, x.principalOf(t, none.ID)); len(got) != 0 {
		t.Fatalf("none = %v, want nothing", got)
	}
	if got := x.usableIDs(t, x.principalOf(t, all.ID)); !slices.Equal(got, both) {
		t.Fatalf("all = %v, want %v", got, both)
	}
	if got := x.usableIDs(t, x.principalOf(t, sel.ID)); !slices.Equal(got, []string{x.tplA.ID}) {
		t.Fatalf("selected = %v, want [alpha]", got)
	}
	// TokenCoversTemplate follows the same narrowing.
	for _, tc := range []struct {
		tok  TokenDTO
		tpl  string
		want bool
	}{
		{none, x.tplA.ID, false},
		{all, x.tplA.ID, true},
		{all, x.tplB.ID, true},
		{all, x.tplOff.ID, false},
		{sel, x.tplA.ID, true},
		{sel, x.tplB.ID, false},
		{sel, "agt_missing", false},
	} {
		if got := x.s.TokenCoversTemplate(x.ctx, x.principalOf(t, tc.tok.ID), tc.tpl); got != tc.want {
			t.Errorf("TokenCoversTemplate(%s, %s) = %v, want %v", tc.tok.AgentAccess, tc.tpl, got, tc.want)
		}
	}
	// The selection is an intersection: a template that stops being usable no
	// longer counts, though the stored selection keeps it.
	if err := x.s.routes.SetTokenAgents(x.ctx, sel.ID, []string{x.tplA.ID, x.tplOff.ID}); err != nil {
		t.Fatal(err)
	}
	if got := x.usableIDs(t, x.principalOf(t, sel.ID)); !slices.Equal(got, []string{x.tplA.ID}) {
		t.Fatalf("selected with an unusable member = %v, want [alpha]", got)
	}
	// Selecting an unusable or unknown template is refused at write time.
	for _, id := range []string{x.tplOff.ID, "agt_missing"} {
		_, err := x.s.UpdateToken(x.ctx, x.owner, all.ID, UpdateTokenRequest{AgentTemplateIDs: ssp(x.tplA.ID, id)})
		if !errors.Is(err, ErrAgentTemplateNotUsable) {
			t.Errorf("select %s = %v, want ErrAgentTemplateNotUsable", id, err)
		}
	}
	if _, err := x.s.UpdateToken(x.ctx, x.owner, sel.ID, UpdateTokenRequest{AgentAccess: sp("bogus")}); !errors.Is(err, ErrTokenAgentAccessInvalid) {
		t.Fatalf("bogus access = %v", err)
	}
	// Narrowing the module off empties every token's set.
	setAgentsModule(t, x.s, false)
	if x.s.TokenCoversTemplate(x.ctx, x.principalOf(t, all.ID), x.tplA.ID) {
		t.Fatal("a token covers a template while the module is off")
	}
}

func TestServiceTokenAgentAccessRefused(t *testing.T) {
	x := newAgentTokenFixture(t)
	x.ensureService(t)
	sys := x.f.system
	for name, req := range map[string]CreateServiceTokenRequest{
		"all":      {Name: "a", AgentAccess: sp("all")},
		"selected": {Name: "b", AgentAccess: sp("selected"), AgentTemplateIDs: ssp(x.tplA.ID)},
		"vault":    {Name: "c", VaultEntryIDs: ssp(x.ownEntry.ID)},
	} {
		if _, err := x.s.CreateServiceToken(x.ctx, sys, "svc_linked", req); !errors.Is(err, ErrAgentServiceNotSupported) {
			t.Errorf("create %s = %v, want ErrAgentServiceNotSupported", name, err)
		}
	}
	resp, err := x.s.CreateServiceToken(x.ctx, sys, "svc_linked", CreateServiceTokenRequest{Name: "ok", AgentAccess: sp("none")})
	if err != nil {
		t.Fatalf("explicit none = %v", err)
	}
	if _, err := x.s.UpdateServiceToken(x.ctx, sys, "svc_linked", resp.Token.ID, UpdateServiceTokenRequest{AgentAccess: sp("all")}); !errors.Is(err, ErrAgentServiceNotSupported) {
		t.Fatalf("update to all = %v, want ErrAgentServiceNotSupported", err)
	}
	// A service principal never starts an agent, whatever its record says.
	if got := x.usableIDs(t, serviceTokenPrincipal("svc_linked")); len(got) != 0 {
		t.Fatalf("service principal = %v, want nothing", got)
	}
}

func TestAgentAccessWideningNeedsSession(t *testing.T) {
	x := newAgentTokenFixture(t)
	self := x.newToken(t, CreateTokenRequest{Name: "self"})
	sibling := x.newToken(t, CreateTokenRequest{Name: "sibling", AgentAccess: sp("selected"), AgentTemplateIDs: ssp(x.tplA.ID), VaultEntryIDs: ssp(x.ownEntry.ID)})
	bearer := auth.Token{ID: self.ID, UserID: "usr_pdirect", Scopes: []string{"gateway:use"}}

	widen := []struct {
		name string
		id   string
		req  UpdateTokenRequest
	}{
		{"self none to all", self.ID, UpdateTokenRequest{AgentAccess: sp("all")}},
		{"self none to selected", self.ID, UpdateTokenRequest{AgentAccess: sp("selected")}},
		{"self adds a template", self.ID, UpdateTokenRequest{AgentTemplateIDs: ssp(x.tplA.ID)}},
		{"self adds an entry", self.ID, UpdateTokenRequest{VaultEntryIDs: ssp(x.ownEntry.ID)}},
		{"sibling selected to all", sibling.ID, UpdateTokenRequest{AgentAccess: sp("all")}},
		{"sibling adds a template", sibling.ID, UpdateTokenRequest{AgentTemplateIDs: ssp(x.tplA.ID, x.tplB.ID)}},
		{"sibling adds an entry", sibling.ID, UpdateTokenRequest{VaultEntryIDs: ssp(x.ownEntry.ID, x.sharedLinked.ID)}},
	}
	for _, tc := range widen {
		if _, err := x.s.UpdateToken(x.ctx, bearer, tc.id, tc.req); !errors.Is(err, ErrPrincipalForbidden) {
			t.Errorf("%s: err = %v, want ErrPrincipalForbidden", tc.name, err)
		}
	}
	if rec, _ := x.s.tokens.TokenByID(x.ctx, self.ID); rec.AgentAccess != "none" && rec.AgentAccess != "" {
		t.Fatalf("a refused widening persisted: %q", rec.AgentAccess)
	}
	if ids, _ := x.s.routes.TokenAgents(x.ctx, sibling.ID); !slices.Equal(ids, []string{x.tplA.ID}) {
		t.Fatalf("sibling selection = %v", ids)
	}
	for _, req := range []CreateTokenRequest{
		{Name: "minted-all", Scopes: []string{"gateway:use"}, AgentAccess: sp("all")},
		{Name: "minted-sel", Scopes: []string{"gateway:use"}, AgentAccess: sp("selected"), AgentTemplateIDs: ssp(x.tplA.ID)},
		{Name: "minted-vault", Scopes: []string{"gateway:use"}, VaultEntryIDs: ssp(x.ownEntry.ID)},
	} {
		if _, err := x.s.CreateToken(x.ctx, bearer, req); !errors.Is(err, ErrPrincipalForbidden) {
			t.Errorf("create %s: err = %v, want ErrPrincipalForbidden", req.Name, err)
		}
	}
	// Writing the DTO back unchanged, narrowing and a plain create stay open.
	if _, err := x.s.UpdateToken(x.ctx, bearer, sibling.ID, UpdateTokenRequest{AgentAccess: sp("selected"), AgentTemplateIDs: ssp(x.tplA.ID), VaultEntryIDs: ssp(x.ownEntry.ID)}); err != nil {
		t.Fatalf("unchanged write-back: %v", err)
	}
	if _, err := x.s.UpdateToken(x.ctx, bearer, sibling.ID, UpdateTokenRequest{AgentTemplateIDs: ssp(), VaultEntryIDs: ssp()}); err != nil {
		t.Fatalf("narrowing the selections: %v", err)
	}
	if _, err := x.s.UpdateToken(x.ctx, bearer, sibling.ID, UpdateTokenRequest{AgentAccess: sp("none")}); err != nil {
		t.Fatalf("narrowing to none: %v", err)
	}
	if _, err := x.s.CreateToken(x.ctx, bearer, CreateTokenRequest{Name: "plain", Scopes: []string{"gateway:use"}, AgentAccess: sp("none")}); err != nil {
		t.Fatalf("plain create: %v", err)
	}
	// A session and an admin-scope bearer may widen.
	if _, err := x.s.UpdateToken(x.ctx, x.owner, self.ID, UpdateTokenRequest{AgentAccess: sp("all")}); err != nil {
		t.Fatalf("session widening: %v", err)
	}
	admin := auth.Token{ID: sibling.ID, UserID: "usr_pdirect", Scopes: []string{"gateway:use", "admin"}}
	if _, err := x.s.UpdateToken(x.ctx, admin, sibling.ID, UpdateTokenRequest{AgentAccess: sp("all")}); err != nil {
		t.Fatalf("admin bearer widening: %v", err)
	}
	// all to selected is a narrowing.
	if _, err := x.s.UpdateToken(x.ctx, bearer, self.ID, UpdateTokenRequest{AgentAccess: sp("selected")}); err != nil {
		t.Fatalf("all to selected: %v", err)
	}
}

func TestTokenVaultEntriesOnlyOwnOrGranted(t *testing.T) {
	x := newAgentTokenFixture(t)
	tok := x.newToken(t, CreateTokenRequest{Name: "vault", VaultEntryIDs: ssp(x.ownEntry.ID, x.sharedLinked.ID)})
	if want := []string{"vlt_own", "vlt_shared_linked"}; !slices.Equal(tok.VaultEntryIDs, want) {
		t.Fatalf("stored vault ids = %v, want %v", tok.VaultEntryIDs, want)
	}
	for name, id := range map[string]string{
		"someone else's personal": x.foreignEntry.ID,
		"shared, not provisioned": x.sharedUnlink.ID,
		"unknown":                 "vlt_missing",
	} {
		_, err := x.s.UpdateToken(x.ctx, x.owner, tok.ID, UpdateTokenRequest{VaultEntryIDs: ssp(x.ownEntry.ID, id)})
		if !errors.Is(err, ErrVaultEntryNotUsable) {
			t.Errorf("%s: err = %v, want ErrVaultEntryNotUsable", name, err)
		}
		_, err = x.s.CreateToken(x.ctx, x.owner, CreateTokenRequest{Name: "c-" + id, Scopes: []string{"gateway:use"}, VaultEntryIDs: ssp(id)})
		if !errors.Is(err, ErrVaultEntryNotUsable) {
			t.Errorf("create with %s: err = %v, want ErrVaultEntryNotUsable", name, err)
		}
	}
	if ids, _ := x.s.routes.TokenVaultEntries(x.ctx, tok.ID); !slices.Equal(ids, []string{"vlt_own", "vlt_shared_linked"}) {
		t.Fatalf("a refused write changed the selection: %v", ids)
	}
	// A stored entry that lapsed stays (writing the DTO back is not widening).
	if err := x.s.routes.SetVaultEntryResourceGroups(x.ctx, x.sharedLinked.ID, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.UpdateToken(x.ctx, x.owner, tok.ID, UpdateTokenRequest{VaultEntryIDs: ssp(x.ownEntry.ID, x.sharedLinked.ID)}); err != nil {
		t.Fatalf("keeping a lapsed entry: %v", err)
	}
	// The picker lists the usable entries only, never a value.
	list, err := x.s.MyVaultEntries(x.ctx, x.owner)
	if err != nil || len(list) != 1 || list[0].ID != x.ownEntry.ID || list[0].Shared {
		t.Fatalf("MyVaultEntries = %+v, %v", list, err)
	}
	if err := x.s.routes.SetVaultEntryResourceGroups(x.ctx, x.sharedLinked.ID, []string{x.rgLinked.ID}); err != nil {
		t.Fatal(err)
	}
	list, _ = x.s.MyVaultEntries(x.ctx, x.owner)
	if len(list) != 2 || list[1].ID != x.sharedLinked.ID || !list[1].Shared {
		t.Fatalf("MyVaultEntries with a granted shared entry = %+v", list)
	}
}
