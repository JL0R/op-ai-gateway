// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vscode

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway-connect/internal/copilotcat"
	"op-ai-gateway-connect/internal/gatewayapi"
	"op-ai-gateway-connect/internal/target"
	"op-ai-gateway-connect/internal/targetutil"
	"op-ai-gateway-connect/internal/vscodecfg"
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

const (
	testToken = "tok-vscode-secret-123"
	apiKeyRef = "${input:chat.lm.secret.abc}"
)

// gateway is a loopback fake of GET /v1/models and the extension downloads
// that records the request URIs and Authorization headers it saw.
type gateway struct {
	mu    sync.Mutex
	rows  []map[string]any
	ext   extension
	uris  []string
	auths []string
	url   string
}

// extension is what the fake gateway serves under
// /api/connect/v1/download/vscode-extension[.json]; headerSum and
// manifestSum override the correct SHA-256 when set.
type extension struct {
	vsix                   []byte
	headerSum, manifestSum string
	unavailable, noHeader  bool
}

const (
	extensionPath = "/api/connect/v1/download/vscode-extension"
	manifestPath  = extensionPath + ".json"
)

func newGateway(t *testing.T, rows []map[string]any) *gateway {
	t.Helper()
	g := &gateway{rows: rows, ext: extension{vsix: []byte("PK fake vsix 0.1.0")}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.uris = append(g.uris, r.URL.RequestURI())
		g.auths = append(g.auths, r.Header.Get("Authorization"))
		rows, ext := g.rows, g.ext
		g.mu.Unlock()
		if r.Method == http.MethodGet && (r.URL.Path == extensionPath || r.URL.Path == manifestPath) {
			serveExtension(w, r, ext)
			return
		}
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

func serveExtension(w http.ResponseWriter, r *http.Request, ext extension) {
	if ext.unavailable {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":{"code":"connect.extension_unavailable","message":"the VS Code extension is not available"}}`)
		return
	}
	sum := sha256.Sum256(ext.vsix)
	correct := hex.EncodeToString(sum[:])
	if r.URL.Path == manifestPath {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"schema": 1, "version": "0.1.0", "filename": "op-ai-gateway-0.1.0.vsix",
			"size": len(ext.vsix), "sha256": cmp.Or(ext.manifestSum, correct), "built_at": "2026-12-14T10:00:00Z",
		})
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	if !ext.noHeader {
		w.Header().Set("X-Checksum-SHA256", cmp.Or(ext.headerSum, correct))
	}
	_, _ = w.Write(ext.vsix)
}

func (g *gateway) setExtension(ext extension) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.ext = ext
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

// threeWires has one chat model per wire plus a row VS Code must not list;
// gpt-x-mini is the utility pick.
func threeWires() []map[string]any {
	return []map[string]any{
		{
			"id": "claude-x", "kind": "chat", "capabilities": map[string]any{"vision": true},
			"context_length": 200000, "api": []string{"messages", "chat_completions"}, "native_api": "messages",
			"reasoning": map[string]any{"levels": []string{"low", "medium", "high"}, "default": "medium"},
		},
		{"id": "gpt-x-mini", "display_name": "GPT X mini", "kind": "chat", "api": []string{"responses"}, "native_api": "responses"},
		{"id": "gh/qwen", "kind": "chat", "context_length": 8192, "api": []string{"chat_completions"}, "native_api": "chat_completions"},
		{"id": "embed", "kind": "embedding", "api": []string{"chat_completions"}, "native_api": "chat_completions"},
	}
}

func expectedGroup(root string) map[string]any {
	return map[string]any{
		"name": "OP AI Gateway", "vendor": "customendpoint",
		"models": []any{
			map[string]any{
				"id": "claude-x", "name": "claude-x", "url": root + "/v1/messages", "apiType": "messages",
				"supportsReasoningEffort": []any{"low", "medium", "high"}, "reasoningEffortFormat": "messages",
				"toolCalling": true, "vision": true, "maxInputTokens": float64(200000), "maxOutputTokens": float64(16384),
			},
			map[string]any{
				"id": "gpt-x-mini", "name": "GPT X mini", "url": root + "/v1/responses", "apiType": "responses",
				"statefulResponses": false, "toolCalling": true, "vision": false, "maxOutputTokens": float64(16384),
			},
			map[string]any{
				"id": "gh/qwen", "name": "gh/qwen", "url": root + "/v1/chat/completions", "apiType": "chat-completions",
				"toolCalling": true, "vision": false, "maxInputTokens": float64(8192), "maxOutputTokens": float64(8192),
			},
		},
	}
}

// fixture is a VS Code user directory under a temporary home.
type fixture struct {
	env     target.Env
	userDir string
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	home := t.TempDir()
	userDir := filepath.Join(home, "vscode", "User")
	if err := os.MkdirAll(userDir, 0o700); err != nil {
		t.Fatal(err)
	}
	return fixture{
		env: target.Env{
			Home:   home,
			Getenv: func(string) string { return "" },
			GOOS:   runtime.GOOS,
			Out:    io.Discard,
			Now:    func() time.Time { return time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC) },
		},
		userDir: userDir,
	}
}

func (f fixture) opts(extra map[string]string) target.Options {
	e := map[string]string{flagUserDir: f.userDir}
	for k, v := range extra {
		e[k] = v
	}
	return target.Options{Timeout: 5 * time.Second, Extra: e}
}

func (f fixture) setupOpts() target.Options { return f.opts(map[string]string{flagMode: modeBYOK}) }

func (f fixture) groupsPath() string   { return filepath.Join(f.userDir, "chatLanguageModels.json") }
func (f fixture) settingsPath() string { return filepath.Join(f.userDir, "settings.json") }
func (f fixture) statePath() string {
	return filepath.Join(f.userDir, "op-ai-gateway", "gateway-switch-state.json")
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

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func (f fixture) setup(t *testing.T, g *gateway) target.Result {
	t.Helper()
	res, err := New().Setup(context.Background(), f.env, target.Connection{Root: g.url, Token: testToken}, f.setupOpts())
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	assertNoToken(t, res)
	return res
}

func (f fixture) switchTo(t *testing.T, on bool) target.Result {
	t.Helper()
	res, err := New().Switch(context.Background(), f.env, on, f.opts(nil))
	if err != nil {
		t.Fatalf("Switch(%v): %v", on, err)
	}
	assertNoToken(t, res)
	return res
}

// groups returns the decoded elements of chatLanguageModels.json.
func (f fixture) groups(t *testing.T) []any {
	t.Helper()
	elems, err := vscodecfg.Elements(readFile(t, f.groupsPath()))
	if err != nil {
		t.Fatal(err)
	}
	out := make([]any, len(elems))
	for i, e := range elems {
		if err := json.Unmarshal(e, &out[i]); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// ours returns the gateway group, nil when absent.
func (f fixture) ours(t *testing.T) map[string]any {
	t.Helper()
	for _, g := range f.groups(t) {
		if m, _ := g.(map[string]any); m["name"] == "OP AI Gateway" && m["vendor"] == "customendpoint" {
			return m
		}
	}
	return nil
}

// setting returns a top-level settings.json value; ok is false when absent.
func (f fixture) setting(t *testing.T, key string) (any, bool) {
	t.Helper()
	raw, ok, err := vscodecfg.GetKey(readFile(t, f.settingsPath()), key)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		return nil, false
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v, true
}

func (f fixture) wantSetting(t *testing.T, key string, want any) {
	t.Helper()
	got, ok := f.setting(t, key)
	if want == nil {
		if ok {
			t.Errorf("%s = %v, want absent", key, got)
		}
		return
	}
	if !ok || !reflect.DeepEqual(got, want) {
		t.Errorf("%s = %v (present %v), want %v", key, got, ok, want)
	}
}

// enterAPIKey mimics VS Code storing the token reference in the group.
func (f fixture) enterAPIKey(t *testing.T) {
	t.Helper()
	src := readFile(t, f.groupsPath())
	elems, err := vscodecfg.Elements(src)
	if err != nil {
		t.Fatal(err)
	}
	for i, e := range elems {
		var m map[string]any
		_ = json.Unmarshal(e, &m)
		if m["name"] == "OP AI Gateway" {
			m["apiKey"] = apiKeyRef
			out, err := vscodecfg.EditElements(src, map[int]any{i: m}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, f.groupsPath(), string(out))
			return
		}
	}
	t.Fatal("no gateway group")
}

// assertTokenNowhere fails when any file under the home holds the token.
func (f fixture) assertTokenNowhere(t *testing.T) {
	t.Helper()
	err := filepath.WalkDir(f.env.Home, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if bytes.Contains(readFile(t, p), []byte(testToken)) {
			t.Errorf("token written to %s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func assertNoToken(t *testing.T, res target.Result) {
	t.Helper()
	for _, s := range append(append([]string{res.Message, res.BackupDir}, res.Changed...), res.Warnings...) {
		if strings.Contains(s, testToken) {
			t.Fatalf("token in result text %q", s)
		}
	}
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != want {
		t.Errorf("%s mode = %v, want %v", filepath.Base(path), fi.Mode().Perm(), want)
	}
}

const userGroup = `{
		"name": "Mine",
		"vendor": "customendpoint",
		"models": [{"id": "my-model", "name": "My", "url": "https://example.invalid/v1/chat/completions", "toolCalling": false, "vision": false, "maxOutputTokens": 1000}]
	}`

const userSettings = `{
	// my editor
	"editor.fontSize": 14, // keep
	"chat.utilityModel": "mine/x",
	"chat.agentHost.byokModels.enabled": false,
}
`

func TestByokSetupWritesGroupAndSettings(t *testing.T) {
	g := newGateway(t, threeWires())
	f := newFixture(t)
	writeFile(t, f.groupsPath(), "[\n\t// mine\n\t"+userGroup+"\n]\n")
	writeFile(t, f.settingsPath(), userSettings)

	res := f.setup(t, g)

	assertMode(t, f.groupsPath(), 0o600)
	assertMode(t, f.statePath(), 0o600)
	groups := f.groups(t)
	var mine any
	_ = json.Unmarshal([]byte(userGroup), &mine)
	want := []any{mine, expectedGroup(g.url)}
	if !reflect.DeepEqual(groups, want) {
		got, _ := json.MarshalIndent(groups, "", "  ")
		t.Fatalf("chatLanguageModels.json =\n%s", got)
	}
	if !strings.Contains(string(readFile(t, f.groupsPath())), "\t// mine\n") {
		t.Error("comment in chatLanguageModels.json lost")
	}

	f.wantSetting(t, "chat.agentHost.byokModels.enabled", true)
	f.wantSetting(t, "chat.byokUtilityModelDefault", "mainAgent")
	f.wantSetting(t, "chat.utilityModel", "customendpoint/gpt-x-mini")
	f.wantSetting(t, "chat.utilitySmallModel", "customendpoint/gpt-x-mini")
	settings := string(readFile(t, f.settingsPath()))
	for _, keep := range []string{"\t// my editor\n", "\t\"editor.fontSize\": 14, // keep\n"} {
		if !strings.Contains(settings, keep) {
			t.Errorf("settings.json lost %q:\n%s", keep, settings)
		}
	}

	uris, auths := g.seen()
	if !reflect.DeepEqual(uris, []string{"/v1/models?flavors=all"}) || auths[0] != "Bearer "+testToken {
		t.Fatalf("gateway saw %v %d auths", uris, len(auths))
	}
	if len(res.Changed) != 3 || res.BackupDir == "" {
		t.Errorf("result = %+v", res)
	}
	f.assertTokenNowhere(t)

	// A second setup changes nothing.
	again := f.setup(t, g)
	if len(again.Changed) != 0 {
		t.Errorf("second setup changed %v", again.Changed)
	}
}

func TestByokSetupPicksUtilityModel(t *testing.T) {
	for _, c := range []struct {
		ids  []string
		want string
	}{
		{[]string{"big", "claude-haiku-4", "gpt-mini"}, "claude-haiku-4"},
		{[]string{"big", "Gemini-FLASH"}, "Gemini-FLASH"},
		{[]string{"big", "other"}, "big"},
	} {
		rows := make([]map[string]any, len(c.ids))
		for i, id := range c.ids {
			rows[i] = map[string]any{"id": id, "kind": "chat", "native_api": "chat_completions", "api": []string{"chat_completions"}}
		}
		f := newFixture(t)
		f.setup(t, newGateway(t, rows))
		f.wantSetting(t, "chat.utilityModel", "customendpoint/"+c.want)
		f.wantSetting(t, "chat.utilitySmallModel", "customendpoint/"+c.want)
	}
}

func TestByokSetupKeepsSettingsFileMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file modes")
	}
	f := newFixture(t)
	writeFile(t, f.settingsPath(), "{}\n")
	if err := os.Chmod(f.settingsPath(), 0o644); err != nil {
		t.Fatal(err)
	}
	f.setup(t, newGateway(t, threeWires()))
	assertMode(t, f.settingsPath(), 0o644)
}

func TestByokSetupRejectsWithoutContactingTheGateway(t *testing.T) {
	g := newGateway(t, threeWires())
	conn := target.Connection{Root: g.url, Token: testToken}
	withMode := func(extra map[string]string) func(fixture) target.Options {
		return func(f fixture) target.Options { return f.opts(extra) }
	}
	for _, c := range []struct {
		name    string
		prepare func(f fixture)
		opts    func(f fixture) target.Options
		conn    target.Connection
		want    []string
		// preflight: PreflightSetup rejects the case too.
		preflight bool
	}{
		{name: "invalid mode", opts: withMode(map[string]string{flagMode: "other"}), conn: conn, want: []string{"byok", "extension"}, preflight: true},
		{name: "missing mode", opts: withMode(nil), conn: conn, want: []string{"--mode"}, preflight: true},
		{
			name: "no VS Code",
			opts: func(f fixture) target.Options {
				return target.Options{Extra: map[string]string{flagMode: modeBYOK, flagUserDir: filepath.Join(f.env.Home, "nope")}}
			},
			conn: conn, want: []string{"--user-dir", "--flavor"}, preflight: true,
		},
		{name: "bad flavor", opts: withMode(map[string]string{flagMode: modeBYOK, flagFlavor: "nightly"}), conn: conn, want: []string{"stable", "insiders"}, preflight: true},
		{name: "bad url", opts: fixture.setupOpts, conn: target.Connection{Root: "ftp://x", Token: testToken}, want: []string{"Gateway-URL"}, preflight: true},
		{name: "bad token", opts: fixture.setupOpts, conn: target.Connection{Root: g.url, Token: "a b"}, want: []string{"Token"}},
		{
			name: "broken settings", prepare: func(f fixture) { writeFile(t, f.settingsPath(), "[1]") },
			opts: fixture.setupOpts, conn: conn, want: []string{"settings.json"},
		},
		{
			name: "broken groups", prepare: func(f fixture) { writeFile(t, f.groupsPath(), "{}") },
			opts: fixture.setupOpts, conn: conn, want: []string{"chatLanguageModels.json"},
		},
		{
			name: "broken state", prepare: func(f fixture) { writeFile(t, f.statePath(), `{"schema": 2}`) },
			opts: fixture.setupOpts, conn: conn, want: []string{"gateway-switch-state.json"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			if c.prepare != nil {
				c.prepare(f)
			}
			groupsBefore, _ := os.ReadFile(f.groupsPath())
			_, err := New().Setup(context.Background(), f.env, c.conn, c.opts(f))
			if err == nil {
				t.Fatal("no error")
			}
			for _, w := range c.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("%q lacks %q", err, w)
				}
			}
			if c.preflight {
				if err := New().(target.Preflighter).PreflightSetup(context.Background(), f.env, c.conn.Root, c.opts(f)); err == nil {
					t.Error("preflight accepted")
				}
			}
			if groupsAfter, _ := os.ReadFile(f.groupsPath()); !bytes.Equal(groupsAfter, groupsBefore) {
				t.Error("chatLanguageModels.json written")
			}
		})
	}
	if uris, _ := g.seen(); len(uris) != 0 {
		t.Fatalf("gateway contacted: %v", uris)
	}
}

func TestSetupChoicesAskForTheMode(t *testing.T) {
	c, ok := New().(target.SetupChooser)
	if !ok {
		t.Fatal("vscode is no SetupChooser")
	}
	choices := c.SetupChoices(target.Env{}, target.Options{})
	if len(choices) != 1 || choices[0].Flag != flagMode || choices[0].Title != "VS Code anbinden über die [E]xtension oder [B]YOK?" {
		t.Fatalf("choices = %+v", choices)
	}
	var values []string
	for _, o := range choices[0].Options {
		values = append(values, o.Value)
	}
	if !reflect.DeepEqual(values, []string{modeExtension, modeBYOK}) {
		t.Fatalf("values = %v", values)
	}
}

func TestSetupPrintsSignOutStep(t *testing.T) {
	f := newFixture(t)
	g := newGateway(t, threeWires())
	res := f.setup(t, g)
	// The key is entered through a model's context menu: the group's own row
	// (with the gear) is shown only while more than one group exists.
	for _, want := range []string{"Konten-Menü", "GitHub Copilot", "abmelden", "„Chat: Manage Language Models“", "„Chat: Sprachmodelle verwalten“", "rechten Maustaste", "OP AI Gateway", "„Update API Key“", "ganze Gruppe"} {
		if !strings.Contains(res.Message, want) {
			t.Errorf("message lacks %q:\n%s", want, res.Message)
		}
	}
	if strings.Contains(res.Message, "→ API-Schlüssel") {
		t.Errorf("message names the group-row path that is missing with one group:\n%s", res.Message)
	}
	// Once VS Code holds the key, setup no longer asks for it.
	f.enterAPIKey(t)
	res = f.setup(t, g)
	if !strings.Contains(res.Message, "Konten-Menü") || strings.Contains(res.Message, "Update API Key") {
		t.Errorf("message with key entered:\n%s", res.Message)
	}
	// Another gateway needs its token: VS Code's key reference stays, but
	// setup asks to enter the token again.
	res = f.setup(t, newGateway(t, threeWires()))
	if !strings.Contains(res.Message, "Update API Key") || f.ours(t)["apiKey"] != apiKeyRef {
		t.Errorf("message after a gateway change:\n%s", res.Message)
	}
}

func runUpdate(t *testing.T, f fixture, token string) (target.Result, error) {
	t.Helper()
	ta, ok := New().(target.TokenActor)
	if !ok {
		t.Fatal("vscode is no TokenActor")
	}
	need, err := ta.NeedsToken(context.Background(), f.env, target.ActionUpdate, f.opts(nil))
	if err != nil {
		return target.Result{}, err
	}
	if !need {
		t.Fatal("update needs no token")
	}
	return ta.RunWithToken(context.Background(), f.env, target.ActionUpdate, token, f.opts(nil))
}

func TestByokUpdatePromptsForTokenAndPreservesApiKeyRef(t *testing.T) {
	v := New()
	for _, o := range []target.Options{{}, {Extra: map[string]string{flagMode: modeBYOK}}} {
		if !v.NeedsCredentials(target.ActionUpdate, o) || !v.NeedsCredentials(target.ActionSetup, o) {
			t.Fatal("setup and update need the token")
		}
		// On may need it (Extension mode reinstalls from the gateway); off never.
		if !v.NeedsCredentials(target.ActionOn, o) || v.NeedsCredentials(target.ActionOff, o) {
			t.Fatal("on may need the token, off never")
		}
	}

	g := newGateway(t, threeWires())
	f := newFixture(t)
	f.setup(t, g)
	f.enterAPIKey(t)
	for _, a := range []target.Action{target.ActionOn, target.ActionOff} {
		if need, err := v.(target.TokenActor).NeedsToken(context.Background(), f.env, a, f.opts(nil)); need || err != nil {
			t.Fatalf("BYOK %s needs the token: %v %v", a, need, err)
		}
	}
	g.setRows(append(threeWires(), map[string]any{"id": "new-model", "kind": "chat", "native_api": "messages", "api": []string{"messages"}}))

	res, err := runUpdate(t, f, testToken)
	if err != nil {
		t.Fatal(err)
	}
	assertNoToken(t, res)
	ours := f.ours(t)
	if ours["apiKey"] != apiKeyRef {
		t.Fatalf("apiKey = %v", ours["apiKey"])
	}
	models, _ := ours["models"].([]any)
	if len(models) != 4 {
		t.Fatalf("models = %v", models)
	}
	if len(res.Changed) == 0 || res.Message == "" {
		t.Errorf("result = %+v", res)
	}
	if _, auths := g.seen(); auths[len(auths)-1] != "Bearer "+testToken {
		t.Error("update did not use the typed token")
	}
	f.assertTokenNowhere(t)

	// Nothing new: nothing written.
	res, err = runUpdate(t, f, testToken)
	if err != nil || len(res.Changed) != 0 || !strings.Contains(res.Message, "aktuell") {
		t.Fatalf("second update: %+v %v", res, err)
	}
	if _, err := runUpdate(t, f, ""); err == nil {
		t.Fatal("empty token accepted")
	}
	if _, err := v.Update(context.Background(), f.env, f.opts(nil)); err == nil {
		t.Fatal("update without token accepted")
	}
}

func TestUpdateFollowsTheUtilityModelUnlessTheUserChangedIt(t *testing.T) {
	g := newGateway(t, threeWires())
	f := newFixture(t)
	f.setup(t, g)
	src, err := vscodecfg.SetKeys(readFile(t, f.settingsPath()), map[string]any{"chat.utilitySmallModel": "customendpoint/claude-x"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, f.settingsPath(), string(src))
	rows := threeWires()
	rows[1]["id"] = "gpt-y-mini"
	g.setRows(rows)
	if _, err := runUpdate(t, f, testToken); err != nil {
		t.Fatal(err)
	}
	f.wantSetting(t, "chat.utilityModel", "customendpoint/gpt-y-mini")
	f.wantSetting(t, "chat.utilitySmallModel", "customendpoint/claude-x")
}

func TestUpdateBeforeSetupFailsBeforeTheTokenPrompt(t *testing.T) {
	f := newFixture(t)
	ta := New().(target.TokenActor)
	_, err := ta.NeedsToken(context.Background(), f.env, target.ActionUpdate, f.opts(nil))
	if err == nil || !strings.Contains(err.Error(), "setup") {
		t.Fatalf("preflight: %v", err)
	}
	if _, err := ta.NeedsToken(context.Background(), f.env, target.ActionUpdate, f.opts(map[string]string{flagMode: modeBYOK})); err == nil || !strings.Contains(err.Error(), "--mode") {
		t.Fatalf("--mode on update: %v", err)
	}
}

func TestUpdateWhileOffUpdatesTheStoredGroupOnly(t *testing.T) {
	g := newGateway(t, threeWires())
	f := newFixture(t)
	f.setup(t, g)
	f.switchTo(t, false)
	groupsBefore := readFile(t, f.groupsPath())
	settingsBefore := readFile(t, f.settingsPath())
	g.setRows(threeWires()[:1])

	res, err := runUpdate(t, f, testToken)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(res.Changed, []string{f.statePath()}) || !strings.Contains(res.Message, "vscode on") {
		t.Fatalf("result = %+v", res)
	}
	if !bytes.Equal(readFile(t, f.groupsPath()), groupsBefore) || !bytes.Equal(readFile(t, f.settingsPath()), settingsBefore) {
		t.Fatal("update while off touched VS Code files")
	}
	f.switchTo(t, true)
	if models, _ := f.ours(t)["models"].([]any); len(models) != 1 {
		t.Fatalf("restored models = %v", models)
	}
	f.wantSetting(t, "chat.utilityModel", "customendpoint/claude-x")
	f.assertTokenNowhere(t)
}

func TestOffRemovesGroupAndRevertsManagedKeysOnly(t *testing.T) {
	g := newGateway(t, threeWires())
	f := newFixture(t)
	writeFile(t, f.groupsPath(), "[\n\t"+userGroup+"\n]\n")
	writeFile(t, f.settingsPath(), userSettings)
	f.setup(t, g)
	// A repeated setup keeps the values from before the first one.
	f.setup(t, g)
	// The user changes a managed key after setup.
	src, err := vscodecfg.SetKeys(readFile(t, f.settingsPath()), map[string]any{"chat.utilitySmallModel": "customendpoint/claude-x"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, f.settingsPath(), string(src))

	res := f.switchTo(t, false)

	if f.ours(t) != nil {
		t.Fatal("gateway group left")
	}
	if groups := f.groups(t); len(groups) != 1 || groups[0].(map[string]any)["name"] != "Mine" {
		t.Fatalf("groups = %v", groups)
	}
	f.wantSetting(t, "chat.agentHost.byokModels.enabled", false)
	f.wantSetting(t, "chat.byokUtilityModelDefault", nil)
	f.wantSetting(t, "chat.utilityModel", "mine/x")
	f.wantSetting(t, "chat.utilitySmallModel", "customendpoint/claude-x")
	settings := string(readFile(t, f.settingsPath()))
	if !strings.Contains(settings, "\t// my editor\n\t\"editor.fontSize\": 14, // keep\n") {
		t.Errorf("settings.json lost user content:\n%s", settings)
	}
	if !strings.Contains(res.Message, "GitHub Copilot") || len(res.Changed) != 3 {
		t.Errorf("result = %+v", res)
	}
	if again := f.switchTo(t, false); len(again.Changed) != 0 || !strings.Contains(again.Message, "bereits") {
		t.Errorf("second off = %+v", again)
	}
}

func TestOnRestores(t *testing.T) {
	g := newGateway(t, threeWires())
	f := newFixture(t)
	writeFile(t, f.groupsPath(), "[\n\t// mine\n\t"+userGroup+"\n]\n")
	writeFile(t, f.settingsPath(), userSettings)
	f.setup(t, g)
	f.enterAPIKey(t)
	f.switchTo(t, false)
	uris, _ := g.seen()

	if _, err := runUpdate(t, newFixture(t), testToken); err == nil {
		t.Fatal("update of an empty profile succeeded")
	}
	if _, err := New().Switch(context.Background(), newFixture(t).env, true, newFixture(t).opts(nil)); err == nil {
		t.Fatal("on without stored gateway succeeded")
	}

	res := f.switchTo(t, true)
	want := expectedGroup(g.url)
	want["apiKey"] = apiKeyRef
	if ours := f.ours(t); !reflect.DeepEqual(ours, want) {
		t.Fatalf("restored group = %v", ours)
	}
	if groups := string(readFile(t, f.groupsPath())); !strings.Contains(groups, "\t// mine\n\t{\n\t\t\"name\": \"Mine\"") {
		t.Errorf("chatLanguageModels.json lost the user's comment:\n%s", groups)
	}
	if settings := string(readFile(t, f.settingsPath())); !strings.Contains(settings, "\t// my editor\n\t\"editor.fontSize\": 14, // keep\n") {
		t.Errorf("settings.json lost the user's comments:\n%s", settings)
	}
	f.wantSetting(t, "chat.agentHost.byokModels.enabled", true)
	f.wantSetting(t, "chat.byokUtilityModelDefault", "mainAgent")
	f.wantSetting(t, "chat.utilityModel", "customendpoint/gpt-x-mini")
	f.wantSetting(t, "chat.utilitySmallModel", "customendpoint/gpt-x-mini")
	if !strings.Contains(res.Message, "Konten-Menü") {
		t.Errorf("on message lacks the sign-out step:\n%s", res.Message)
	}
	if after, _ := g.seen(); len(after) != len(uris) {
		t.Fatal("on contacted the gateway")
	}
	if again := f.switchTo(t, true); len(again.Changed) != 0 || !strings.Contains(again.Message, "bereits") {
		t.Errorf("second on = %+v", again)
	}
	// Off and on again round-trip the user's values.
	f.switchTo(t, false)
	f.wantSetting(t, "chat.utilityModel", "mine/x")
	f.wantSetting(t, "chat.agentHost.byokModels.enabled", false)
}

func TestSwitchRejectsModeFlagAndBrokenState(t *testing.T) {
	f := newFixture(t)
	f.setup(t, newGateway(t, threeWires()))
	if _, err := New().Switch(context.Background(), f.env, false, f.opts(map[string]string{flagMode: modeBYOK})); err == nil {
		t.Fatal("--mode on off accepted")
	}
	for _, bad := range []string{
		`{"schema": 1, "mode": "byok", "settings": {}, "group": null, "extra": 1}`,
		`{"schema": 1, "mode": "other", "settings": {}, "group": null}`,
		`{"schema": 1, "mode": "byok", "settings": {"editor.fontSize": {"gateway": 1}}, "group": null}`,
		`{"schema": 1, "mode": "byok", "settings": {"chat.utilityModel": {"before": "x"}}, "group": null}`,
		`{"schema": 1, "mode": "byok", "settings": {}, "group": {"name": "Other", "vendor": "customendpoint", "models": []}}`,
	} {
		writeFile(t, f.statePath(), bad)
		if _, err := New().Switch(context.Background(), f.env, false, f.opts(nil)); err == nil || !strings.Contains(err.Error(), "gateway-switch-state.json") {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

func TestDryRunWritesNothing(t *testing.T) {
	g := newGateway(t, threeWires())
	f := newFixture(t)
	o := f.setupOpts()
	o.DryRun = true
	res, err := New().Setup(context.Background(), f.env, target.Connection{Root: g.url, Token: testToken}, o)
	if err != nil || len(res.Changed) != 3 {
		t.Fatalf("dry run: %+v %v", res, err)
	}
	entries, _ := os.ReadDir(f.userDir)
	if len(entries) != 0 {
		t.Fatalf("dry run wrote %v", entries)
	}
}

func TestStatusModeByok(t *testing.T) {
	f := newFixture(t)
	v := New()
	if st := v.Status(context.Background(), f.env, target.Options{Extra: map[string]string{flagUserDir: filepath.Join(f.env.Home, "nope")}}); st.Installed {
		t.Fatalf("missing VS Code = %+v", st)
	}
	if st := v.Status(context.Background(), f.env, f.opts(nil)); !st.Installed || st.Configured || st.Active {
		t.Fatalf("before setup = %+v", st)
	}
	f.setup(t, newGateway(t, threeWires()))
	st := v.Status(context.Background(), f.env, f.opts(nil))
	if !st.Configured || !st.Active || !strings.Contains(st.Detail, "BYOK") || !strings.Contains(st.Detail, "3 Modelle") {
		t.Fatalf("after setup = %+v", st)
	}
	if len(st.Warnings) != 1 || !strings.Contains(st.Warnings[0], "noch kein API-Schlüssel") || !strings.Contains(st.Warnings[0], "„Update API Key“") || !strings.Contains(st.Warnings[0], "„Chat: Manage Language Models“") {
		t.Fatalf("warnings without key = %v", st.Warnings)
	}
	f.enterAPIKey(t)
	if st := v.Status(context.Background(), f.env, f.opts(nil)); len(st.Warnings) != 0 {
		t.Fatalf("warnings with key = %v", st.Warnings)
	}
	f.switchTo(t, false)
	st = v.Status(context.Background(), f.env, f.opts(nil))
	if !st.Configured || st.Active || !strings.Contains(st.Detail, "BYOK") || len(st.Warnings) != 0 {
		t.Fatalf("after off = %+v", st)
	}
}

func TestTargetIdentity(t *testing.T) {
	v := New()
	if v.ID() != "vscode" || v.Title() != "VS Code (GitHub Copilot Chat)" {
		t.Fatalf("%s %s", v.ID(), v.Title())
	}
	var names []string
	for _, fl := range v.Flags() {
		names = append(names, fl.Name)
	}
	if !reflect.DeepEqual(names, []string{flagMode, flagUserDir, flagFlavor, flagBackupDir}) {
		t.Fatalf("flags = %v", names)
	}
	for _, a := range []target.Action{target.ActionSetup, target.ActionOn, target.ActionOff, target.ActionUpdate} {
		if !v.Supports(a) {
			t.Errorf("%s unsupported", a)
		}
	}
}

// stateJSON returns the decoded switch state.
func (f fixture) stateJSON(t *testing.T) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal(readFile(t, f.statePath()), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestSetupWhileOffKeepsTheApiKeyRef(t *testing.T) {
	g := newGateway(t, threeWires())
	f := newFixture(t)
	writeFile(t, f.settingsPath(), userSettings)
	f.setup(t, g)
	f.enterAPIKey(t)
	f.switchTo(t, false)

	res := f.setup(t, g)

	if ours := f.ours(t); ours["apiKey"] != apiKeyRef {
		t.Fatalf("apiKey = %v", ours["apiKey"])
	}
	if strings.Contains(res.Message, "Update API Key") {
		t.Errorf("setup asks for a key VS Code already holds:\n%s", res.Message)
	}
	if st := f.stateJSON(t); st["group"] != nil {
		t.Errorf("stored group kept while on: %v", st["group"])
	}
	// Off still restores the user's values from before.
	f.switchTo(t, false)
	f.wantSetting(t, "chat.utilityModel", "mine/x")
	f.wantSetting(t, "chat.agentHost.byokModels.enabled", false)
}

func TestStatusWarnsAboutABrokenState(t *testing.T) {
	f := newFixture(t)
	f.setup(t, newGateway(t, threeWires()))
	f.enterAPIKey(t)
	for _, on := range []bool{true, false} {
		if !on {
			writeFile(t, f.statePath(), `{"schema": 1, "mode": "byok", "settings": {}, "group": null}`)
			f.switchTo(t, false)
		}
		writeFile(t, f.statePath(), `{"schema": 2}`)
		st := New().Status(context.Background(), f.env, f.opts(nil))
		if !slices.Contains(st.Warnings, msgBrokenState) {
			t.Errorf("on=%v: warnings = %v", on, st.Warnings)
		}
	}
}

func TestUpdateClearsAStaleStoredGroup(t *testing.T) {
	g := newGateway(t, threeWires())
	f := newFixture(t)
	f.setup(t, g)
	groups := readFile(t, f.groupsPath())
	f.switchTo(t, false)
	// The group is back in the file while the state still stores it.
	writeFile(t, f.groupsPath(), string(groups))
	if _, err := runUpdate(t, f, testToken); err != nil {
		t.Fatal(err)
	}
	if st := f.stateJSON(t); st["group"] != nil {
		t.Fatalf("stale stored group kept: %v", st["group"])
	}
}

func TestMissingStateWhileOnDerivesTheOwnedKeys(t *testing.T) {
	g := newGateway(t, threeWires())
	f := newFixture(t)
	f.setup(t, g)
	if err := os.Remove(f.statePath()); err != nil {
		t.Fatal(err)
	}
	src, err := vscodecfg.SetKeys(readFile(t, f.settingsPath()), map[string]any{"chat.utilitySmallModel": "mine/z"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, f.settingsPath(), string(src))
	rows := threeWires()
	rows[1]["id"] = "gpt-y-mini"
	g.setRows(rows)

	if _, err := runUpdate(t, f, testToken); err != nil {
		t.Fatal(err)
	}
	f.wantSetting(t, "chat.utilityModel", "customendpoint/gpt-y-mini")
	f.wantSetting(t, "chat.utilitySmallModel", "mine/z")
	settings, _ := f.stateJSON(t)["settings"].(map[string]any)
	if len(settings) != 5 {
		t.Fatalf("state settings = %v", settings)
	}

	f.switchTo(t, false)
	f.wantSetting(t, "chat.agentHost.byokModels.enabled", nil)
	f.wantSetting(t, "chat.byokUtilityModelDefault", nil)
	f.wantSetting(t, "chat.utilityModel", nil)
	f.wantSetting(t, "chat.utilitySmallModel", "mine/z")
	f.wantSetting(t, keyCopilotEnable, nil)
	f.wantSetting(t, keyCopilotNES, nil)
}

// TestSetupNotesTheAuthSchemeDoesNotApply: a configured x-api-key scheme gets a
// note that it does not apply, saying who picks the header instead. In BYOK
// mode Copilot Chat does, per model (x-api-key for a Messages model, a bearer
// otherwise).
func TestSetupNotesTheAuthSchemeDoesNotApply(t *testing.T) {
	for _, c := range []struct {
		scheme gatewayapi.AuthScheme
		note   bool
	}{{"", false}, {gatewayapi.Bearer, false}, {gatewayapi.XAPIKey, true}} {
		g := newGateway(t, threeWires())
		f := newFixture(t)
		res, err := New().Setup(context.Background(), f.env, target.Connection{Root: g.url, Token: testToken, Scheme: c.scheme}, f.setupOpts())
		if err != nil {
			t.Fatal(err)
		}
		notes := schemeNotes(res.Warnings)
		if (len(notes) == 1) != c.note || len(notes) > 1 {
			t.Errorf("scheme %q: warnings = %v", c.scheme, res.Warnings)
		}
		for _, n := range notes {
			for _, want := range []string{"Copilot Chat", "Messages-Modell", "„x-api-key“", "„Authorization: Bearer“"} {
				if !strings.Contains(n, want) {
					t.Errorf("scheme %q: note lacks %q: %s", c.scheme, want, n)
				}
			}
			if strings.Contains(n, "immer") {
				t.Errorf("scheme %q: note claims one header for every model: %s", c.scheme, n)
			}
		}
		if _, auths := g.seen(); auths[0] != "Bearer "+testToken {
			t.Errorf("scheme %q: models fetched with %q", c.scheme, auths[0])
		}
	}
}

// schemeNotes returns the warnings about the auth_scheme setting.
func schemeNotes(warnings []string) []string {
	return slices.DeleteFunc(slices.Clone(warnings), func(w string) bool { return !strings.Contains(w, "auth_scheme") })
}

// A model with reasoning levels gets VS Code's Effort Level picker: the
// levels as supportsReasoningEffort and the body shape of its wire as
// reasoningEffortFormat. A model without levels gets neither key, so VS Code
// sends no effort and the upstream default applies.
func TestModelEntryDeclaresReasoningEffort(t *testing.T) {
	for _, c := range []struct {
		wire, format string
		levels       []string
	}{
		{copilotcat.WireMessages, "messages", []string{"low", "medium", "high", "max"}},
		{copilotcat.WireResponses, "responses", []string{"minimal", "low", "medium", "high"}},
		{copilotcat.WireChatCompletions, "chat-completions", []string{"low", "high"}},
		// An unknown wire is declared as chat completions; so is its effort.
		{"future", "chat-completions", []string{"low"}},
	} {
		e := modelEntry("https://gw.example", copilotcat.Model{ID: "m", Name: "m", Wire: c.wire, Reasoning: true, ReasoningLevels: c.levels})
		if got, want := targetutil.Get(e, "supportsReasoningEffort"), anyList(c.levels...); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: supportsReasoningEffort = %v, want %v", c.wire, got, want)
		}
		if f := targetutil.Get(e, "reasoningEffortFormat"); f != c.format {
			t.Errorf("%s: reasoningEffortFormat = %v, want %q", c.wire, f, c.format)
		}
		// Thinking stays off: VS Code would otherwise add its own thinking
		// parameters, which the effort does not need.
		for _, key := range []string{"thinking", "adaptiveThinking", "minThinkingBudget", "maxThinkingBudget"} {
			if v := targetutil.Get(e, key); v != nil {
				t.Errorf("%s: %s = %v, want unset", c.wire, key, v)
			}
		}
	}

	// The capability flag alone is no level list.
	e := modelEntry("https://gw.example", copilotcat.Model{ID: "m", Name: "m", Wire: copilotcat.WireMessages, Reasoning: true})
	for _, key := range []string{"supportsReasoningEffort", "reasoningEffortFormat"} {
		if v := targetutil.Get(e, key); v != nil {
			t.Errorf("no levels: %s = %v, want unset", key, v)
		}
	}
}

// VS Code sends a level on every request once a model has the picker: the
// user's pick, else medium or high (by model family) when listed, else the
// first level. Unless both are listed, the first level is therefore the
// gateway's default, and never off without one.
func TestModelEntryOrdersEffortLevelsForVSCodeDefault(t *testing.T) {
	for _, c := range []struct {
		name, def string
		levels    []string
		want      []any
	}{
		{"listing order without a default", "", []string{"low", "medium", "high"}, anyList("low", "medium", "high")},
		// VS Code picks medium or high here whatever the order.
		{"listing order with medium and high", "low", []string{"off", "low", "medium", "high"}, anyList("off", "low", "medium", "high")},
		{"default first", "high", []string{"off", "low", "high", "xhigh"}, anyList("high", "off", "low", "xhigh")},
		{"default already first", "low", []string{"low", "high"}, anyList("low", "high")},
		{"off last without a default", "", []string{"off", "low", "high"}, anyList("low", "high", "off")},
		{"off as the default stays first", "off", []string{"off", "low"}, anyList("off", "low")},
	} {
		e := modelEntry("https://gw.example", copilotcat.Model{
			ID: "m", Name: "m", Wire: copilotcat.WireChatCompletions, Reasoning: true,
			ReasoningLevels: c.levels, ReasoningDefault: c.def,
		})
		if got := targetutil.Get(e, "supportsReasoningEffort"); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: supportsReasoningEffort = %v, want %v", c.name, got, c.want)
		}
	}
}

func anyList(s ...string) []any {
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}

// userCopilotSettings has the user's own Copilot completion setting.
const userCopilotSettings = `{
	// my editor
	"editor.fontSize": 14,
	"github.copilot.enable": {"*": true, "python": true},
}
`

func (f fixture) wantCopilotOff(t *testing.T) {
	t.Helper()
	f.wantSetting(t, keyCopilotEnable, map[string]any{"*": false})
	f.wantSetting(t, keyCopilotNES, false)
}

func TestSetupSwitchesCopilotCompletionsOffAndOffRestores(t *testing.T) {
	for _, mode := range []string{modeBYOK, modeExtension} {
		t.Run(mode, func(t *testing.T) {
			if mode == modeExtension {
				newFakeCLI(t)
			}
			f := newFixture(t)
			writeFile(t, f.settingsPath(), userCopilotSettings)
			g := newGateway(t, threeWires())
			if _, err := New().Setup(context.Background(), f.env, target.Connection{Root: g.url, Token: testToken}, f.opts(map[string]string{flagMode: mode})); err != nil {
				t.Fatal(err)
			}
			f.wantCopilotOff(t)
			if s := string(readFile(t, f.settingsPath())); !strings.Contains(s, "// my editor") || !strings.Contains(s, `"editor.fontSize": 14`) {
				t.Errorf("settings.json lost user content:\n%s", s)
			}
			f.switchTo(t, false)
			f.wantSetting(t, keyCopilotEnable, map[string]any{"*": true, "python": true})
			f.wantSetting(t, keyCopilotNES, nil)
		})
	}
}

func TestOffLeavesAChangedCopilotKeyAlone(t *testing.T) {
	f := newFixture(t)
	f.setup(t, newGateway(t, threeWires()))
	src, err := vscodecfg.SetKeys(readFile(t, f.settingsPath()), map[string]any{keyCopilotNES: json.RawMessage("true")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, f.settingsPath(), string(src))
	f.switchTo(t, false)
	f.wantSetting(t, keyCopilotNES, true)
	f.wantSetting(t, keyCopilotEnable, nil)
}

// oldState is a switch state recorded before the Copilot keys existed.
func (f fixture) writeOldState(t *testing.T) {
	t.Helper()
	raw := readFile(t, f.statePath())
	var st map[string]any
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	settings := st["settings"].(map[string]any)
	delete(settings, keyCopilotEnable)
	delete(settings, keyCopilotNES)
	out, _ := json.Marshal(st)
	writeFile(t, f.statePath(), string(out))
	src, err := vscodecfg.SetKeys(readFile(t, f.settingsPath()), map[string]any{keyCopilotEnable: json.RawMessage(`{"*": true}`)}, []string{keyCopilotNES})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, f.settingsPath(), string(src))
}

func TestUpdateTakesOverCopilotKeysOfAnOldState(t *testing.T) {
	g := newGateway(t, threeWires())
	f := newFixture(t)
	f.setup(t, g)
	f.writeOldState(t)
	if _, err := runUpdate(t, f, testToken); err != nil {
		t.Fatal(err)
	}
	f.wantCopilotOff(t)
	f.switchTo(t, false)
	f.wantSetting(t, keyCopilotEnable, map[string]any{"*": true})
	f.wantSetting(t, keyCopilotNES, nil)
}

func TestOnAfterAnOldStateOffTakesOverCopilotKeys(t *testing.T) {
	g := newGateway(t, threeWires())
	f := newFixture(t)
	f.setup(t, g)
	f.switchTo(t, false)
	f.writeOldState(t)
	f.switchTo(t, true)
	f.wantCopilotOff(t)
	f.switchTo(t, false)
	f.wantSetting(t, keyCopilotEnable, map[string]any{"*": true})
	f.wantSetting(t, keyCopilotNES, nil)
}

func TestExtensionUpdateTakesOverCopilotKeysOfAnOldState(t *testing.T) {
	newFakeCLI(t)
	f := newFixture(t)
	f.extSetup(t, newGateway(t, threeWires()), testToken)
	f.writeOldState(t)
	res, err := New().Update(context.Background(), f.env, f.opts(nil))
	if err != nil || len(res.Changed) == 0 {
		t.Fatalf("update = %+v %v", res, err)
	}
	f.wantCopilotOff(t)
	f.switchTo(t, false)
	f.wantSetting(t, keyCopilotEnable, map[string]any{"*": true})
}

func TestStatusWarnsWhileCopilotCompletionsAreOn(t *testing.T) {
	f := newFixture(t)
	f.setup(t, newGateway(t, threeWires()))
	f.enterAPIKey(t)
	v := New()
	if st := v.Status(context.Background(), f.env, f.opts(nil)); slices.Contains(st.Warnings, msgCopilotCompletionsOn) {
		t.Fatalf("warned with the keys off: %v", st.Warnings)
	}
	for _, key := range []string{keyCopilotEnable, keyCopilotNES} {
		f.setup(t, newGateway(t, threeWires()))
		src, err := vscodecfg.SetKeys(readFile(t, f.settingsPath()), map[string]any{key: json.RawMessage(`{"*": true}`)}, nil)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, f.settingsPath(), string(src))
		if st := v.Status(context.Background(), f.env, f.opts(nil)); !slices.Contains(st.Warnings, msgCopilotCompletionsOn) {
			t.Errorf("%s on: warnings = %v", key, st.Warnings)
		}
	}
	// Gateway off: Copilot's completions are meant to be on.
	f.switchTo(t, false)
	if st := v.Status(context.Background(), f.env, f.opts(nil)); slices.Contains(st.Warnings, msgCopilotCompletionsOn) {
		t.Errorf("warned while off: %v", st.Warnings)
	}
}

func TestStatusWarnsInExtensionModeToo(t *testing.T) {
	newFakeCLI(t)
	f := newFixture(t)
	f.extSetup(t, newGateway(t, threeWires()), testToken)
	src, err := vscodecfg.SetKeys(readFile(t, f.settingsPath()), nil, []string{keyCopilotEnable})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, f.settingsPath(), string(src))
	if st := New().Status(context.Background(), f.env, f.opts(nil)); !slices.Contains(st.Warnings, msgCopilotCompletionsOn) {
		t.Errorf("warnings = %v", st.Warnings)
	}
}

func TestSetupChoicesListExtensionFirstAndDescribeBoth(t *testing.T) {
	c := New().(target.SetupChooser)
	opts := c.SetupChoices(target.Env{}, target.Options{})[0].Options
	if len(opts) != 2 || opts[0].Value != modeExtension || opts[1].Value != modeBYOK {
		t.Fatalf("options = %+v", opts)
	}
	if !strings.Contains(opts[0].Label, "Ghost Text") || !strings.Contains(opts[1].Label, "nur Chat") {
		t.Errorf("labels = %q / %q", opts[0].Label, opts[1].Label)
	}
}

func TestSetupOutputNamesGhostTextSteps(t *testing.T) {
	g := newGateway(t, threeWires())
	res := newFixture(t).setup(t, g)
	for _, want := range []string{"Ghost Text", "Extension-Modus", "Copilots", "Code-Vervollständigung"} {
		if !strings.Contains(res.Message, want) {
			t.Errorf("BYOK message lacks %q:\n%s", want, res.Message)
		}
	}
	newFakeCLI(t)
	res = newFixture(t).extSetup(t, g, testToken)
	if !strings.Contains(res.Message, "OP AI Gateway: Select completion model") {
		t.Errorf("Extension message lacks the command:\n%s", res.Message)
	}
}

func TestUpdateSwitchesReenabledCopilotCompletionsOffAgain(t *testing.T) {
	for _, mode := range []string{modeBYOK, modeExtension} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			writeFile(t, f.settingsPath(), userCopilotSettings)
			g := newGateway(t, threeWires())
			if mode == modeExtension {
				newFakeCLI(t)
			}
			if _, err := New().Setup(context.Background(), f.env, target.Connection{Root: g.url, Token: testToken}, f.opts(map[string]string{flagMode: mode})); err != nil {
				t.Fatal(err)
			}
			f.enterAPIKey2(t, mode)
			src, err := vscodecfg.SetKeys(readFile(t, f.settingsPath()), map[string]any{keyCopilotEnable: json.RawMessage(`{"*": true}`)}, nil)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, f.settingsPath(), string(src))
			v := New()
			if st := v.Status(context.Background(), f.env, f.opts(nil)); !slices.Contains(st.Warnings, msgCopilotCompletionsOn) {
				t.Fatalf("no warning: %v", st.Warnings)
			}
			if mode == modeExtension {
				if _, err := v.Update(context.Background(), f.env, f.opts(nil)); err != nil {
					t.Fatal(err)
				}
			} else if _, err := runUpdate(t, f, testToken); err != nil {
				t.Fatal(err)
			}
			f.wantCopilotOff(t)
			if st := v.Status(context.Background(), f.env, f.opts(nil)); slices.Contains(st.Warnings, msgCopilotCompletionsOn) {
				t.Fatalf("still warns: %v", st.Warnings)
			}
			f.switchTo(t, false)
			f.wantSetting(t, keyCopilotEnable, map[string]any{"*": true, "python": true})
			f.wantSetting(t, keyCopilotNES, nil)
		})
	}
}

// enterAPIKey2 enters the API key in BYOK mode only.
func (f fixture) enterAPIKey2(t *testing.T, mode string) {
	t.Helper()
	if mode == modeBYOK {
		f.enterAPIKey(t)
	}
}

func TestExtensionUpdateMessageMatchesWhatItDid(t *testing.T) {
	newFakeCLI(t)
	f := newFixture(t)
	f.extSetup(t, newGateway(t, threeWires()), testToken)
	res, err := New().Update(context.Background(), f.env, f.opts(nil))
	if err != nil || strings.Contains(res.Message, "abgeschaltet") || !strings.Contains(res.Message, "nichts zu tun") {
		t.Fatalf("no-op update = %+v %v", res, err)
	}
	// The user turned Copilot's completions back on: update re-puts the keys
	// and says so, without claiming there was nothing to do.
	src, err := vscodecfg.SetKeys(readFile(t, f.settingsPath()), map[string]any{keyCopilotEnable: json.RawMessage(`{"*": true}`)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, f.settingsPath(), string(src))
	res, err = New().Update(context.Background(), f.env, f.opts(nil))
	if err != nil || len(res.Changed) == 0 {
		t.Fatalf("update after the user turned Copilot back on = %+v %v", res, err)
	}
	if !strings.Contains(res.Message, msgCopilotOffNow) || strings.Contains(res.Message, "nichts zu tun") {
		t.Fatalf("update message = %q, want %q and no \"nichts zu tun\"", res.Message, msgCopilotOffNow)
	}
	f.wantCopilotOff(t)
}

func TestExtensionOnAfterAnOldStateOffTakesOverCopilotKeys(t *testing.T) {
	newFakeCLI(t)
	f := newFixture(t)
	g := newGateway(t, threeWires())
	f.extSetup(t, g, testToken)
	f.switchTo(t, false)
	f.writeOldState(t)
	if _, err := New().(target.TokenActor).RunWithToken(context.Background(), f.env, target.ActionOn, testToken, f.opts(nil)); err != nil {
		t.Fatal(err)
	}
	f.wantCopilotOff(t)
	f.switchTo(t, false)
	f.wantSetting(t, keyCopilotEnable, map[string]any{"*": true})
	f.wantSetting(t, keyCopilotNES, nil)
}
