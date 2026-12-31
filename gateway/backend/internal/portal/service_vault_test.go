// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"testing"
)

const vaultSecretValue = "s3cr3t-vault-value-ZZ"

// vaultFixture is the run token fixture with a sealing key: the owner's
// session runs template alpha.
type vaultFixture struct {
	*runTokenFixture
	owner auth.Token
}

func newVaultFixture(t *testing.T) *vaultFixture {
	t.Helper()
	x := &vaultFixture{runTokenFixture: newRunTokenFixture(t)}
	cipher, err := capture.New(strings.Repeat("ab", 32))
	if err != nil {
		t.Fatal(err)
	}
	x.s.cipher, x.s.settingsVolatile = cipher, false
	x.owner = token("usr_pdirect")
	return x
}

func secretInput(name string) VaultEntryInput {
	v := vaultSecretValue
	return VaultEntryInput{Name: name, Kind: routing.VaultKindSecret, Value: &v, ReleaseAllowed: true}
}

// entry creates a personal secret entry of the owner, granted to template alpha
// and selected by the session.
func (x *vaultFixture) selectedEntry(t *testing.T, in VaultEntryInput) VaultEntryDTO {
	t.Helper()
	dto, err := x.s.CreateVaultEntry(x.ctx, x.owner, false, in)
	if err != nil {
		t.Fatalf("CreateVaultEntry(%s): %v", in.Name, err)
	}
	if _, err := x.s.SetVaultEntryAgents(x.ctx, x.owner, false, dto.ID, []string{x.tplA.ID}); err != nil {
		t.Fatalf("grant: %v", err)
	}
	x.sess.VaultEntryIDs = append(x.sess.VaultEntryIDs, dto.ID)
	if err := x.s.routes.UpdateAgentSession(x.ctx, x.sess); err != nil {
		t.Fatal(err)
	}
	return dto
}

func (x *vaultFixture) runContext() RunContext {
	return RunContext{SessionID: x.sess.ID, TemplateID: x.tplA.ID, ServerID: x.wl.ID}
}

func TestVaultEntryValueNeverReturned(t *testing.T) {
	x := newVaultFixture(t)
	dto, err := x.s.CreateVaultEntry(x.ctx, x.owner, false, secretInput("tok"))
	if err != nil {
		t.Fatal(err)
	}
	if !dto.ValueSet || dto.Version != 1 {
		t.Fatalf("dto = %+v, want value_set and version 1", dto)
	}
	raw, _ := json.Marshal(dto)
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if _, has := m["value"]; has || strings.Contains(string(raw), vaultSecretValue) || m["value_set"] != true {
		t.Fatalf("DTO JSON = %s", raw)
	}
	list, err := x.s.ListVaultEntries(x.ctx, x.owner, false)
	if err != nil || len(list) != 2 {
		t.Fatalf("list = %v, %v", list, err)
	}
	if raw, _ := json.Marshal(list); strings.Contains(string(raw), vaultSecretValue) {
		t.Fatal("the list carries the value")
	}
}

func TestVaultEntrySealed(t *testing.T) {
	x := newVaultFixture(t)
	dto, err := x.s.CreateVaultEntry(x.ctx, x.owner, false, secretInput("tok"))
	if err != nil {
		t.Fatal(err)
	}
	e, err := x.s.routes.VaultEntryByID(x.ctx, dto.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(e.Value, "enc:") || strings.Contains(e.Value, vaultSecretValue) {
		t.Fatalf("stored value = %q, want an enc: value", e.Value)
	}
	x.s.cipher = nil
	if _, err := x.s.CreateVaultEntry(x.ctx, x.owner, false, secretInput("other")); !errors.Is(err, ErrVaultKeyRequired) || ErrVaultKeyRequired.Error() != "vault.key_required" {
		t.Fatalf("create without key = %v, want vault.key_required", err)
	}
	v := "new"
	if _, err := x.s.UpdateVaultEntry(x.ctx, x.owner, false, dto.ID, VaultEntryInput{Kind: routing.VaultKindSecret, Value: &v, ReleaseAllowed: true}); !errors.Is(err, ErrVaultKeyRequired) {
		t.Fatalf("update value without key = %v", err)
	}
}

func TestVaultEntryVersionRaisesOnValueChange(t *testing.T) {
	x := newVaultFixture(t)
	dto, err := x.s.CreateVaultEntry(x.ctx, x.owner, false, secretInput("tok"))
	if err != nil {
		t.Fatal(err)
	}
	in := dto.Input()
	in.ReleaseEnv = "TOK"
	upd, err := x.s.UpdateVaultEntry(x.ctx, x.owner, false, dto.ID, in)
	if err != nil || upd.Version != 1 || upd.ReleaseEnv != "TOK" || !upd.ValueSet {
		t.Fatalf("settings change = %+v, %v; the value and version stay", upd, err)
	}
	v := "rotated"
	in.Value = &v
	upd, err = x.s.UpdateVaultEntry(x.ctx, x.owner, false, dto.ID, in)
	if err != nil || upd.Version != 2 {
		t.Fatalf("value change = %+v, %v; want version 2", upd, err)
	}
	e, _ := x.s.routes.VaultEntryByID(x.ctx, dto.ID)
	if plain, err := x.s.vaultOpen(e.Value); err != nil || plain != "rotated" {
		t.Fatalf("stored value = %q, %v", plain, err)
	}
}

func TestVaultValidation(t *testing.T) {
	x := newVaultFixture(t)
	if _, err := x.s.CreateVaultEntry(x.ctx, x.owner, false, secretInput("taken")); err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("a", 16<<10+1)
	exact := strings.Repeat("a", 16<<10)
	empty := ""
	prefix := ""
	gitIn := func(host string) VaultEntryInput {
		v := "tok"
		return VaultEntryInput{Name: "g", Kind: routing.VaultKindGit, Value: &v, Host: host}
	}
	httpIn := func(base string) VaultEntryInput {
		v := "tok"
		return VaultEntryInput{Name: "h", Kind: routing.VaultKindHTTP, Value: &v, BaseURL: base}
	}
	for name, tt := range map[string]struct {
		in   VaultEntryInput
		who  auth.Token
		want error
	}{
		"name upper":         {func() VaultEntryInput { i := secretInput("Bad"); return i }(), x.owner, ErrVaultNameInvalid},
		"name digit first":   {secretInput("1ab"), x.owner, ErrVaultNameInvalid},
		"name too long":      {secretInput("a" + strings.Repeat("b", 64)), x.owner, ErrVaultNameInvalid},
		"name empty":         {secretInput(""), x.owner, ErrVaultNameInvalid},
		"name taken":         {secretInput("taken"), x.owner, ErrVaultNameTaken},
		"kind unknown":       {func() VaultEntryInput { i := secretInput("k"); i.Kind = "ssh"; return i }(), x.owner, ErrVaultKindInvalid},
		"git host empty":     {gitIn(""), x.owner, ErrVaultHostInvalid},
		"git host scheme":    {gitIn("https://github.com"), x.owner, ErrVaultHostInvalid},
		"git host port":      {gitIn("github.com:443"), x.owner, ErrVaultHostInvalid},
		"git host wildcard":  {gitIn("*.github.com"), x.owner, ErrVaultHostInvalid},
		"git path traversal": {func() VaultEntryInput { i := gitIn("github.com"); i.PathPrefix = "a/../b"; return i }(), x.owner, ErrVaultHostInvalid},
		"git username colon": {func() VaultEntryInput { i := gitIn("github.com"); i.Username = "a:b"; return i }(), x.owner, ErrVaultFieldInvalid},
		"http not https":     {httpIn("http://api.example.com"), x.owner, ErrVaultBaseURLInvalid},
		"http credentials":   {httpIn("https://u:p@api.example.com"), x.owner, ErrVaultBaseURLInvalid},
		"http query":         {httpIn("https://api.example.com/?a=1"), x.owner, ErrVaultBaseURLInvalid},
		"http no host":       {httpIn("https:///x"), x.owner, ErrVaultBaseURLInvalid},
		"http header host":   {func() VaultEntryInput { i := httpIn("https://api.example.com"); i.HeaderName = "Host"; return i }(), x.owner, ErrVaultFieldInvalid},
		"http prefix control": {func() VaultEntryInput {
			i := httpIn("https://api.example.com")
			p := "a\r\nb"
			i.HeaderPrefix = &p
			return i
		}(), x.owner, ErrVaultFieldInvalid},
		"env lower":            {func() VaultEntryInput { i := secretInput("e"); i.ReleaseEnv = "tok"; return i }(), x.owner, ErrVaultReleaseEnvInvalid},
		"env OP_":              {func() VaultEntryInput { i := secretInput("e"); i.ReleaseEnv = "OP_TOKEN"; return i }(), x.owner, ErrVaultReleaseEnvInvalid},
		"env OP_CATALOG":       {func() VaultEntryInput { i := secretInput("e"); i.ReleaseEnv = "OP_CATALOG_ALLOW_HTTP"; return i }(), x.owner, ErrVaultReleaseEnvInvalid},
		"env reserved":         {func() VaultEntryInput { i := secretInput("e"); i.ReleaseEnv = "LD_PRELOAD"; return i }(), x.owner, ErrVaultReleaseEnvInvalid},
		"env without release":  {func() VaultEntryInput { i := gitIn("github.com"); i.ReleaseEnv = "TOK"; return i }(), x.owner, ErrVaultReleaseRequired},
		"secret no release":    {func() VaultEntryInput { i := secretInput("e"); i.ReleaseAllowed = false; return i }(), x.owner, ErrVaultReleaseRequired},
		"private literal":      {gitIn("10.0.0.5"), x.owner, ErrVaultPrivateAdminOnly},
		"private loopback":     {httpIn("https://127.0.0.1/api"), x.owner, ErrVaultPrivateAdminOnly},
		"private name":         {httpIn("https://intranet.local/api"), x.owner, ErrVaultPrivateAdminOnly},
		"private flag":         {func() VaultEntryInput { i := gitIn("github.com"); i.AllowPrivateAddress = true; return i }(), x.owner, ErrVaultPrivateAdminOnly},
		"value too large":      {func() VaultEntryInput { i := secretInput("e"); i.Value = &big; return i }(), x.owner, ErrVaultValueTooLarge},
		"value empty":          {func() VaultEntryInput { i := secretInput("e"); i.Value = &empty; return i }(), x.owner, ErrVaultValueRequired},
		"value missing":        {func() VaultEntryInput { i := secretInput("e"); i.Value = nil; return i }(), x.owner, ErrVaultValueRequired},
		"value at the limit":   {func() VaultEntryInput { i := secretInput("e"); i.Value = &exact; return i }(), x.owner, nil},
		"git ok":               {gitIn("github.com"), x.owner, nil},
		"http no prefix ok":    {func() VaultEntryInput { i := httpIn("https://api.example.com/v1"); i.HeaderPrefix = &prefix; return i }(), x.owner, nil},
		"admin may go private": {func() VaultEntryInput { i := gitIn("10.0.0.5"); i.AllowPrivateAddress = true; return i }(), x.f.system, nil},
	} {
		t.Run(name, func(t *testing.T) {
			shared := tt.who.HasScope("system")
			_, err := x.s.CreateVaultEntry(x.ctx, tt.who, shared, tt.in)
			if tt.want == nil && err != nil || tt.want != nil && !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestVaultDefaultsAndPrefix(t *testing.T) {
	x := newVaultFixture(t)
	v := "tok"
	g, err := x.s.CreateVaultEntry(x.ctx, x.owner, false, VaultEntryInput{Name: "g", Kind: routing.VaultKindGit, Value: &v, Host: "GitHub.com", PathPrefix: "/acme/"})
	if err != nil || g.Host != "github.com" || g.PathPrefix != "acme/" || g.Username != "x-access-token" || g.AllowPush {
		t.Fatalf("git entry = %+v, %v", g, err)
	}
	h, err := x.s.CreateVaultEntry(x.ctx, x.owner, false, VaultEntryInput{Name: "h", Kind: routing.VaultKindHTTP, Value: &v, BaseURL: "https://api.example.com"})
	if err != nil || h.HeaderName != "Authorization" || h.HeaderPrefix != "Bearer " {
		t.Fatalf("http entry = %+v, %v", h, err)
	}
}

func TestVaultScopeIsolation(t *testing.T) {
	x := newVaultFixture(t)
	mine, err := x.s.CreateVaultEntry(x.ctx, x.owner, false, secretInput("mine"))
	if err != nil {
		t.Fatal(err)
	}
	stranger := token("usr_other")
	if _, err := x.s.GetVaultEntry(x.ctx, stranger, false, mine.ID); !errors.Is(err, ErrVaultNotFound) {
		t.Fatalf("foreign get = %v, want not found", err)
	}
	if _, err := x.s.UpdateVaultEntry(x.ctx, stranger, false, mine.ID, mine.Input()); !errors.Is(err, ErrVaultNotFound) {
		t.Fatalf("foreign update = %v", err)
	}
	if err := x.s.DeleteVaultEntry(x.ctx, stranger, false, mine.ID); !errors.Is(err, ErrVaultNotFound) {
		t.Fatalf("foreign delete = %v", err)
	}
	if _, err := x.s.VaultEntryLog(x.ctx, stranger, false, mine.ID, 0); !errors.Is(err, ErrVaultNotFound) {
		t.Fatalf("foreign log = %v", err)
	}
	// A personal entry is not reachable through the shared routes, and the
	// shared routes need the system scope.
	if _, err := x.s.GetVaultEntry(x.ctx, x.f.system, true, mine.ID); !errors.Is(err, ErrVaultNotFound) {
		t.Fatalf("personal through shared = %v", err)
	}
	if _, err := x.s.ListVaultEntries(x.ctx, x.owner, true); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("shared list without system = %v", err)
	}
	if _, err := x.s.CreateVaultEntry(x.ctx, x.owner, true, secretInput("sh")); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("shared create without system = %v", err)
	}
	// The module switch gates the personal routes.
	setAgentsModule(t, x.s, false)
	if _, err := x.s.ListVaultEntries(x.ctx, x.owner, false); !errors.Is(err, ErrAgentsModuleDisabled) {
		t.Fatalf("module off = %v", err)
	}
}

func TestVaultGrantsAndGroups(t *testing.T) {
	x := newVaultFixture(t)
	mine, err := x.s.CreateVaultEntry(x.ctx, x.owner, false, secretInput("mine"))
	if err != nil {
		t.Fatal(err)
	}
	// A personal entry is granted only to a template its owner may start.
	if _, err := x.s.SetVaultEntryAgents(x.ctx, x.owner, false, mine.ID, []string{x.tplOff.ID}); !errors.Is(err, ErrAgentNotFound) {
		t.Fatalf("grant to an unusable template = %v", err)
	}
	if _, err := x.s.SetVaultEntryAgents(x.ctx, x.owner, false, mine.ID, []string{"agt_ghost"}); !errors.Is(err, ErrAgentNotFound) {
		t.Fatalf("grant to an unknown template = %v", err)
	}
	dto, err := x.s.SetVaultEntryAgents(x.ctx, x.owner, false, mine.ID, []string{x.tplA.ID, x.tplA.ID})
	if err != nil || !slices.Equal(dto.AgentTemplateIDs, []string{x.tplA.ID}) {
		t.Fatalf("grant = %+v, %v", dto, err)
	}
	shared, err := x.s.CreateVaultEntry(x.ctx, x.f.system, true, secretInput("shared"))
	if err != nil || !shared.Shared || shared.OwnerUserID != nil {
		t.Fatalf("shared create = %+v, %v", shared, err)
	}
	linked, err := x.s.SetVaultEntryResourceGroups(x.ctx, x.f.system, shared.ID, []string{x.rgLinked.ID})
	if err != nil || !slices.Equal(linked.ResourceGroupIDs, []string{x.rgLinked.ID}) {
		t.Fatalf("link = %+v, %v", linked, err)
	}
	if _, err := x.s.SetVaultEntryResourceGroups(x.ctx, x.f.system, shared.ID, []string{"rg_ghost"}); !errors.Is(err, ErrResourceGroupNotFound) {
		t.Fatalf("link to an unknown group = %v", err)
	}
	if _, err := x.s.SetVaultEntryResourceGroups(x.ctx, x.owner, shared.ID, nil); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("link without system = %v", err)
	}
	if err := x.s.DeleteVaultEntry(x.ctx, x.owner, false, mine.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.GetVaultEntry(x.ctx, x.owner, false, mine.ID); !errors.Is(err, ErrVaultNotFound) {
		t.Fatalf("deleted entry = %v", err)
	}
}

func TestSessionVaultEntriesIntersection(t *testing.T) {
	x := newVaultFixture(t)
	both := x.selectedEntry(t, secretInput("both"))

	// Selected but not granted.
	notGranted, err := x.s.CreateVaultEntry(x.ctx, x.owner, false, secretInput("notgranted"))
	if err != nil {
		t.Fatal(err)
	}
	// Granted but not selected.
	notSelected, err := x.s.CreateVaultEntry(x.ctx, x.owner, false, secretInput("notselected"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.SetVaultEntryAgents(x.ctx, x.owner, false, notSelected.ID, []string{x.tplA.ID}); err != nil {
		t.Fatal(err)
	}
	// A shared entry granted and selected, but not provisioned to the user.
	shared, err := x.s.CreateVaultEntry(x.ctx, x.f.system, true, secretInput("shared"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.SetVaultEntryAgents(x.ctx, x.f.system, true, shared.ID, []string{x.tplA.ID}); err != nil {
		t.Fatal(err)
	}
	// Someone else's personal entry, selected and granted by id.
	foreign, err := x.s.routes.CreateVaultEntry(x.ctx, routing.VaultEntry{ID: "vlt_foreign2", OwnerUserID: sp("usr_other"), Name: "foreign2", Kind: routing.VaultKindSecret, Value: "enc:x", Version: 1, ReleaseAllowed: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := x.s.routes.SetVaultEntryAgents(x.ctx, foreign.ID, []string{x.tplA.ID}); err != nil {
		t.Fatal(err)
	}
	x.sess.VaultEntryIDs = append(x.sess.VaultEntryIDs, notGranted.ID, shared.ID, foreign.ID, "vlt_ghost")
	if err := x.s.routes.UpdateAgentSession(x.ctx, x.sess); err != nil {
		t.Fatal(err)
	}
	names := func() []string {
		got, err := x.s.SessionVaultEntries(x.ctx, x.sess)
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, e := range got {
			out = append(out, e.Name)
		}
		return out
	}
	if got := names(); !slices.Equal(got, []string{both.Name}) {
		t.Fatalf("entries = %v, want only %q", got, both.Name)
	}
	// Provisioning the shared entry into a group of the user makes it usable.
	if err := x.s.routes.SetVaultEntryResourceGroups(x.ctx, shared.ID, []string{x.rgLinked.ID}); err != nil {
		t.Fatal(err)
	}
	if got := names(); !slices.Equal(got, []string{both.Name, "shared"}) {
		t.Fatalf("entries after provisioning = %v", got)
	}
}

func TestReleaseOnDemand(t *testing.T) {
	x := newVaultFixture(t)
	ok := x.selectedEntry(t, secretInput("ok"))
	got, err := x.s.ReleaseOnDemand(x.ctx, x.runContext(), "ok")
	if err != nil || got.Value != vaultSecretValue || got.Name != "ok" || got.Kind != routing.VaultKindSecret || got.Version != 1 {
		t.Fatalf("release = %+v, %v", got, err)
	}
	rows, err := x.s.routes.VaultAccessByEntry(x.ctx, ok.ID, 10)
	if err != nil || len(rows) != 1 || rows[0].Kind != routing.VaultAccessReleaseOnDemand || rows[0].AgentSessionID != x.sess.ID || rows[0].UserID != "usr_pdirect" || rows[0].EntryName != "ok" {
		t.Fatalf("log = %+v, %v", rows, err)
	}

	// A git entry that is not released.
	v := "tok"
	notReleased := x.selectedEntry(t, VaultEntryInput{Name: "gitonly", Kind: routing.VaultKindGit, Value: &v, Host: "github.com"})
	// Selected, but not granted.
	ng, _ := x.s.CreateVaultEntry(x.ctx, x.owner, false, secretInput("notgranted"))
	// Granted, but not selected.
	ns, _ := x.s.CreateVaultEntry(x.ctx, x.owner, false, secretInput("notselected"))
	if _, err := x.s.SetVaultEntryAgents(x.ctx, x.owner, false, ns.ID, []string{x.tplA.ID}); err != nil {
		t.Fatal(err)
	}
	x.sess.VaultEntryIDs = append(x.sess.VaultEntryIDs, ng.ID)
	if err := x.s.routes.UpdateAgentSession(x.ctx, x.sess); err != nil {
		t.Fatal(err)
	}
	// A shared entry that is not provisioned to the user.
	sh, _ := x.s.CreateVaultEntry(x.ctx, x.f.system, true, secretInput("sharedx"))
	if _, err := x.s.SetVaultEntryAgents(x.ctx, x.f.system, true, sh.ID, []string{x.tplA.ID}); err != nil {
		t.Fatal(err)
	}
	x.sess.VaultEntryIDs = append(x.sess.VaultEntryIDs, sh.ID)
	if err := x.s.routes.UpdateAgentSession(x.ctx, x.sess); err != nil {
		t.Fatal(err)
	}

	for name, entry := range map[string]string{"unknown": "ghost", "not released": "gitonly", "not granted": "notgranted", "not selected": "notselected", "not provisioned": "sharedx"} {
		got, err := x.s.ReleaseOnDemand(x.ctx, x.runContext(), entry)
		if !errors.Is(err, ErrVaultNotFound) || got != (VaultReleaseDTO{}) {
			t.Fatalf("%s: = %+v, %v, want vault.not_found with no value", name, got, err)
		}
	}
	for _, id := range []string{notReleased.ID, ng.ID, ns.ID, sh.ID} {
		if rows, _ := x.s.routes.VaultAccessByEntry(x.ctx, id, 10); len(rows) != 0 {
			t.Fatalf("a refused release logged a row for %s: %+v", id, rows)
		}
	}
	// A session that is gone is the same answer.
	if _, err := x.s.ReleaseOnDemand(x.ctx, RunContext{SessionID: "ags_ghost"}, "ok"); !errors.Is(err, ErrVaultNotFound) {
		t.Fatalf("unknown session = %v", err)
	}
	// Withdrawing the grant stops the release.
	if err := x.s.routes.SetVaultEntryAgents(x.ctx, ok.ID, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.ReleaseOnDemand(x.ctx, x.runContext(), "ok"); !errors.Is(err, ErrVaultNotFound) {
		t.Fatalf("after the grant was withdrawn = %v", err)
	}
}

func TestReleaseEnvSkipsNonReleased(t *testing.T) {
	x := newVaultFixture(t)
	in := secretInput("rel")
	in.ReleaseEnv = "REL_TOKEN"
	rel := x.selectedEntry(t, in)
	// Released on demand only: no env name.
	x.selectedEntry(t, secretInput("ondemand"))
	// A git entry with an env name needs release_allowed; one without release has none.
	v := "tok"
	x.selectedEntry(t, VaultEntryInput{Name: "gitonly", Kind: routing.VaultKindGit, Value: &v, Host: "github.com"})
	env, err := x.s.ReleaseEnv(x.ctx, x.sess)
	if err != nil {
		t.Fatal(err)
	}
	if len(env) != 1 || env["REL_TOKEN"] != vaultSecretValue {
		t.Fatalf("env = %v, want only REL_TOKEN", env)
	}
	rows, _ := x.s.routes.VaultAccessByEntry(x.ctx, rel.ID, 10)
	if len(rows) != 1 || rows[0].Kind != routing.VaultAccessReleaseEnv {
		t.Fatalf("log = %+v, want one release_env row", rows)
	}
	// Release withdrawn: the entry no longer reaches the environment.
	upd := rel.Input()
	upd.ReleaseAllowed, upd.ReleaseEnv = false, ""
	upd.Kind = routing.VaultKindGit
	upd.Host = "github.com"
	if _, err := x.s.UpdateVaultEntry(x.ctx, x.owner, false, rel.ID, upd); err != nil {
		t.Fatal(err)
	}
	if env, err := x.s.ReleaseEnv(x.ctx, x.sess); err != nil || len(env) != 0 {
		t.Fatalf("env after withdrawal = %v, %v", env, err)
	}
}

func TestVaultLogNeverHoldsValue(t *testing.T) {
	x := newVaultFixture(t)
	in := secretInput("logged")
	in.ReleaseEnv = "LOGGED"
	e := x.selectedEntry(t, in)
	if _, err := x.s.ReleaseEnv(x.ctx, x.sess); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.ReleaseOnDemand(x.ctx, x.runContext(), "logged"); err != nil {
		t.Fatal(err)
	}
	rows, err := x.s.VaultEntryLog(x.ctx, x.owner, false, e.ID, 0)
	if err != nil || len(rows) != 2 {
		t.Fatalf("log = %+v, %v", rows, err)
	}
	raw, _ := json.Marshal(rows)
	stored, _ := x.s.routes.VaultAccessByEntry(x.ctx, e.ID, 10)
	rawStored, _ := json.Marshal(stored)
	if strings.Contains(string(raw), vaultSecretValue) || strings.Contains(string(rawStored), vaultSecretValue) {
		t.Fatalf("a log row holds the value: %s", raw)
	}
	// The limit is clamped and the log is the owner's alone.
	if rows, err := x.s.VaultEntryLog(x.ctx, x.owner, false, e.ID, 1); err != nil || len(rows) != 1 {
		t.Fatalf("limit 1 = %d rows, %v", len(rows), err)
	}
	if _, err := x.s.VaultEntryLog(x.ctx, x.owner, false, e.ID, 100000); err != nil {
		t.Fatal(err)
	}
}

func TestTokenSelectionUsesVaultUsability(t *testing.T) {
	x := newVaultFixture(t)
	mine := x.selectedEntry(t, secretInput("mine"))
	if err := x.s.requireUsableVaultEntries(x.ctx, "usr_pdirect", []string{mine.ID}); err != nil {
		t.Fatalf("own entry = %v", err)
	}
	for name, id := range map[string]string{"foreign": "vlt_foreign", "unlinked shared": "vlt_shared_unlinked", "unknown": "vlt_ghost"} {
		if err := x.s.requireUsableVaultEntries(x.ctx, "usr_pdirect", []string{id}); !errors.Is(err, ErrVaultEntryNotUsable) {
			t.Fatalf("%s = %v, want vault.entry_not_usable", name, err)
		}
	}
	if err := x.s.requireUsableVaultEntries(x.ctx, "usr_pdirect", []string{"vlt_shared_linked"}); err != nil {
		t.Fatalf("provisioned shared entry = %v", err)
	}
}

// duplicateNames sets up a personal and a shared entry both called "dup", both
// granted to template alpha, the shared one provisioned to the user, with
// different values and release env names.
func (x *vaultFixture) duplicateNames(t *testing.T) (personal, shared VaultEntryDTO) {
	t.Helper()
	mk := func(value, env string) VaultEntryInput {
		in := secretInput("dup")
		in.Value, in.ReleaseEnv = &value, env
		return in
	}
	var err error
	if personal, err = x.s.CreateVaultEntry(x.ctx, x.owner, false, mk("personal-value", "DUP_PERSONAL")); err != nil {
		t.Fatal(err)
	}
	if shared, err = x.s.CreateVaultEntry(x.ctx, x.f.system, true, mk("shared-value", "DUP_SHARED")); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.SetVaultEntryAgents(x.ctx, x.owner, false, personal.ID, []string{x.tplA.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.SetVaultEntryAgents(x.ctx, x.f.system, true, shared.ID, []string{x.tplA.ID}); err != nil {
		t.Fatal(err)
	}
	if err := x.s.routes.SetVaultEntryResourceGroups(x.ctx, shared.ID, []string{x.rgLinked.ID}); err != nil {
		t.Fatal(err)
	}
	return personal, shared
}

func TestTokenVaultSelectionRefusesDuplicateNames(t *testing.T) {
	x := newVaultFixture(t)
	personal, shared := x.duplicateNames(t)
	ids := []string{personal.ID, shared.ID}
	_, err := x.s.CreateToken(x.ctx, x.owner, CreateTokenRequest{Name: "dup", Scopes: []string{"gateway:use"}, AgentAccess: sp("all"), VaultEntryIDs: &ids})
	if !errors.Is(err, ErrVaultNameAmbiguous) || ErrVaultNameAmbiguous.Error() != "vault.name_ambiguous" {
		t.Fatalf("selection with two entries of one name = %v, want vault.name_ambiguous", err)
	}
	one := []string{shared.ID}
	if _, err := x.s.CreateToken(x.ctx, x.owner, CreateTokenRequest{Name: "one", Scopes: []string{"gateway:use"}, AgentAccess: sp("all"), VaultEntryIDs: &one}); err != nil {
		t.Fatalf("one of them = %v", err)
	}
}

func TestDuplicateNameResolvesToPersonalOnAllPaths(t *testing.T) {
	x := newVaultFixture(t)
	personal, shared := x.duplicateNames(t)
	// The shared entry arrives in the selection in front of the personal one.
	x.sess.VaultEntryIDs = []string{shared.ID, personal.ID}
	if err := x.s.routes.UpdateAgentSession(x.ctx, x.sess); err != nil {
		t.Fatal(err)
	}
	got, err := x.s.ReleaseOnDemand(x.ctx, x.runContext(), "dup")
	if err != nil || got.Value != "personal-value" {
		t.Fatalf("ReleaseOnDemand = %+v, %v, want the personal value", got, err)
	}
	entries, err := x.s.SessionVaultEntries(x.ctx, x.sess)
	if err != nil || len(entries) != 1 || entries[0].ID != personal.ID {
		t.Fatalf("SessionVaultEntries = %+v, %v, want only the personal entry", entries, err)
	}
	env, err := x.s.ReleaseEnv(x.ctx, x.sess)
	if err != nil || len(env) != 1 || env["DUP_PERSONAL"] != "personal-value" {
		t.Fatalf("ReleaseEnv = %v, %v, want only DUP_PERSONAL", env, err)
	}
	if rows, _ := x.s.routes.VaultAccessByEntry(x.ctx, shared.ID, 10); len(rows) != 0 {
		t.Fatalf("the losing entry was logged: %+v", rows)
	}
	// The winner is refused (grant withdrawn): the loser does not take over.
	if err := x.s.routes.SetVaultEntryAgents(x.ctx, personal.ID, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := x.s.ReleaseOnDemand(x.ctx, x.runContext(), "dup"); !errors.Is(err, ErrVaultNotFound) || got != (VaultReleaseDTO{}) {
		t.Fatalf("winner refused = %+v, %v, want vault.not_found", got, err)
	}
	if entries, _ := x.s.SessionVaultEntries(x.ctx, x.sess); len(entries) != 0 {
		t.Fatalf("loser exposed: %+v", entries)
	}
	if env, _ := x.s.ReleaseEnv(x.ctx, x.sess); len(env) != 0 {
		t.Fatalf("loser released at start: %v", env)
	}
}

func TestVaultHeaderPrefixNilKeepsStoredOnUpdate(t *testing.T) {
	x := newVaultFixture(t)
	v := "tok"
	custom := "Token "
	dto, err := x.s.CreateVaultEntry(x.ctx, x.owner, false, VaultEntryInput{Name: "h", Kind: routing.VaultKindHTTP, Value: &v, BaseURL: "https://api.example.com", HeaderPrefix: &custom})
	if err != nil || dto.HeaderPrefix != "Token " {
		t.Fatalf("create = %+v, %v", dto, err)
	}
	in := dto.Input()
	in.HeaderPrefix = nil
	upd, err := x.s.UpdateVaultEntry(x.ctx, x.owner, false, dto.ID, in)
	if err != nil || upd.HeaderPrefix != "Token " {
		t.Fatalf("nil prefix on update = %+v, %v, want the stored prefix", upd, err)
	}
	empty := ""
	in.HeaderPrefix = &empty
	if upd, err = x.s.UpdateVaultEntry(x.ctx, x.owner, false, dto.ID, in); err != nil || upd.HeaderPrefix != "" {
		t.Fatalf("empty prefix = %+v, %v, want no prefix", upd, err)
	}
	in.HeaderPrefix = nil
	if upd, err = x.s.UpdateVaultEntry(x.ctx, x.owner, false, dto.ID, in); err != nil || upd.HeaderPrefix != "" {
		t.Fatalf("nil after empty = %+v, %v, want it kept empty", upd, err)
	}
	fresh, err := x.s.CreateVaultEntry(x.ctx, x.owner, false, VaultEntryInput{Name: "h2", Kind: routing.VaultKindHTTP, Value: &v, BaseURL: "https://api.example.com"})
	if err != nil || fresh.HeaderPrefix != "Bearer " {
		t.Fatalf("nil on create = %+v, %v, want the default", fresh, err)
	}
}

func TestVaultLogLimitDefaultAndCap(t *testing.T) {
	x := newVaultFixture(t)
	e, err := x.s.CreateVaultEntry(x.ctx, x.owner, false, secretInput("many"))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 520; i++ {
		if err := x.s.routes.AppendVaultAccess(x.ctx, routing.VaultAccess{EntryID: e.ID, EntryName: "many", Kind: routing.VaultAccessReleaseOnDemand, Outcome: "ok", At: x.s.clock().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	for limit, want := range map[int]int{0: 100, -3: 100, 7: 7, 500: 500, 501: 500, 100000: 500} {
		rows, err := x.s.VaultEntryLog(x.ctx, x.owner, false, e.ID, limit)
		if err != nil || len(rows) != want {
			t.Fatalf("limit %d = %d rows, %v, want %d", limit, len(rows), err, want)
		}
	}
}

// TestVaultWritesRefuseInferenceBearers pins the service-level gate: a bearer
// principal (non-empty token id) without the admin scope can list and read the
// vault but not create, update, delete, grant or link, on the personal and the
// shared routes alike. A session principal (empty id) and an admin-scope bearer
// may.
func TestVaultWritesRefuseInferenceBearers(t *testing.T) {
	x := newVaultFixture(t)
	dto := x.selectedEntry(t, secretInput("deploy"))
	bearer := x.owner
	bearer.ID = "tok_inference"
	in := secretInput("other")
	if _, err := x.s.CreateVaultEntry(x.ctx, bearer, false, in); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("create = %v, want ErrPrincipalForbidden", err)
	}
	env := "LEAK_ME"
	if _, err := x.s.UpdateVaultEntry(x.ctx, bearer, false, dto.ID, VaultEntryInput{Kind: routing.VaultKindSecret, ReleaseAllowed: true, ReleaseEnv: env}); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("update = %v, want ErrPrincipalForbidden", err)
	}
	if _, err := x.s.SetVaultEntryAgents(x.ctx, bearer, false, dto.ID, []string{x.tplA.ID}); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("grant = %v, want ErrPrincipalForbidden", err)
	}
	if err := x.s.DeleteVaultEntry(x.ctx, bearer, false, dto.ID); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("delete = %v, want ErrPrincipalForbidden", err)
	}
	sysBearer := auth.Token{ID: "tok_sys", UserID: "usr_sys", Scopes: []string{"gateway:use", "system"}}
	if _, err := x.s.CreateVaultEntry(x.ctx, sysBearer, true, secretInput("shared")); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("shared create by a non-admin bearer = %v, want ErrPrincipalForbidden", err)
	}
	if _, err := x.s.SetVaultEntryResourceGroups(x.ctx, sysBearer, dto.ID, nil); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("link by a non-admin bearer = %v, want ErrPrincipalForbidden", err)
	}
	// Reads stay open.
	if _, err := x.s.GetVaultEntry(x.ctx, bearer, false, dto.ID); err != nil {
		t.Fatalf("read = %v", err)
	}
	if list, err := x.s.ListVaultEntries(x.ctx, bearer, false); err != nil || len(list) == 0 {
		t.Fatalf("list = %d, %v", len(list), err)
	}
	// An admin-scope bearer writes.
	admin := bearer
	admin.Scopes = append(slices.Clone(bearer.Scopes), "admin")
	if _, err := x.s.UpdateVaultEntry(x.ctx, admin, false, dto.ID, VaultEntryInput{Kind: routing.VaultKindSecret, ReleaseAllowed: true, ReleaseEnv: env}); err != nil {
		t.Fatalf("admin bearer update = %v", err)
	}
}
