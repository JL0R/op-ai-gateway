// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package copilotcli

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway-connect/internal/fsx"
	"op-ai-gateway-connect/internal/gatewayapi"
	"op-ai-gateway-connect/internal/jsonobj"
	"op-ai-gateway-connect/internal/target"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const testToken = "tok-123"

// gateway is a loopback fake of GET /v1/models that records the request
// URIs and Authorization headers it saw.
type gateway struct {
	mu    sync.Mutex
	rows  []map[string]any
	uris  []string
	auths []string
	url   string
}

func newGateway(t *testing.T, rows []map[string]any) *gateway {
	t.Helper()
	g := &gateway{rows: rows}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.uris = append(g.uris, r.URL.RequestURI())
		g.auths = append(g.auths, r.Header.Get("Authorization"))
		rows := g.rows
		g.mu.Unlock()
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": rows})
	}))
	t.Cleanup(srv.Close)
	g.url = srv.URL
	return g
}

func (g *gateway) setRows(rows []map[string]any) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.rows = rows
}

func (g *gateway) seen() (uris, auths []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.uris), slices.Clone(g.auths)
}

// threeWires has one chat model per wire plus a row Copilot must not list.
func threeWires() []map[string]any {
	return []map[string]any{
		{
			"id": "claude-x", "kind": "chat", "capabilities": map[string]any{"vision": true, "reasoning": true},
			"context_length": 200000, "api": []string{"messages", "chat_completions"}, "native_api": "messages",
			"reasoning": map[string]any{"levels": []string{"low", "medium", "high"}, "default": "medium"},
		},
		{"id": "gpt-x", "kind": "chat", "capabilities": map[string]any{"vision": false, "reasoning": true}, "api": []string{"responses", "chat_completions"}, "native_api": "responses"},
		{"id": "gh/qwen", "kind": "chat", "context_length": 32768, "api": []string{"chat_completions"}, "native_api": "chat_completions"},
		{"id": "embed", "kind": "embedding", "api": []string{"chat_completions"}, "native_api": "chat_completions"},
	}
}

func testEnv(t *testing.T, vars map[string]string) target.Env {
	t.Helper()
	return target.Env{
		Home:   t.TempDir(),
		Getenv: func(k string) string { return vars[k] },
		GOOS:   runtime.GOOS,
		Out:    io.Discard,
		Now:    func() time.Time { return time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC) },
	}
}

func opts(dryRun bool) target.Options {
	return target.Options{DryRun: dryRun, Timeout: 5 * time.Second, Extra: map[string]string{}}
}

func defaultProvidersPath(env target.Env) string {
	return filepath.Join(env.Home, ".copilot", "providers.json")
}

func defaultStatePath(env target.Env) string {
	return filepath.Join(env.Home, ".copilot", "gateway-switch-state.json")
}

// withOffline returns o with --offline mode; "" keeps a given mode and
// defaults to warn.
func withOffline(o target.Options, mode string) target.Options {
	extra := map[string]string{}
	for k, v := range o.Extra {
		extra[k] = v
	}
	if mode != "" || extra[flagOffline] == "" {
		extra[flagOffline] = cmp.Or(mode, offlineWarn)
	}
	o.Extra = extra
	return o
}

func writeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

// decode reads path as generic JSON for comparison.
func decode(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	return v
}

func asJSON(t *testing.T, s string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("bad expectation JSON: %v", err)
	}
	return v
}

// setup runs Setup with --offline warn unless o names a mode.
func setup(t *testing.T, env target.Env, g *gateway, o target.Options) target.Result {
	t.Helper()
	o = withOffline(o, "")
	res, err := New().Setup(context.Background(), env, target.Connection{Root: g.url, Token: testToken}, o)
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	return res
}

// assertNoToken fails when the token appears in any user-visible result text.
func assertNoToken(t *testing.T, res target.Result, token string) {
	t.Helper()
	texts := append(append([]string{res.Message, res.BackupDir}, res.Changed...), res.Warnings...)
	for _, s := range texts {
		if strings.Contains(s, token) {
			t.Fatalf("token in result text %q", s)
		}
	}
}

const userProvider = `{"name": "mine", "type": "openai", "baseUrl": "https://example.invalid/v1", "apiKey": "user-key"}`

const userModel = `{"id": "my-model", "provider": "mine"}`

func expectedGatewayProviders(root, token string) []any {
	return []any{
		map[string]any{"name": "op-ai-gateway-messages", "type": "anthropic", "baseUrl": root, "bearerToken": token},
		map[string]any{"name": "op-ai-gateway-responses", "type": "openai", "wireApi": "responses", "baseUrl": root + "/v1", "bearerToken": token},
		map[string]any{"name": "op-ai-gateway-chat", "type": "openai", "wireApi": "completions", "baseUrl": root + "/v1", "bearerToken": token},
	}
}

// supports is the expected capabilities object; reasoning_effort is the
// list of levels and absent without levels.
func supports(vision bool, levels ...string) map[string]any {
	s := map[string]any{"toolCalls": true, "streaming": true, "vision": vision}
	if len(levels) > 0 {
		effort := make([]any, len(levels))
		for i, l := range levels {
			effort[i] = l
		}
		s["reasoning_effort"] = effort
	}
	return map[string]any{"supports": s}
}

func expectedGatewayModels() []any {
	return []any{
		map[string]any{
			"id": "claude-x", "provider": "op-ai-gateway-messages", "name": "claude-x",
			"maxContextWindowTokens": float64(200000), "capabilities": supports(true, "low", "medium", "high"),
		},
		map[string]any{"id": "gpt-x", "provider": "op-ai-gateway-responses", "name": "gpt-x", "capabilities": supports(false)},
		map[string]any{
			"id": "gh/qwen", "provider": "op-ai-gateway-chat", "name": "gh/qwen",
			"maxContextWindowTokens": float64(32768), "capabilities": supports(false),
		},
	}
}

func TestSetupWritesProvidersPerWire(t *testing.T) {
	t.Run("three wires, user content kept", func(t *testing.T) {
		g := newGateway(t, threeWires())
		env := testEnv(t, nil)
		path := defaultProvidersPath(env)
		// A stale gateway provider and model from an earlier setup are
		// replaced; the user's own provider, model and other keys stay.
		writeFile(t, path, `{
  "theme": "dark",
  "providers": [`+userProvider+`, {"name": "op-ai-gateway-chat", "type": "openai", "wireApi": "completions", "baseUrl": "https://old.invalid/v1", "bearerToken": "old"}],
  "models": [`+userModel+`, {"id": "stale", "provider": "op-ai-gateway-chat"}],
  "trailer": 1
}`)
		res := setup(t, env, g, opts(false))

		got := decode(t, path)
		want := map[string]any{
			"theme":     "dark",
			"providers": append([]any{asJSON(t, userProvider)}, expectedGatewayProviders(g.url, testToken)...),
			"models":    append([]any{asJSON(t, userModel)}, expectedGatewayModels()...),
			"trailer":   float64(1),
		}
		if !reflect.DeepEqual(got, want) {
			gotJSON, _ := json.MarshalIndent(got, "", "  ")
			t.Fatalf("providers.json =\n%s", gotJSON)
		}
		raw, _ := os.ReadFile(path)
		obj, err := jsonobj.DecodeObject(raw)
		if err != nil {
			t.Fatal(err)
		}
		if keys := obj.Keys(); !reflect.DeepEqual(keys, []string{"theme", "providers", "models", "trailer"}) {
			t.Fatalf("top-level key order = %q", keys)
		}
		if runtime.GOOS != "windows" {
			fi, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if fi.Mode().Perm() != 0o600 {
				t.Fatalf("mode = %v, want 0600", fi.Mode().Perm())
			}
		}
		if !reflect.DeepEqual(res.Changed, []string{path, defaultStatePath(env)}) {
			t.Fatalf("Changed = %q", res.Changed)
		}
		if res.BackupDir == "" || !strings.HasPrefix(res.BackupDir, filepath.Join(env.Home, ".copilot", "backups")) {
			t.Fatalf("BackupDir = %q", res.BackupDir)
		}
		backup, err := os.ReadFile(filepath.Join(res.BackupDir, "providers.json"))
		if err != nil || !strings.Contains(string(backup), `"stale"`) {
			t.Fatalf("backup of the original missing: %v", err)
		}
		for _, s := range []string{"/model", "--model op-ai-gateway-messages/claude-x"} {
			if !strings.Contains(res.Message, s) {
				t.Fatalf("Message %q lacks %q", res.Message, s)
			}
		}
		assertNoToken(t, res, testToken)
		uris, auths := g.seen()
		if !reflect.DeepEqual(uris, []string{"/v1/models?flavors=all"}) || auths[0] != "Bearer "+testToken {
			t.Fatalf("gateway saw %q %q", uris, auths)
		}
	})

	t.Run("only present wires", func(t *testing.T) {
		g := newGateway(t, []map[string]any{
			{"id": "local", "kind": "chat", "api": []string{"chat_completions"}, "native_api": "chat_completions"},
		})
		env := testEnv(t, nil)
		setup(t, env, g, opts(false))
		got := decode(t, defaultProvidersPath(env))
		want := map[string]any{
			"providers": []any{expectedGatewayProviders(g.url, testToken)[2]},
			"models": []any{map[string]any{
				"id": "local", "provider": "op-ai-gateway-chat", "name": "local", "capabilities": supports(false),
			}},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("providers.json = %v", got)
		}
	})

	t.Run("environment paths", func(t *testing.T) {
		g := newGateway(t, threeWires())
		dir := t.TempDir()
		env := testEnv(t, map[string]string{
			"COPILOT_HOME":             filepath.Join(dir, "home"),
			"COPILOT_PROVIDERS_CONFIG": filepath.Join(dir, "elsewhere", "p.json"),
		})
		res := setup(t, env, g, opts(false))
		path := filepath.Join(dir, "elsewhere", "p.json")
		state := filepath.Join(dir, "home", "gateway-switch-state.json")
		if !reflect.DeepEqual(res.Changed, []string{path, state}) {
			t.Fatalf("Changed = %q, want %q", res.Changed, path)
		}
		if _, err := os.Stat(defaultProvidersPath(env)); !os.IsNotExist(err) {
			t.Fatalf("default providers.json written: %v", err)
		}
	})

	t.Run("refusals", func(t *testing.T) {
		g := newGateway(t, threeWires())
		cases := map[string]struct {
			file, token string
			rows        []map[string]any
		}{
			"providers not a list": {file: `{"providers": {}}`, token: testToken},
			"models not a list":    {file: `{"models": "x"}`, token: testToken},
			"not an object":        {file: `[]`, token: testToken},
			"bad token":            {token: " spaced "},
			"no chat models":       {token: testToken, rows: []map[string]any{{"id": "e", "kind": "embedding"}}},
		}
		for name, c := range cases {
			t.Run(name, func(t *testing.T) {
				env := testEnv(t, nil)
				path := defaultProvidersPath(env)
				if c.file != "" {
					writeFile(t, path, c.file)
				}
				if c.rows != nil {
					g.setRows(c.rows)
					defer g.setRows(threeWires())
				}
				_, err := New().Setup(context.Background(), env, target.Connection{Root: g.url, Token: c.token}, withOffline(opts(false), ""))
				if err == nil {
					t.Fatal("Setup succeeded")
				}
				if strings.Contains(err.Error(), c.token) && strings.TrimSpace(c.token) != "" {
					t.Fatalf("token in error %q", err)
				}
				snap, _ := fsx.Read(path)
				if string(snap.Data) != c.file {
					t.Fatalf("file changed to %q", snap.Data)
				}
			})
		}
	})
}

func TestSetupRefusesSymlinkedProvidersFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symbolic links needs extra rights on Windows")
	}
	g := newGateway(t, threeWires())
	env := testEnv(t, nil)
	linkTarget := filepath.Join(t.TempDir(), "linkTarget.json")
	writeFile(t, linkTarget, `{"providers": []}`)
	path := defaultProvidersPath(env)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(linkTarget, path); err != nil {
		t.Fatal(err)
	}
	_, err := New().Setup(context.Background(), env, target.Connection{Root: g.url, Token: testToken}, withOffline(opts(false), ""))
	if err == nil || !strings.Contains(err.Error(), "symbolische") {
		t.Fatalf("err = %v, want the symlink refusal", err)
	}
	if raw, _ := os.ReadFile(linkTarget); string(raw) != `{"providers": []}` {
		t.Fatalf("link target changed to %q", raw)
	}
	if uris, _ := g.seen(); len(uris) != 0 {
		t.Fatalf("gateway contacted: %q", uris)
	}
	if _, err := New().Update(context.Background(), env, opts(false)); err == nil {
		t.Fatal("update followed the symbolic link")
	}
}

func TestUpdateReadsTokenBackAndRefreshesModels(t *testing.T) {
	g := newGateway(t, threeWires())
	env := testEnv(t, nil)
	path := defaultProvidersPath(env)
	writeFile(t, path, `{"providers": [`+userProvider+`], "models": [`+userModel+`]}`)
	setup(t, env, g, opts(false))

	// Read-back proof: a token changed in the file is the one update uses.
	raw, _ := os.ReadFile(path)
	writeFile(t, path, strings.ReplaceAll(string(raw), `"bearerToken": "`+testToken+`"`, `"bearerToken": "tok-new"`))
	g.setRows([]map[string]any{
		{"id": "gpt-y", "kind": "chat", "capabilities": map[string]any{"vision": true}, "api": []string{"responses"}, "native_api": "responses"},
	})

	res, err := New().Update(context.Background(), env, opts(false))
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	_, auths := g.seen()
	if auths[len(auths)-1] != "Bearer tok-new" {
		t.Fatalf("update used %q, want the token from providers.json", auths[len(auths)-1])
	}
	got := decode(t, path)
	want := map[string]any{
		"providers": []any{asJSON(t, userProvider), expectedGatewayProviders(g.url, "tok-new")[1]},
		"models": []any{asJSON(t, userModel), map[string]any{
			"id": "gpt-y", "provider": "op-ai-gateway-responses", "name": "gpt-y", "capabilities": supports(true),
		}},
	}
	if !reflect.DeepEqual(got, want) {
		gotJSON, _ := json.MarshalIndent(got, "", "  ")
		t.Fatalf("providers.json =\n%s", gotJSON)
	}
	if !reflect.DeepEqual(res.Changed, []string{path}) || res.BackupDir == "" || res.Message == "" {
		t.Fatalf("result = %+v", res)
	}
	assertNoToken(t, res, "tok-new")

	// A second run finds nothing to change.
	res, err = New().Update(context.Background(), env, opts(false))
	if err != nil || len(res.Changed) != 0 || res.Message != msgCurrent {
		t.Fatalf("second update = %+v, %v", res, err)
	}

	t.Run("without gateway providers", func(t *testing.T) {
		env := testEnv(t, nil)
		writeFile(t, defaultProvidersPath(env), `{"providers": [`+userProvider+`]}`)
		before, _ := g.seen()
		_, err := New().Update(context.Background(), env, opts(false))
		if err == nil || !strings.Contains(err.Error(), "copilot-cli setup") {
			t.Fatalf("err = %v", err)
		}
		if after, _ := g.seen(); len(after) != len(before) {
			t.Fatal("update contacted the gateway without stored credentials")
		}
	})

	t.Run("disagreeing tokens", func(t *testing.T) {
		env := testEnv(t, nil)
		g := newGateway(t, threeWires())
		setup(t, env, g, opts(false))
		path := defaultProvidersPath(env)
		raw, _ := os.ReadFile(path)
		writeFile(t, path, strings.Replace(string(raw), `"bearerToken": "`+testToken+`"`, `"bearerToken": "other"`, 1))
		if _, err := New().Update(context.Background(), env, opts(false)); err == nil {
			t.Fatal("update accepted two different tokens")
		}
	})
}

func TestStatusReportsInstalledConfiguredActive(t *testing.T) {
	ctx := context.Background()
	g := newGateway(t, threeWires())

	env := testEnv(t, map[string]string{"PATH": ""})
	if st := New().Status(ctx, env, opts(false)); !reflect.DeepEqual(st, target.Status{}) {
		t.Fatalf("nothing installed: %+v", st)
	}

	bin := t.TempDir()
	name := "copilot"
	if runtime.GOOS == "windows" {
		name = "copilot.exe"
	}
	writeFile(t, filepath.Join(bin, name), "#!/bin/sh\n")
	if err := os.Chmod(filepath.Join(bin, name), 0o755); err != nil {
		t.Fatal(err)
	}
	onPath := testEnv(t, map[string]string{"PATH": bin})
	if st := New().Status(ctx, onPath, opts(false)); !st.Installed || st.Configured || st.Active {
		t.Fatalf("copilot on PATH: %+v", st)
	}

	if err := os.MkdirAll(filepath.Join(env.Home, ".copilot"), 0o700); err != nil {
		t.Fatal(err)
	}
	if st := New().Status(ctx, env, opts(false)); !st.Installed || st.Configured || st.Active {
		t.Fatalf("home only: %+v", st)
	}

	writeFile(t, defaultProvidersPath(env), `{"providers": [`+userProvider+`]}`)
	if st := New().Status(ctx, env, opts(false)); !st.Installed || st.Configured || st.Active {
		t.Fatalf("user provider only: %+v", st)
	}

	setup(t, env, g, opts(false))
	st := New().Status(ctx, env, opts(false))
	if !st.Installed || !st.Configured || !st.Active {
		t.Fatalf("after setup: %+v", st)
	}
	if !strings.Contains(st.Detail, "127_0_0_1") || !strings.Contains(st.Detail, "3 Modelle") {
		t.Fatalf("Detail = %q", st.Detail)
	}
	if strings.Contains(st.Detail, testToken) {
		t.Fatal("token in status detail")
	}

	writeFile(t, defaultProvidersPath(env), `not json`)
	if st := New().Status(ctx, env, opts(false)); !st.Installed || st.Configured {
		t.Fatalf("unreadable file: %+v", st)
	}
}

func TestDryRunWritesNothing(t *testing.T) {
	g := newGateway(t, threeWires())
	env := testEnv(t, nil)
	path := defaultProvidersPath(env)

	res := setup(t, env, g, opts(true))
	if !reflect.DeepEqual(res.Changed, []string{path, defaultStatePath(env)}) || res.BackupDir != "" || res.Message != "" {
		t.Fatalf("dry-run setup result = %+v", res)
	}
	if _, err := os.Stat(filepath.Join(env.Home, ".copilot")); !os.IsNotExist(err) {
		t.Fatalf("dry-run setup created files: %v", err)
	}

	setup(t, env, g, opts(false))
	before, _ := os.ReadFile(path)
	entries, _ := os.ReadDir(filepath.Join(env.Home, ".copilot", "backups"))
	g.setRows([]map[string]any{{"id": "other", "kind": "chat", "api": []string{"messages"}}})
	res, err := New().Update(context.Background(), env, opts(true))
	if err != nil {
		t.Fatalf("dry-run update: %v", err)
	}
	if !reflect.DeepEqual(res.Changed, []string{path}) || res.BackupDir != "" {
		t.Fatalf("dry-run update result = %+v", res)
	}
	after, _ := os.ReadFile(path)
	if string(after) != string(before) {
		t.Fatal("dry-run update changed providers.json")
	}
	if now, _ := os.ReadDir(filepath.Join(env.Home, ".copilot", "backups")); len(now) != len(entries) {
		t.Fatal("dry-run update wrote a backup")
	}
}

func TestTargetIdentity(t *testing.T) {
	tg := New()
	if tg.ID() != "copilot-cli" || tg.Title() != "GitHub Copilot CLI" {
		t.Fatalf("identity = %q %q", tg.ID(), tg.Title())
	}
	var names []string
	for _, f := range tg.Flags() {
		names = append(names, f.Name)
	}
	if !reflect.DeepEqual(names, []string{"copilot-home", "providers-file", "backup-dir", "offline"}) {
		t.Fatalf("flags = %q", names)
	}
	for a, want := range map[target.Action]bool{
		target.ActionSetup: true, target.ActionUpdate: true, target.ActionOn: true, target.ActionOff: true,
	} {
		if tg.Supports(a) != want {
			t.Fatalf("Supports(%s) != %v", a, want)
		}
	}
	if !tg.NeedsCredentials(target.ActionSetup, opts(false)) || tg.NeedsCredentials(target.ActionUpdate, opts(false)) {
		t.Fatal("NeedsCredentials: only setup asks")
	}
	p, ok := tg.(target.Preflighter)
	if !ok {
		t.Fatal("no PreflightSetup")
	}
	if err := p.PreflightSetup(context.Background(), testEnv(t, nil), "http://gateway.example/", opts(false)); err == nil {
		t.Fatal("plain HTTP to a non-loopback host accepted")
	}
}

func TestFlagPathsOverrideEnvironment(t *testing.T) {
	g := newGateway(t, threeWires())
	dir := t.TempDir()
	env := testEnv(t, map[string]string{"COPILOT_PROVIDERS_CONFIG": filepath.Join(dir, "env.json")})
	o := opts(false)
	o.Extra["providers-file"] = filepath.Join(dir, "flag.json")
	o.Extra["backup-dir"] = filepath.Join(dir, "bk")
	res := setup(t, env, g, o)
	if !reflect.DeepEqual(res.Changed, []string{filepath.Join(dir, "flag.json"), defaultStatePath(env)}) || !strings.HasPrefix(res.BackupDir, filepath.Join(dir, "bk")) {
		t.Fatalf("result = %+v", res)
	}
}

func TestSetupNotesTheBearerScheme(t *testing.T) {
	for _, c := range []struct {
		scheme gatewayapi.AuthScheme
		note   bool
	}{{"", false}, {gatewayapi.Bearer, false}, {gatewayapi.XAPIKey, true}} {
		g := newGateway(t, threeWires())
		env := testEnv(t, nil)
		res, err := New().Setup(context.Background(), env, target.Connection{Root: g.url, Token: testToken, Scheme: c.scheme}, withOffline(opts(false), ""))
		if err != nil {
			t.Fatal(err)
		}
		noted := slices.ContainsFunc(res.Warnings, func(w string) bool { return strings.Contains(w, "Authorization: Bearer") })
		if noted != c.note {
			t.Errorf("scheme %q: warnings = %v", c.scheme, res.Warnings)
		}
	}
}
