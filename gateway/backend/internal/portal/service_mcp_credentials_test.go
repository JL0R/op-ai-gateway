// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/storeerr"
	"strings"
	"testing"
)

// perUserServer creates a per_user container server with the credential fields
// api_key (required, env API_KEY) and region (optional, env REGION) and links
// it into rgLinked, so usr_pdirect, usr_pgroup and svc_linked are granted it.
func (x *mcpContainerFixture) perUserServer(t *testing.T) McpServerDTO {
	t.Helper()
	c := x.container(t, routing.WorkloadTypeMcp, nil)
	doc := `{"identity":"per_user","user_credentials":[` + credField("api_key", "API_KEY", true) + `,` + credField("region", "REGION", false) + `]}`
	srv, err := x.createServer(x.wlCM, c.ID, "peruser", doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := x.s.SetMcpServerResourceGroups(x.ctx, x.f.owner, srv.ID, []string{x.rgLinked.ID}); err != nil {
		t.Fatal(err)
	}
	return srv
}

func TestMyMcpConnections(t *testing.T) {
	x := newMcpContainerFixture(t)
	srv := x.perUserServer(t)
	// A shared container server and a built-in are granted too, but are not connections.
	shared := x.container(t, routing.WorkloadTypeMcp, nil)
	sharedSrv, err := x.createServer(x.wlCM, shared.ID, "shared", `{"identity":"jwt"}`)
	if err != nil {
		t.Fatal(err)
	}
	builtin := x.create(t, "search", mcpconf.KindWebSearch, webSettings(""))
	noFields := x.container(t, routing.WorkloadTypeMcp, nil)
	noFieldsSrv, err := x.createServer(x.wlCM, noFields.ID, "nofields", `{"identity":"per_user"}`)
	if err != nil {
		t.Fatal(err)
	}
	if err := x.s.SetMcpServerResourceGroups(x.ctx, x.f.owner, sharedSrv.ID, []string{x.rgLinked.ID}); err != nil {
		t.Fatal(err)
	}
	if err := x.s.SetMcpServerResourceGroups(x.ctx, x.f.owner, builtin.ID, []string{x.rgLinked.ID}); err != nil {
		t.Fatal(err)
	}
	if err := x.s.SetMcpServerResourceGroups(x.ctx, x.f.owner, noFieldsSrv.ID, []string{x.rgLinked.ID}); err != nil {
		t.Fatal(err)
	}

	user := token("usr_pdirect")
	list, err := x.s.MyMcpConnections(x.ctx, user)
	if err != nil || len(list) != 1 || list[0].ServerID != srv.ID || list[0].Slug != "peruser" {
		t.Fatalf("connections = %+v, %v; want only the per_user server with fields", list, err)
	}
	want := []McpCredentialFieldDTO{{Name: "api_key", Label: "API_KEY", Required: true}, {Name: "region", Label: "REGION"}}
	if !equalFields(list[0].Fields, want) {
		t.Fatalf("fields = %+v, want %+v", list[0].Fields, want)
	}
	// Not granted: nothing. A service principal has no credential store.
	if got, err := x.s.MyMcpConnections(x.ctx, token("usr_punlink")); err != nil || len(got) != 0 {
		t.Fatalf("ungranted user = %+v, %v", got, err)
	}
	svc := serviceTokenPrincipal("svc_linked")
	if got, err := x.s.MyMcpConnections(x.ctx, svc); err != nil || len(got) != 0 {
		t.Fatalf("service = %+v, %v", got, err)
	}
	if _, err := x.s.SetMyMcpCredentials(x.ctx, svc, srv.ID, map[string]*string{"api_key": ptr("k")}); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("service write = %v, want ErrPrincipalForbidden", err)
	}

	// Writing: values are sealed, never returned; only set flags show.
	dto, err := x.s.SetMyMcpCredentials(x.ctx, user, srv.ID, map[string]*string{"api_key": ptr("sk-plain-1"), "region": ptr("eu")})
	if err != nil {
		t.Fatal(err)
	}
	if !dto.Fields[0].Set || !dto.Fields[1].Set {
		t.Fatalf("after set = %+v", dto.Fields)
	}
	raw, _ := json.Marshal(dto)
	if strings.Contains(string(raw), "sk-plain-1") {
		t.Fatalf("the DTO leaks a value: %s", raw)
	}
	row, err := x.s.routes.McpUserCredentials(x.ctx, "usr_pdirect", srv.ID)
	if err != nil || row.Version != 1 {
		t.Fatalf("row = %+v, %v; want version 1", row, err)
	}
	var stored map[string]string
	if err := json.Unmarshal(row.Values, &stored); err != nil {
		t.Fatal(err)
	}
	for name, v := range stored {
		if !strings.HasPrefix(v, "enc:") || strings.Contains(v, "sk-plain-1") {
			t.Errorf("value %s is not sealed: %q", name, v)
		}
	}
	if plain, err := capture.OpenSecret(x.s.cipher, stored["api_key"]); err != nil || plain != "sk-plain-1" {
		t.Fatalf("opened api_key = %q, %v", plain, err)
	}
	// nil keeps, "" clears; the version grows on every change and not on a no-op.
	if _, err := x.s.SetMyMcpCredentials(x.ctx, user, srv.ID, map[string]*string{"api_key": nil, "region": ptr("")}); err != nil {
		t.Fatal(err)
	}
	row, _ = x.s.routes.McpUserCredentials(x.ctx, "usr_pdirect", srv.ID)
	if row.Version != 2 {
		t.Fatalf("version after a clear = %d, want 2", row.Version)
	}
	stored = map[string]string{}
	_ = json.Unmarshal(row.Values, &stored)
	if _, has := stored["region"]; has || stored["api_key"] == "" {
		t.Fatalf("stored after clear = %v; want api_key kept, region gone", stored)
	}
	dto, _ = x.s.SetMyMcpCredentials(x.ctx, user, srv.ID, map[string]*string{"api_key": nil})
	if row, _ = x.s.routes.McpUserCredentials(x.ctx, "usr_pdirect", srv.ID); row.Version != 2 {
		t.Fatalf("a keep-only write bumped the version to %d", row.Version)
	}
	if !dto.Fields[0].Set || dto.Fields[1].Set {
		t.Fatalf("flags after keep = %+v", dto.Fields)
	}
	if _, err := x.s.SetMyMcpCredentials(x.ctx, user, srv.ID, map[string]*string{"api_key": ptr("sk-2")}); err != nil {
		t.Fatal(err)
	}
	if row, _ = x.s.routes.McpUserCredentials(x.ctx, "usr_pdirect", srv.ID); row.Version != 3 {
		t.Fatalf("version after a new value = %d, want 3", row.Version)
	}
	// Clearing everything keeps the row (and so the version history).
	if _, err := x.s.SetMyMcpCredentials(x.ctx, user, srv.ID, map[string]*string{"api_key": ptr("")}); err != nil {
		t.Fatal(err)
	}
	if row, err = x.s.routes.McpUserCredentials(x.ctx, "usr_pdirect", srv.ID); err != nil || row.Version != 4 {
		t.Fatalf("after clearing all = %+v, %v", row, err)
	}

	// Refusals.
	bad := map[string]map[string]*string{
		"undeclared name": {"nope": ptr("x")},
		"line break":      {"api_key": ptr("a\nb")},
		"too long":        {"api_key": ptr(strings.Repeat("x", 4097))},
		// The agent refuses every control character but tab in an instance
		// environment value, so such a value would fail every call.
		"NUL":    {"api_key": ptr("a\x00b")},
		"escape": {"api_key": ptr("a\x1bb")},
		"DEL":    {"api_key": ptr("a\x7fb")},
	}
	for name, vals := range bad {
		if _, err := x.s.SetMyMcpCredentials(x.ctx, user, srv.ID, vals); !errors.Is(err, ErrMcpCredentialsInvalid) {
			t.Errorf("%s = %v, want ErrMcpCredentialsInvalid", name, err)
		}
	}
	if _, err := x.s.SetMyMcpCredentials(x.ctx, user, srv.ID, map[string]*string{"region": ptr("eu\twest")}); err != nil {
		t.Errorf("a tab is allowed: %v", err)
	}
	for name, id := range map[string]string{"shared server": sharedSrv.ID, "built-in": builtin.ID, "no fields": noFieldsSrv.ID, "unknown": "mcp_ghost"} {
		if _, err := x.s.SetMyMcpCredentials(x.ctx, user, id, map[string]*string{"api_key": ptr("x")}); !errors.Is(err, ErrMcpServerNotFound) {
			t.Errorf("%s = %v, want ErrMcpServerNotFound", name, err)
		}
	}
	if _, err := x.s.SetMyMcpCredentials(x.ctx, token("usr_punlink"), srv.ID, map[string]*string{"api_key": ptr("x")}); !errors.Is(err, ErrMcpServerNotFound) {
		t.Errorf("not granted = %v, want ErrMcpServerNotFound", err)
	}
	setMcpModule(t, x.s, false)
	if _, err := x.s.MyMcpConnections(x.ctx, user); !errors.Is(err, ErrMcpModuleDisabled) {
		t.Errorf("module off = %v", err)
	}
}

func equalFields(a, b []McpCredentialFieldDTO) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestMcpInstanceEnv(t *testing.T) {
	x := newMcpContainerFixture(t)
	srvDTO := x.perUserServer(t)
	srv, err := x.s.routes.McpServer(x.ctx, srvDTO.ID)
	if err != nil {
		t.Fatal(err)
	}
	user := token("usr_pgroup")

	// A missing required field.
	if _, _, _, err := x.s.McpInstanceEnv(x.ctx, user, srv); !errors.Is(err, ErrMcpCredentialsMissing) {
		t.Fatalf("no credentials = %v, want ErrMcpCredentialsMissing", err)
	}
	if _, err := x.s.SetMyMcpCredentials(x.ctx, user, srv.ID, map[string]*string{"region": ptr("eu")}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := x.s.McpInstanceEnv(x.ctx, user, srv); !errors.Is(err, ErrMcpCredentialsMissing) {
		t.Fatalf("only the optional field = %v, want ErrMcpCredentialsMissing", err)
	}
	if _, err := x.s.SetMyMcpCredentials(x.ctx, user, srv.ID, map[string]*string{"api_key": ptr("sk-live")}); err != nil {
		t.Fatal(err)
	}
	env, version, hash, err := x.s.McpInstanceEnv(x.ctx, user, srv)
	if err != nil {
		t.Fatal(err)
	}
	// usr_pgroup is a member of the user group UG and the admin group AG.
	wantEnv := map[string]string{
		"OP_USER_ID": "usr_pgroup", "OP_USER_EMAIL": "usr_pgroup@example.test", "OP_USER_NAME": "usr_pgroup",
		"OP_USER_GROUPS": "AG,UG", "API_KEY": "sk-live", "REGION": "eu",
	}
	if len(env) != len(wantEnv) {
		t.Fatalf("env = %v, want %v", env, wantEnv)
	}
	for k, v := range wantEnv {
		if env[k] != v {
			t.Errorf("env[%s] = %q, want %q", k, env[k], v)
		}
	}
	if version != 2 {
		t.Errorf("credentials version = %d, want 2 (two writes)", version)
	}
	sum := sha256.Sum256([]byte("usr_pgroup@example.test\nusr_pgroup\nAG,UG"))
	if hash != hex.EncodeToString(sum[:]) {
		t.Errorf("identity hash = %s", hash)
	}
	// A changed credential changes the version; an optional field may stay unset.
	if _, err := x.s.SetMyMcpCredentials(x.ctx, user, srv.ID, map[string]*string{"region": ptr("")}); err != nil {
		t.Fatal(err)
	}
	env, version, _, err = x.s.McpInstanceEnv(x.ctx, user, srv)
	if err != nil || version != 3 || env["REGION"] != "" || env["API_KEY"] != "sk-live" {
		t.Fatalf("after clearing the optional field: env = %v, version %d, %v", env, version, err)
	}
	if _, ok := env["REGION"]; ok {
		t.Error("an unset optional field still appears in the environment")
	}
	// Service principals and shared servers have no instance environment.
	if _, _, _, err := x.s.McpInstanceEnv(x.ctx, serviceTokenPrincipal("svc_linked"), srv); !errors.Is(err, ErrPrincipalForbidden) {
		t.Errorf("service = %v, want ErrPrincipalForbidden", err)
	}
	if _, _, _, err := x.s.McpInstanceEnv(x.ctx, user, routing.McpServer{Kind: mcpconf.KindWebSearch}); !errors.Is(err, ErrMcpKindInvalid) {
		t.Errorf("built-in = %v, want ErrMcpKindInvalid", err)
	}
}

// racingCredentials makes the first compare-and-set lose: a competing write of
// another field lands just before it, as a second request would.
type racingCredentials struct {
	routing.Store
	once    bool
	compete func()
	casTry  int
}

func (r *racingCredentials) PutMcpUserCredentialsIf(ctx context.Context, c routing.McpUserCredentials, v int) (routing.McpUserCredentials, error) {
	r.casTry++
	if !r.once {
		r.once = true
		r.compete()
	}
	return r.Store.PutMcpUserCredentialsIf(ctx, c, v)
}

func TestSetMyMcpCredentialsKeepsConcurrentWrite(t *testing.T) {
	x := newMcpContainerFixture(t)
	srv := x.perUserServer(t)
	user := token("usr_pdirect")
	real := x.s.routes
	race := &racingCredentials{Store: real}
	race.compete = func() {
		// The competing request stores region between our read and our write.
		sealed, err := capture.SealSecret(x.s.cipher, x.s.settingsVolatile, "eu")
		if err != nil {
			t.Error(err)
			return
		}
		raw, _ := json.Marshal(map[string]string{"region": sealed})
		if _, err := real.PutMcpUserCredentialsIf(x.ctx, routing.McpUserCredentials{UserID: "usr_pdirect", ServerID: srv.ID, Values: raw, UpdatedAt: x.e.now}, 0); err != nil {
			t.Error(err)
		}
	}
	x.s.routes = race
	dto, err := x.s.SetMyMcpCredentials(x.ctx, user, srv.ID, map[string]*string{"api_key": ptr("sk-1")})
	if err != nil {
		t.Fatal(err)
	}
	if race.casTry != 2 || !dto.Fields[0].Set || !dto.Fields[1].Set {
		t.Fatalf("tries = %d, fields = %+v; want one retry that keeps the competing region", race.casTry, dto.Fields)
	}
	row, _ := real.McpUserCredentials(x.ctx, "usr_pdirect", srv.ID)
	var stored map[string]string
	_ = json.Unmarshal(row.Values, &stored)
	if stored["api_key"] == "" || stored["region"] == "" || row.Version != 2 {
		t.Fatalf("stored = %v version %d; want both values and version 2", stored, row.Version)
	}
}

// alwaysConflicting refuses every compare-and-set, as a write contended on
// every attempt would.
type alwaysConflicting struct {
	routing.Store
	tries int
}

func (a *alwaysConflicting) PutMcpUserCredentialsIf(context.Context, routing.McpUserCredentials, int) (routing.McpUserCredentials, error) {
	a.tries++
	return routing.McpUserCredentials{}, storeerr.ErrConflict
}

// TestSetMyMcpCredentialsContendedIsConflict: a write still contended after
// every retry is the retryable ErrMcpCredentialsConflict (409), not the raw
// store conflict that ends as a 500.
func TestSetMyMcpCredentialsContendedIsConflict(t *testing.T) {
	x := newMcpContainerFixture(t)
	srv := x.perUserServer(t)
	busy := &alwaysConflicting{Store: x.s.routes}
	x.s.routes = busy
	_, err := x.s.SetMyMcpCredentials(x.ctx, token("usr_pdirect"), srv.ID, map[string]*string{"api_key": ptr("sk-1")})
	if !errors.Is(err, ErrMcpCredentialsConflict) {
		t.Fatalf("err = %v, want ErrMcpCredentialsConflict", err)
	}
	if busy.tries != maxMcpCredentialWriteTries+1 {
		t.Fatalf("tries = %d, want %d", busy.tries, maxMcpCredentialWriteTries+1)
	}
}
