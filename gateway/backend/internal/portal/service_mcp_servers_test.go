// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func setMcpModule(t *testing.T, svc *Service, on bool) {
	t.Helper()
	if svc.settings == nil {
		svc.settings = NewMemorySystemSettings()
	}
	val := "false"
	if on {
		val = "true"
	}
	if err := svc.settings.SetSystemSetting(context.Background(), mcpEnabledKey, val, fixedClock()()); err != nil {
		t.Fatal(err)
	}
	svc.invalidateMcpModule()
}

// mcpFixture is the access fixture with the MCP module on, a cipher, and two
// resource groups: rgLinked (managed by the admin group AG, provisioned to the
// principals below) and rgOther (system-managed only).
//
//	usr_pdirect  provisioned directly into rgLinked
//	usr_pgroup   member of user group UG, which is provisioned into rgLinked
//	svc_linked   service provisioned into rgLinked
//	usr_punlink  provisioned into rgOther only
type mcpFixture struct {
	f                 accessFixture
	e                 *groupTestEnv
	s                 *Service
	ctx               context.Context
	rgLinked, rgOther routing.ResourceGroup
	changes           *mcpChangeLog
}

type mcpChangeLog struct {
	mu   sync.Mutex
	list []McpChange
}

func (l *mcpChangeLog) add(c McpChange) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.list = append(l.list, c)
}

func (l *mcpChangeLog) take() []McpChange {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.list
	l.list = nil
	return out
}

func newMcpFixture(t *testing.T) *mcpFixture {
	t.Helper()
	f := newAccessFixture(t)
	e := f.e
	e.svc.cipher = newTestCipher(t)
	e.svc.tokens = e.dir
	setMcpModule(t, e.svc, true)
	log := &mcpChangeLog{}
	e.svc.SetMcpChangedHook(log.add)
	for _, id := range []string{"usr_pdirect", "usr_pgroup", "usr_punlink"} {
		e.createUser(id, "user")
	}
	e.mustAddMembers(f.system, f.sg.ID, "usr_pdirect", "usr_pgroup", "usr_punlink")
	e.mustAddMembers(f.agOwner, f.ag.ID, "usr_pgroup")
	ug := e.mustCreateGroup(token("usr_pgroup"), CreateGroupInput{Tier: store.GroupTierUser, Name: "UG", ParentGroupID: f.ag.ID})
	mk := func(id string) routing.ResourceGroup {
		return e.mustCreateResourceGroup(routing.ResourceGroup{ID: id, Name: id, Status: routing.ServerStatusActive, SystemGroupID: f.sg.ID, CreatedAt: e.now, UpdatedAt: e.now})
	}
	m := &mcpFixture{f: f, e: e, s: e.svc, ctx: e.ctx, rgLinked: mk("rgrp_linked"), rgOther: mk("rgrp_other"), changes: log}
	e.mustLinkResourceGroupAdminGroup(m.rgLinked.ID, f.ag.ID)
	e.mustProvisionResourceGroup(m.rgLinked.ID, routing.ProvisionKindUser, "usr_pdirect")
	e.mustProvisionResourceGroup(m.rgLinked.ID, routing.ProvisionKindUserGroup, ug.ID)
	e.mustProvisionResourceGroup(m.rgLinked.ID, routing.ProvisionKindService, "svc_linked")
	e.mustProvisionResourceGroup(m.rgOther.ID, routing.ProvisionKindUser, "usr_punlink")
	return m
}

func webSettings(extra string) json.RawMessage {
	body := `"provider":"brave","brave_api_key":"sk-secret-1"`
	if extra != "" {
		body += "," + extra
	}
	return json.RawMessage("{" + body + "}")
}

func (m *mcpFixture) create(t *testing.T, slug, kind string, settings json.RawMessage) McpServerDTO {
	t.Helper()
	name := "Server " + slug
	dto, err := m.s.CreateMcpServer(m.ctx, m.f.owner, McpServerRequest{Slug: &slug, Name: &name, Kind: kind, Settings: settings})
	if err != nil {
		t.Fatalf("CreateMcpServer(%s): %v", slug, err)
	}
	return dto
}

func TestMcpServerCRUDNeedsAdminScope(t *testing.T) {
	m := newMcpFixture(t)
	srv := m.create(t, "search", mcpconf.KindWebSearch, webSettings(""))
	slug := "other"
	calls := []struct {
		name string
		run  func(p auth.Token) error
	}{
		{"list", func(p auth.Token) error { _, err := m.s.ListMcpServers(m.ctx, p); return err }},
		{"get", func(p auth.Token) error { _, err := m.s.GetMcpServer(m.ctx, p, srv.ID); return err }},
		{"create", func(p auth.Token) error {
			_, err := m.s.CreateMcpServer(m.ctx, p, McpServerRequest{Slug: &slug, Kind: mcpconf.KindImages})
			return err
		}},
		{"update", func(p auth.Token) error {
			_, err := m.s.UpdateMcpServer(m.ctx, p, srv.ID, McpServerRequest{})
			return err
		}},
		{"delete", func(p auth.Token) error { return m.s.DeleteMcpServer(m.ctx, p, srv.ID) }},
		{"calls", func(p auth.Token) error { _, err := m.s.McpServerCalls(m.ctx, p, srv.ID, 0); return err }},
		{"server-side links", func(p auth.Token) error { return m.s.SetMcpServerResourceGroups(m.ctx, p, srv.ID, nil) }},
		{"candidates", func(p auth.Token) error {
			_, err := m.s.ResourceGroupMcpServerCandidates(m.ctx, p, m.rgLinked.ID)
			return err
		}},
	}
	for _, c := range calls {
		t.Run(c.name, func(t *testing.T) {
			if err := c.run(m.f.stranger); !errors.Is(err, ErrPrincipalForbidden) {
				t.Errorf("non-admin err = %v, want ErrPrincipalForbidden", err)
			}
			if err := c.run(token("usr_pdirect")); !errors.Is(err, ErrPrincipalForbidden) {
				t.Errorf("plain user err = %v, want ErrPrincipalForbidden", err)
			}
		})
	}
	setMcpModule(t, m.s, false)
	for _, c := range calls {
		t.Run(c.name+" module off", func(t *testing.T) {
			if err := c.run(m.f.system); !errors.Is(err, ErrMcpModuleDisabled) {
				t.Errorf("module off err = %v, want ErrMcpModuleDisabled", err)
			}
		})
	}
	if _, err := m.s.MyMcpServers(m.ctx, m.f.system); !errors.Is(err, ErrMcpModuleDisabled) {
		t.Errorf("MyMcpServers with the module off = %v", err)
	}
	if on, err := m.s.McpModuleEnabled(m.ctx); err != nil || on {
		t.Errorf("McpModuleEnabled = %v, %v, want off", on, err)
	}
}

func TestMcpServerCRUDRoundTrip(t *testing.T) {
	m := newMcpFixture(t)
	dto := m.create(t, "web-1", mcpconf.KindWebSearch, webSettings(`"domains":["Example.COM"],"max_results":0`))
	if !dto.Enabled || dto.Kind != mcpconf.KindWebSearch || dto.ResourceGroupIDs == nil {
		t.Fatalf("created = %+v", dto)
	}
	var settings map[string]any
	if err := json.Unmarshal(dto.Settings, &settings); err != nil {
		t.Fatal(err)
	}
	if settings["max_results"] != float64(8) || !reflect.DeepEqual(settings["domains"], []any{"example.com"}) || settings["filter_mode"] != "allowlist" {
		t.Fatalf("settings were not normalised: %s", dto.Settings)
	}
	off := false
	newName := "Renamed"
	got, err := m.s.UpdateMcpServer(m.ctx, m.f.system, dto.ID, McpServerRequest{Name: &newName, Enabled: &off})
	if err != nil || got.Name != "Renamed" || got.Enabled {
		t.Fatalf("update = %+v, %v", got, err)
	}
	if ch := m.changes.take(); len(ch) != 1 || !reflect.DeepEqual(ch[0].ServerIDs, []string{dto.ID}) {
		t.Fatalf("disable did not fire the hook once: %+v", ch)
	}
	if _, err := m.s.UpdateMcpServer(m.ctx, m.f.system, dto.ID, McpServerRequest{Name: &newName}); err != nil {
		t.Fatal(err)
	}
	if ch := m.changes.take(); len(ch) != 0 {
		t.Fatalf("an update that keeps enabled fired the hook: %+v", ch)
	}
	list, err := m.s.ListMcpServers(m.ctx, m.f.system)
	if err != nil || len(list) != 1 || list[0].ID != dto.ID {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if err := m.s.DeleteMcpServer(m.ctx, m.f.system, dto.ID); err != nil {
		t.Fatal(err)
	}
	if ch := m.changes.take(); len(ch) != 1 || ch[0].ServerIDs[0] != dto.ID {
		t.Fatalf("delete did not fire the hook: %+v", ch)
	}
	if _, err := m.s.GetMcpServer(m.ctx, m.f.system, dto.ID); !errors.Is(err, ErrMcpServerNotFound) {
		t.Fatalf("get after delete = %v", err)
	}
	if err := m.s.DeleteMcpServer(m.ctx, m.f.system, dto.ID); !errors.Is(err, ErrMcpServerNotFound) {
		t.Fatalf("second delete = %v", err)
	}
}

func TestMcpServerSlugRules(t *testing.T) {
	m := newMcpFixture(t)
	mk := func(slug string) error {
		_, err := m.s.CreateMcpServer(m.ctx, m.f.owner, McpServerRequest{Slug: &slug, Kind: mcpconf.KindImages})
		return err
	}
	for _, bad := range []string{"a", "has_underscore", strings.Repeat("a", 33), "UPPER", "sp ace", "dot.dot", ""} {
		if err := mk(bad); !errors.Is(err, ErrMcpSlugInvalid) {
			t.Errorf("slug %q err = %v, want ErrMcpSlugInvalid", bad, err)
		}
	}
	if err := mk(strings.Repeat("a", 32)); err != nil {
		t.Errorf("32 characters must be valid: %v", err)
	}
	if err := mk("ab"); err != nil {
		t.Fatal(err)
	}
	if err := mk("ab"); !errors.Is(err, ErrMcpSlugTaken) {
		t.Errorf("duplicate err = %v, want ErrMcpSlugTaken", err)
	}
	srv, _ := m.s.routes.McpServerBySlug(m.ctx, "ab")
	changed := "ac"
	if _, err := m.s.UpdateMcpServer(m.ctx, m.f.owner, srv.ID, McpServerRequest{Slug: &changed}); !errors.Is(err, ErrMcpSlugImmutable) {
		t.Errorf("PATCH slug err = %v, want ErrMcpSlugImmutable", err)
	}
	same := "ab"
	if _, err := m.s.UpdateMcpServer(m.ctx, m.f.owner, srv.ID, McpServerRequest{Slug: &same}); err != nil {
		t.Errorf("PATCH with the unchanged slug: %v", err)
	}
	if _, err := m.s.UpdateMcpServer(m.ctx, m.f.owner, srv.ID, McpServerRequest{Kind: mcpconf.KindWebSearch}); !errors.Is(err, ErrMcpKindInvalid) {
		t.Errorf("kind change err = %v, want ErrMcpKindInvalid", err)
	}
}

func TestMcpServerKindAndSettingsValidation(t *testing.T) {
	m := newMcpFixture(t)
	slug := "valid-slug"
	rows := []struct {
		name     string
		kind     string
		settings string
		want     error
	}{
		{"unknown kind", "nope", "", ErrMcpKindInvalid},
		{"container kind needs a container", mcpconf.KindContainer, "", ErrContainerNotFound},
		{"empty kind", "", "", ErrMcpKindInvalid},
		{"settings out of range", mcpconf.KindWebSearch, `{"provider":"brave","max_results":99}`, mcpconf.ErrSettingsInvalid},
		{"settings malformed", mcpconf.KindWebSearch, `{"provider":`, mcpconf.ErrSettingsInvalid},
		{"bad domain", mcpconf.KindWebSearch, `{"provider":"brave","domains":["https://x.com"]}`, mcpconf.ErrDomainInvalid},
		{"images default model outside models", mcpconf.KindImages, `{"models":["a"],"default_model":"b"}`, mcpconf.ErrSettingsInvalid},
	}
	for _, r := range rows {
		_, err := m.s.CreateMcpServer(m.ctx, m.f.owner, McpServerRequest{Slug: &slug, Kind: r.kind, Settings: json.RawMessage(r.settings)})
		if !errors.Is(err, r.want) {
			t.Errorf("%s: err = %v, want %v", r.name, err, r.want)
		}
	}
	if list, _ := m.s.ListMcpServers(m.ctx, m.f.owner); len(list) != 0 {
		t.Fatalf("a refused create stored %d servers", len(list))
	}
}

func TestMcpServerDTOMasksSecrets(t *testing.T) {
	m := newMcpFixture(t)
	dto := m.create(t, "masked", mcpconf.KindWebSearch, webSettings(`"searxng_auth_header":"Bearer abc"`))
	stored, err := m.s.routes.McpServer(m.ctx, dto.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(stored.Settings), "enc:") || strings.Contains(string(stored.Settings), "sk-secret-1") || strings.Contains(string(stored.Settings), "Bearer abc") {
		t.Fatalf("stored settings are not sealed: %s", stored.Settings)
	}
	check := func(label string, d McpServerDTO, wantKey, wantHeader bool) {
		t.Helper()
		raw, _ := json.Marshal(d)
		if strings.Contains(string(raw), "enc:") || strings.Contains(string(raw), "sk-secret") || strings.Contains(string(raw), "abc") ||
			strings.Contains(string(raw), `"brave_api_key"`) || strings.Contains(string(raw), `"searxng_auth_header"`) {
			t.Fatalf("%s: DTO leaks a secret: %s", label, raw)
		}
		var s map[string]any
		_ = json.Unmarshal(d.Settings, &s)
		if s["brave_api_key_set"] != wantKey || s["searxng_auth_header_set"] != wantHeader {
			t.Fatalf("%s: *_set flags = %v", label, s)
		}
	}
	check("create", dto, true, true)
	got, _ := m.s.GetMcpServer(m.ctx, m.f.owner, dto.ID)
	check("get", got, true, true)
	list, _ := m.s.ListMcpServers(m.ctx, m.f.owner)
	check("list", list[0], true, true)

	// A PATCH that omits the secrets keeps them; "" clears one.
	patched, err := m.s.UpdateMcpServer(m.ctx, m.f.owner, dto.ID, McpServerRequest{Settings: json.RawMessage(`{"provider":"brave","max_results":5}`)})
	if err != nil {
		t.Fatal(err)
	}
	check("patch keeps", patched, true, true)
	cleared, err := m.s.UpdateMcpServer(m.ctx, m.f.owner, dto.ID, McpServerRequest{Settings: json.RawMessage(`{"provider":"brave","searxng_auth_header":""}`)})
	if err != nil {
		t.Fatal(err)
	}
	check("patch clears", cleared, true, false)
	// A masked document sent back as it came (with the *_set flags) is accepted.
	if _, err := m.s.UpdateMcpServer(m.ctx, m.f.owner, dto.ID, McpServerRequest{Settings: cleared.Settings}); err != nil {
		t.Fatalf("round-tripping the masked settings: %v", err)
	}
	reopened, _ := m.s.routes.McpServer(m.ctx, dto.ID)
	opened, err := mcpconf.OpenSecrets(mcpconf.KindWebSearch, reopened.Settings, func(v string) (string, error) {
		return capture.OpenSecret(m.s.cipher, v)
	})
	if err != nil || !strings.Contains(string(opened), "sk-secret-1") {
		t.Fatalf("the key did not survive the round trips: %s, %v", opened, err)
	}
}

func TestMcpGrantedServersNoSystemBypass(t *testing.T) {
	m := newMcpFixture(t)
	linked := m.create(t, "linked", mcpconf.KindImages, nil)
	disabled := m.create(t, "disabled", mcpconf.KindImages, nil)
	m.create(t, "unlinked", mcpconf.KindImages, nil)
	for _, id := range []string{linked.ID, disabled.ID} {
		if err := m.s.routes.SetResourceGroupMcpServer(m.ctx, m.rgLinked.ID, id); err != nil {
			t.Fatal(err)
		}
	}
	off := false
	if _, err := m.s.UpdateMcpServer(m.ctx, m.f.owner, disabled.ID, McpServerRequest{Enabled: &off}); err != nil {
		t.Fatal(err)
	}
	svcTok := auth.Token{Kind: "service", ServiceID: "svc_linked", Scopes: []string{"llm:invoke"}}
	rows := []struct {
		name string
		p    auth.Token
		want []string
	}{
		{"user provisioned directly", token("usr_pdirect"), []string{"linked"}},
		{"user via a provisioned user group", token("usr_pgroup"), []string{"linked"}},
		{"service provisioned directly", svcTok, []string{"linked"}},
		{"user provisioned elsewhere", token("usr_punlink"), nil},
		{"system scope without provisioning", m.f.system, nil},
		{"admin without provisioning", m.f.owner, nil},
		{"stranger", m.f.stranger, nil},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			got, err := m.s.McpGrantedServers(m.ctx, r.p)
			if err != nil {
				t.Fatal(err)
			}
			slugs := []string{}
			for _, srv := range got {
				slugs = append(slugs, srv.Slug)
			}
			if !slices.Equal(slugs, append([]string{}, r.want...)) {
				t.Fatalf("granted = %v, want %v", slugs, r.want)
			}
			if got == nil {
				t.Fatal("granted must never be nil")
			}
		})
	}
	// A service that is only a user-tier member gets nothing through a group.
	if got, _ := m.s.McpGrantedServers(m.ctx, auth.Token{Kind: "service", ServiceID: "svc_other", Scopes: []string{"llm:invoke"}}); len(got) != 0 {
		t.Fatalf("an unprovisioned service was granted %v", got)
	}
	mine, err := m.s.MyMcpServers(m.ctx, token("usr_pdirect"))
	if err != nil || len(mine) != 1 || mine[0].Slug != "linked" || mine[0].Approval != mcpconf.ApprovalAuto || mine[0].Kind != mcpconf.KindImages {
		t.Fatalf("MyMcpServers = %+v, %v", mine, err)
	}
	// The enforce switch is not read: turning it on or off changes no grant.
	for _, val := range []string{"true", "false"} {
		if err := m.s.settings.SetSystemSetting(m.ctx, "resource_provisioning_enforce", val, m.e.now); err != nil {
			t.Fatal(err)
		}
		if got, err := m.s.McpGrantedServers(m.ctx, token("usr_pdirect")); err != nil || len(got) != 1 || got[0].Slug != "linked" {
			t.Fatalf("enforce=%s: granted = %v, %v", val, got, err)
		}
		if got, err := m.s.McpGrantedServers(m.ctx, token("usr_punlink")); err != nil || len(got) != 0 {
			t.Fatalf("enforce=%s: unprovisioned user granted %v, %v", val, got, err)
		}
	}
	// A store failure never grants.
	m.s.routes = failingMcpLinks{Store: m.s.routes}
	if _, err := m.s.McpGrantedServers(m.ctx, token("usr_pdirect")); !errors.Is(err, errMcpStore) {
		t.Fatalf("store failure err = %v, want the store error", err)
	}
}

var errMcpStore = errors.New("injected mcp store failure")

type failingMcpLinks struct{ routing.Store }

func (failingMcpLinks) McpServerIDsInResourceGroups(context.Context, []string) ([]string, error) {
	return nil, errMcpStore
}

func TestMcpResourceGroupLinksBothSides(t *testing.T) {
	m := newMcpFixture(t)
	a := m.create(t, "aa", mcpconf.KindImages, nil)
	b := m.create(t, "bb", mcpconf.KindImages, nil)
	c := m.create(t, "cc", mcpconf.KindImages, nil)
	linksOf := func(rgID string) []string {
		ids, err := m.s.routes.ResourceGroupMcpServers(m.ctx, rgID)
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(ids)
		return ids
	}
	want := func(ids ...string) []string { slices.Sort(ids); return ids }

	// Group side, full replace: add, then add+remove.
	if err := m.s.SetResourceGroupMcpServers(m.ctx, m.f.system, m.rgLinked.ID, []string{a.ID, b.ID, a.ID, " "}); err != nil {
		t.Fatal(err)
	}
	if got := linksOf(m.rgLinked.ID); !slices.Equal(got, want(a.ID, b.ID)) {
		t.Fatalf("after first replace: %v", got)
	}
	if ch := m.changes.take(); len(ch) != 1 || !slices.Equal(want(ch[0].ServerIDs...), want(a.ID, b.ID)) {
		t.Fatalf("hook after first replace: %+v", ch)
	}
	if err := m.s.SetResourceGroupMcpServers(m.ctx, m.f.system, m.rgLinked.ID, []string{b.ID, c.ID}); err != nil {
		t.Fatal(err)
	}
	if got := linksOf(m.rgLinked.ID); !slices.Equal(got, want(b.ID, c.ID)) {
		t.Fatalf("after second replace: %v", got)
	}
	if ch := m.changes.take(); len(ch) != 1 || !slices.Equal(want(ch[0].ServerIDs...), want(a.ID, c.ID)) {
		t.Fatalf("hook names the changed servers only: %+v", ch)
	}
	if err := m.s.SetResourceGroupMcpServers(m.ctx, m.f.system, m.rgLinked.ID, []string{b.ID, c.ID}); err != nil {
		t.Fatal(err)
	}
	if ch := m.changes.take(); len(ch) != 0 {
		t.Fatalf("an unchanged replace fired the hook: %+v", ch)
	}

	// Server side, full replace.
	if err := m.s.SetMcpServerResourceGroups(m.ctx, m.f.owner, b.ID, []string{m.rgOther.ID}); err != nil {
		t.Fatal(err)
	}
	if got := linksOf(m.rgLinked.ID); !slices.Equal(got, []string{c.ID}) {
		t.Fatalf("server-side replace left %v in rgLinked", got)
	}
	if got := linksOf(m.rgOther.ID); !slices.Equal(got, []string{b.ID}) {
		t.Fatalf("server-side replace left %v in rgOther", got)
	}
	if ch := m.changes.take(); len(ch) != 1 || ch[0].ServerIDs[0] != b.ID {
		t.Fatalf("server-side hook: %+v", ch)
	}
	dto, _ := m.s.GetMcpServer(m.ctx, m.f.owner, b.ID)
	if !slices.Equal(dto.ResourceGroupIDs, []string{m.rgOther.ID}) {
		t.Fatalf("DTO resource_group_ids = %v", dto.ResourceGroupIDs)
	}
	rg, _ := m.s.GetResourceGroup(m.ctx, m.f.system, m.rgLinked.ID)
	if !slices.Equal(rg.McpServerIDs, []string{c.ID}) {
		t.Fatalf("resource group DTO mcp_server_ids = %v", rg.McpServerIDs)
	}

	// Gates: the group right (404 without a leak), unknown ids, atomicity.
	if err := m.s.SetResourceGroupMcpServers(m.ctx, m.f.agOwner, m.rgLinked.ID, []string{a.ID}); err != nil {
		t.Fatalf("admin who manages the group: %v", err)
	}
	if err := m.s.SetResourceGroupMcpServers(m.ctx, m.f.agOwner, m.rgOther.ID, []string{a.ID}); !errors.Is(err, ErrResourceGroupNotFound) {
		t.Fatalf("admin without the group right = %v, want ErrResourceGroupNotFound", err)
	}
	if err := m.s.SetResourceGroupMcpServers(m.ctx, m.f.system, m.rgLinked.ID, []string{a.ID, "mcp_missing"}); !errors.Is(err, ErrMcpServerNotFound) {
		t.Fatalf("unknown server = %v", err)
	}
	if got := linksOf(m.rgLinked.ID); !slices.Equal(got, []string{a.ID}) {
		t.Fatalf("a refused replace changed the links: %v", got)
	}
	if err := m.s.SetMcpServerResourceGroups(m.ctx, m.f.owner, a.ID, []string{"rgrp_missing"}); !errors.Is(err, ErrResourceGroupNotFound) {
		t.Fatalf("unknown group = %v", err)
	}
	if err := m.s.SetMcpServerResourceGroups(m.ctx, m.f.owner, "mcp_missing", nil); !errors.Is(err, ErrMcpServerNotFound) {
		t.Fatalf("unknown server (server side) = %v", err)
	}

	// Candidates: every server, sorted, gated by the group right.
	cands, err := m.s.ResourceGroupMcpServerCandidates(m.ctx, m.f.agOwner, m.rgLinked.ID)
	if err != nil || len(cands) != 3 || cands[0].Slug != "aa" || cands[2].Slug != "cc" {
		t.Fatalf("candidates = %+v, %v", cands, err)
	}
	if _, err := m.s.ResourceGroupMcpServerCandidates(m.ctx, m.f.agOwner, m.rgOther.ID); !errors.Is(err, ErrResourceGroupNotFound) {
		t.Fatalf("candidates without the group right = %v", err)
	}

	// While the module is off the group DTO hides the links.
	setMcpModule(t, m.s, false)
	rg, _ = m.s.GetResourceGroup(m.ctx, m.f.system, m.rgLinked.ID)
	if rg.McpServerIDs == nil || len(rg.McpServerIDs) != 0 {
		t.Fatalf("module off: mcp_server_ids = %#v, want empty non-nil", rg.McpServerIDs)
	}
}

func TestMcpServerCalls(t *testing.T) {
	m := newMcpFixture(t)
	srv := m.create(t, "calls", mcpconf.KindImages, nil)
	other := m.create(t, "other", mcpconf.KindImages, nil)
	base := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	for i := range 60 {
		c := routing.McpToolCall{
			ID: "call_" + string(rune('A'+i/26)) + string(rune('a'+i%26)), At: base.Add(time.Duration(i) * time.Minute),
			ServerID: srv.ID, ServerSlug: "calls", Tool: "generate_image", UserID: "usr_pdirect", TokenID: "tok_1",
			Endpoint: "/mcp", DurationMs: 12, Outcome: "ok", ClientName: "cli", ClientVersion: "1",
		}
		if err := m.s.routes.InsertMcpToolCall(m.ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.s.routes.InsertMcpToolCall(m.ctx, routing.McpToolCall{ID: "call_other", At: base, ServerID: other.ID, ServerSlug: "other", Tool: "x"}); err != nil {
		t.Fatal(err)
	}
	got, err := m.s.McpServerCalls(m.ctx, m.f.owner, srv.ID, 0)
	if err != nil || len(got) != 50 {
		t.Fatalf("default limit returned %d, %v; want 50", len(got), err)
	}
	if got[0].At.Before(got[1].At) || got[0].ServerSlug != "calls" || got[0].Tool != "generate_image" || got[0].Outcome != "ok" || got[0].ClientName != "cli" {
		t.Fatalf("first call = %+v (want the newest first, fields mapped)", got[0])
	}
	if got, _ = m.s.McpServerCalls(m.ctx, m.f.owner, srv.ID, 5); len(got) != 5 {
		t.Fatalf("limit 5 returned %d", len(got))
	}
	if got, _ = m.s.McpServerCalls(m.ctx, m.f.owner, srv.ID, 100000); len(got) != 60 {
		t.Fatalf("a huge limit returned %d, want all 60 (capped at 200)", len(got))
	}
	if got, err = m.s.McpServerCalls(m.ctx, m.f.owner, other.ID, 10); err != nil || len(got) != 1 || got[0].ID != "call_other" {
		t.Fatalf("other server's calls = %+v, %v", got, err)
	}
	empty := m.create(t, "empty", mcpconf.KindImages, nil)
	if got, err = m.s.McpServerCalls(m.ctx, m.f.owner, empty.ID, 10); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("no calls = %#v, %v; want empty non-nil", got, err)
	}
	if _, err := m.s.McpServerCalls(m.ctx, m.f.owner, "mcp_missing", 10); !errors.Is(err, ErrMcpServerNotFound) {
		t.Fatalf("unknown server = %v", err)
	}
}

func TestMcpProviderBlockedAt(t *testing.T) {
	m := newMcpFixture(t)
	ddg := m.create(t, "ddg", mcpconf.KindWebSearch, json.RawMessage(`{"provider":"duckduckgo"}`))
	brave := m.create(t, "brave", mcpconf.KindWebSearch, webSettings(""))
	if ddg.ProviderBlockedAt != nil {
		t.Fatal("no provider hook yet, want nil")
	}
	at := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	m.s.SetMcpProviderBlockedAt(func() time.Time { return at })
	got, _ := m.s.GetMcpServer(m.ctx, m.f.owner, ddg.ID)
	if got.ProviderBlockedAt == nil || !got.ProviderBlockedAt.Equal(at) {
		t.Fatalf("duckduckgo ProviderBlockedAt = %v", got.ProviderBlockedAt)
	}
	if got, _ = m.s.GetMcpServer(m.ctx, m.f.owner, brave.ID); got.ProviderBlockedAt != nil {
		t.Fatalf("brave ProviderBlockedAt = %v, want nil", got.ProviderBlockedAt)
	}
	m.s.SetMcpProviderBlockedAt(func() time.Time { return time.Time{} })
	if got, _ = m.s.GetMcpServer(m.ctx, m.f.owner, ddg.ID); got.ProviderBlockedAt != nil {
		t.Fatalf("zero time must read as not blocked")
	}
}

// TestDeleteMcpServerRemovesTokenSelections runs on the memory directory and on
// SQLite: deleting a server selected by two tokens leaves no selection behind.
// The memory driver has no foreign keys, so the service must call
// RemoveMcpServerFromTokens itself; SQLite also cascades.
func TestDeleteMcpServerRemovesTokenSelections(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	admin := token("usr_admin", "admin")
	run := func(t *testing.T, svc *Service, tokens TokenRepository, mkTokens func()) {
		t.Helper()
		ctx := context.Background()
		setMcpModule(t, svc, true)
		slugA, slugB := "sel-a", "sel-b"
		a, err := svc.CreateMcpServer(ctx, admin, McpServerRequest{Slug: &slugA, Kind: mcpconf.KindImages})
		if err != nil {
			t.Fatal(err)
		}
		b, err := svc.CreateMcpServer(ctx, admin, McpServerRequest{Slug: &slugB, Kind: mcpconf.KindImages})
		if err != nil {
			t.Fatal(err)
		}
		mkTokens()
		for _, tok := range []string{"tok_1", "tok_2"} {
			if err := tokens.ReplaceTokenMcpServers(ctx, tok, []string{a.ID, b.ID}); err != nil {
				t.Fatalf("select for %s: %v", tok, err)
			}
		}
		log := &mcpChangeLog{}
		svc.SetMcpChangedHook(log.add)
		if err := svc.DeleteMcpServer(ctx, admin, a.ID); err != nil {
			t.Fatal(err)
		}
		for _, tok := range []string{"tok_1", "tok_2"} {
			ids, err := tokens.TokenMcpServers(ctx, tok)
			if err != nil || !slices.Equal(ids, []string{b.ID}) {
				t.Fatalf("%s selection after delete = %v, %v; want only %s", tok, ids, err, b.ID)
			}
		}
		if ch := log.take(); len(ch) != 1 || ch[0].ServerIDs[0] != a.ID {
			t.Fatalf("hook = %+v", ch)
		}
		// A token-side failure leaves the server in place so the delete can be retried.
		svc.tokens = failingMcpTokens{TokenRepository: tokens}
		if err := svc.DeleteMcpServer(ctx, admin, b.ID); !errors.Is(err, errMcpStore) {
			t.Fatalf("token cleanup failure = %v", err)
		}
		if _, err := svc.GetMcpServer(ctx, admin, b.ID); err != nil {
			t.Fatalf("server must survive a failed cleanup: %v", err)
		}
	}
	t.Run("memory", func(t *testing.T) {
		dir := NewMemoryDirectory(auth.NewTokenStore())
		svc := NewService(ServiceDeps{Users: dir, Groups: dir, Routes: routing.NewMemoryStore(), Tokens: dir, Clock: func() time.Time { return now }})
		run(t, svc, dir, func() {
			for _, id := range []string{"tok_1", "tok_2"} {
				rec := store.TokenRecord{ID: id, UserID: "usr_u", Name: id, Status: store.TokenStatusActive, Scopes: `["gateway:use"]`, SecretHash: "h-" + id, CreatedAt: now, UpdatedAt: now}
				if err := dir.CreatePlainToken(context.Background(), rec, "secret-"+id); err != nil {
					t.Fatal(err)
				}
			}
		})
	})
	t.Run("sqlite", func(t *testing.T) {
		ctx := context.Background()
		st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "gateway.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		if err := st.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		svc := NewService(ServiceDeps{Routes: st, Tokens: st, Clock: func() time.Time { return now }})
		run(t, svc, st, func() {
			if err := st.CreateUser(ctx, store.User{ID: "usr_u", Email: "u@example.test", DisplayName: "U", Role: "user", Status: store.UserStatusActive, PreferredLanguage: "de", CreatedAt: now, UpdatedAt: now}); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"tok_1", "tok_2"} {
				rec := store.TokenRecord{ID: id, UserID: "usr_u", Name: id, Status: store.TokenStatusActive, Scopes: `["gateway:use"]`, SecretHash: "h-" + id, CreatedAt: now, UpdatedAt: now}
				if err := st.CreatePlainToken(ctx, rec, "secret-"+id); err != nil {
					t.Fatal(err)
				}
			}
		})
	})
}

type failingMcpTokens struct{ TokenRepository }

func (failingMcpTokens) RemoveMcpServerFromTokens(context.Context, string) error { return errMcpStore }

// TestMcpGroupSideRemovalNeedsOnlyGroupRight pins the group side of
// PUT /api/portal/resource-groups/{id}/mcp-servers (API surface): on that side
// the group right gates the call and the admin scope is needed only to ADD a
// server, like the container-link twin.
func TestMcpGroupSideRemovalNeedsOnlyGroupRight(t *testing.T) {
	m := newMcpFixture(t)
	a := m.create(t, "aa", mcpconf.KindImages, nil)
	b := m.create(t, "bb", mcpconf.KindImages, nil)
	if err := m.s.SetResourceGroupMcpServers(m.ctx, m.f.system, m.rgLinked.ID, []string{a.ID, b.ID}); err != nil {
		t.Fatal(err)
	}
	m.changes.take()
	manager := token("usr_agowner") // manages rgLinked through AG, no admin scope
	if err := m.s.SetResourceGroupMcpServers(m.ctx, manager, m.rgLinked.ID, []string{a.ID, b.ID, "mcp_missing"}); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("add without admin = %v, want ErrPrincipalForbidden", err)
	}
	if err := m.s.SetResourceGroupMcpServers(m.ctx, manager, m.rgLinked.ID, []string{a.ID}); err != nil {
		t.Fatalf("remove without admin: %v", err)
	}
	if ids, _ := m.s.routes.ResourceGroupMcpServers(m.ctx, m.rgLinked.ID); !slices.Equal(ids, []string{a.ID}) {
		t.Fatalf("links after removal = %v", ids)
	}
	if ch := m.changes.take(); len(ch) != 1 || !slices.Equal(ch[0].ServerIDs, []string{b.ID}) {
		t.Fatalf("hook = %+v", ch)
	}
	if err := m.s.SetResourceGroupMcpServers(m.ctx, manager, m.rgLinked.ID, []string{a.ID, b.ID}); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("re-adding without admin = %v", err)
	}
	// Without the group right even a removal is a 404, admin scope or not.
	if err := m.s.SetResourceGroupMcpServers(m.ctx, m.f.stranger, m.rgLinked.ID, nil); !errors.Is(err, ErrResourceGroupNotFound) {
		t.Fatalf("stranger removal = %v, want ErrResourceGroupNotFound", err)
	}
	setMcpModule(t, m.s, false)
	if err := m.s.SetResourceGroupMcpServers(m.ctx, manager, m.rgLinked.ID, nil); !errors.Is(err, ErrMcpModuleDisabled) {
		t.Fatalf("module off = %v", err)
	}
}

func TestMcpUpdateNullSettingsKeeps(t *testing.T) {
	m := newMcpFixture(t)
	dto := m.create(t, "keepme", mcpconf.KindImages, json.RawMessage(`{"models":["m1"],"default_model":"m1","calls_per_minute":7}`))
	got, err := m.s.UpdateMcpServer(m.ctx, m.f.owner, dto.ID, McpServerRequest{Settings: json.RawMessage("null")})
	if err != nil || string(got.Settings) != string(dto.Settings) {
		t.Fatalf("null settings = %s, %v; want the stored document %s", got.Settings, err, dto.Settings)
	}
	web := m.create(t, "keepweb", mcpconf.KindWebSearch, webSettings(""))
	if _, err := m.s.UpdateMcpServer(m.ctx, m.f.owner, web.ID, McpServerRequest{Settings: json.RawMessage(" null ")}); err != nil {
		t.Fatalf("null settings on a web search instance: %v", err)
	}
}

func TestMcpNameAndDescriptionLimits(t *testing.T) {
	m := newMcpFixture(t)
	slug := "limits"
	long := func(n int) *string { s := strings.Repeat("x", n); return &s }
	if _, err := m.s.CreateMcpServer(m.ctx, m.f.owner, McpServerRequest{Slug: &slug, Kind: mcpconf.KindImages, Name: long(121)}); !errors.Is(err, ErrMcpNameInvalid) {
		t.Fatalf("long name = %v", err)
	}
	if _, err := m.s.CreateMcpServer(m.ctx, m.f.owner, McpServerRequest{Slug: &slug, Kind: mcpconf.KindImages, Description: long(2001)}); !errors.Is(err, ErrMcpDescriptionInvalid) {
		t.Fatalf("long description = %v", err)
	}
	dto, err := m.s.CreateMcpServer(m.ctx, m.f.owner, McpServerRequest{Slug: &slug, Kind: mcpconf.KindImages, Name: long(120), Description: long(2000)})
	if err != nil {
		t.Fatalf("limits are inclusive: %v", err)
	}
	if _, err := m.s.UpdateMcpServer(m.ctx, m.f.owner, dto.ID, McpServerRequest{Name: long(121)}); !errors.Is(err, ErrMcpNameInvalid) {
		t.Fatalf("update long name = %v", err)
	}
}

func TestMcpSecretNeedsEncryptionKey(t *testing.T) {
	m := newMcpFixture(t)
	m.s.cipher, m.s.settingsVolatile = nil, false
	slug := "nokey"
	_, err := m.s.CreateMcpServer(m.ctx, m.f.owner, McpServerRequest{Slug: &slug, Kind: mcpconf.KindWebSearch, Settings: webSettings("")})
	if !errors.Is(err, capture.ErrKeyRequired) {
		t.Fatalf("secret without a key = %v, want capture.ErrKeyRequired", err)
	}
	if _, err := m.s.CreateMcpServer(m.ctx, m.f.owner, McpServerRequest{Slug: &slug, Kind: mcpconf.KindWebSearch, Settings: json.RawMessage(`{"provider":"duckduckgo"}`)}); err != nil {
		t.Fatalf("no secret needs no key: %v", err)
	}
}

func TestMcpWebSearchSettingsForTest(t *testing.T) {
	m := newMcpFixture(t)
	srv := m.create(t, "search", mcpconf.KindWebSearch, webSettings(`"searxng_auth_header":"Bearer hdr","max_results":5`))
	imgs := m.create(t, "pics", mcpconf.KindImages, nil)

	set, err := m.s.McpWebSearchSettingsForTest(m.ctx, m.f.owner, srv.ID, nil)
	if err != nil || set.BraveAPIKey != "sk-secret-1" || set.SearxngAuthHeader != "Bearer hdr" || set.MaxResults != 5 {
		t.Fatalf("stored settings: %+v, %v", set, err)
	}
	// Unsaved form values: a new key replaces, an absent one keeps, "" clears.
	set, err = m.s.McpWebSearchSettingsForTest(m.ctx, m.f.owner, srv.ID, json.RawMessage(`{"provider":"brave","brave_api_key":"typed","searxng_auth_header":""}`))
	if err != nil || set.BraveAPIKey != "typed" || set.SearxngAuthHeader != "" {
		t.Fatalf("override: %+v, %v", set, err)
	}
	set, err = m.s.McpWebSearchSettingsForTest(m.ctx, m.f.owner, srv.ID, json.RawMessage(`{"provider":"brave"}`))
	if err != nil || set.BraveAPIKey != "sk-secret-1" {
		t.Fatalf("absent key keeps the stored one: %+v, %v", set, err)
	}
	// Nothing was stored.
	if again, _ := m.s.McpWebSearchSettingsForTest(m.ctx, m.f.owner, srv.ID, nil); again.BraveAPIKey != "sk-secret-1" {
		t.Errorf("the override was stored: %+v", again)
	}
	if _, err := m.s.McpWebSearchSettingsForTest(m.ctx, m.f.owner, srv.ID, json.RawMessage(`{"provider":"nope"}`)); !errors.Is(err, mcpconf.ErrSettingsInvalid) {
		t.Errorf("invalid override: %v", err)
	}
	if _, err := m.s.McpWebSearchSettingsForTest(m.ctx, m.f.owner, imgs.ID, nil); !errors.Is(err, ErrMcpKindInvalid) {
		t.Errorf("images kind: %v", err)
	}
	if _, err := m.s.McpWebSearchSettingsForTest(m.ctx, m.f.owner, "mcp_missing", nil); !errors.Is(err, ErrMcpServerNotFound) {
		t.Errorf("unknown id: %v", err)
	}
	if _, err := m.s.McpWebSearchSettingsForTest(m.ctx, token("usr_pdirect"), srv.ID, nil); !errors.Is(err, ErrPrincipalForbidden) {
		t.Errorf("non-admin: %v", err)
	}
	setMcpModule(t, m.s, false)
	if _, err := m.s.McpWebSearchSettingsForTest(m.ctx, m.f.owner, srv.ID, nil); !errors.Is(err, ErrMcpModuleDisabled) {
		t.Errorf("module off: %v", err)
	}
}

// TestContainerSettingsChangeFiresChangeHook: changing a container server's
// settings (identity, transport, mcp_path) makes the list cached under the old
// ones stale, so it fires the change hook for the server like enabling does
// (the gateway then marks its list due and notifies listen streams). A
// write-back of the same settings and a rename fire nothing.
func TestContainerSettingsChangeFiresChangeHook(t *testing.T) {
	x := newMcpContainerFixture(t)
	a := x.container(t, routing.WorkloadTypeMcp, nil)
	dto, err := x.createServer(x.wlCM, a.ID, "files", `{"identity":"none"}`)
	if err != nil {
		t.Fatal(err)
	}
	x.changes.take()
	if _, err := x.s.UpdateMcpServer(x.ctx, x.wlCM, dto.ID, McpServerRequest{Settings: json.RawMessage(`{"identity":"jwt"}`)}); err != nil {
		t.Fatal(err)
	}
	if ch := x.changes.take(); len(ch) != 1 || !slices.Equal(ch[0].ServerIDs, []string{dto.ID}) {
		t.Fatalf("settings change fired %+v; want one change of %s", ch, dto.ID)
	}
	if _, err := x.s.UpdateMcpServer(x.ctx, x.wlCM, dto.ID, McpServerRequest{Settings: json.RawMessage(`{"identity":"jwt"}`)}); err != nil {
		t.Fatal(err)
	}
	name := "Files"
	if _, err := x.s.UpdateMcpServer(x.ctx, x.wlCM, dto.ID, McpServerRequest{Name: &name}); err != nil {
		t.Fatal(err)
	}
	if ch := x.changes.take(); len(ch) != 0 {
		t.Fatalf("an unchanged write-back or a rename fired %+v", ch)
	}
}

// TestCreateBuiltinFilesServerDefaultsToRequiredApproval: a builtin_files
// instance is created like the other built-ins and, with no settings, stores
// the approval "required" for its write tools.
func TestCreateBuiltinFilesServerDefaultsToRequiredApproval(t *testing.T) {
	m := newMcpFixture(t)
	dto := m.create(t, "files", mcpconf.KindFiles, nil)
	if dto.Kind != mcpconf.KindFiles || mcpconf.ApprovalOf(dto.Kind, dto.Settings) != mcpconf.ApprovalRequired {
		t.Fatalf("created %+v; want builtin_files with approval required (settings %s)", dto, dto.Settings)
	}
	var s mcpconf.FilesSettings
	if err := json.Unmarshal(dto.Settings, &s); err != nil || s.Approval != mcpconf.ApprovalRequired || s.CallsPerMinute != mcpconf.DefaultCallsPerMinute {
		t.Fatalf("settings = %s (%v); want the defaults stored", dto.Settings, err)
	}
	auto := m.create(t, "files-auto", mcpconf.KindFiles, json.RawMessage(`{"approval":"auto"}`))
	if mcpconf.ApprovalOf(auto.Kind, auto.Settings) != mcpconf.ApprovalAuto {
		t.Fatalf("explicit auto = %s", auto.Settings)
	}
}
