// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vscode

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"op-ai-gateway-connect/internal/gatewayapi"
	"op-ai-gateway-connect/internal/target"
	"op-ai-gateway-connect/internal/vscodecfg"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeCode is the fake code CLI TestMain builds; testCLI is the CLI the
// located install reports ("" simulates a VS Code without one). No test
// ever reaches a real code CLI.
var fakeCode, testCLI string

func TestMain(m *testing.M) { os.Exit(runTests(m)) }

func runTests(m *testing.M) int {
	dir, err := os.MkdirTemp("", "fakecode-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(dir)
	fakeCode = filepath.Join(dir, "code")
	if runtime.GOOS == "windows" {
		fakeCode += ".exe"
	}
	build := exec.Command("go", "build", "-o", fakeCode, "./testdata/fakecode")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build fakecode: %v\n%s", err, out)
		return 1
	}
	testCLI = fakeCode
	locateInstall = func(env target.Env, userDir, flavor string) (vscodecfg.Install, error) {
		inst, err := vscodecfg.Locate(env, userDir, flavor)
		inst.CLI = testCLI
		return inst, err
	}
	return m.Run()
}

// withoutCLI makes the located VS Code have no code CLI for one test.
func withoutCLI(t *testing.T) {
	t.Helper()
	testCLI = ""
	t.Cleanup(func() { testCLI = fakeCode })
}

// codeCall is one recorded invocation of the fake code CLI.
type codeCall struct {
	Args   []string `json:"args"`
	Env    []string `json:"env"`
	SHA256 string   `json:"sha256"`
	Mode   string   `json:"mode"`
}

// fakeCLI is the record directory of the fake code CLI for one test; it
// also points the temporary directory at a private one, so a leftover
// download is visible.
type fakeCLI struct{ dir, tmp string }

func newFakeCLI(t *testing.T) fakeCLI {
	t.Helper()
	c := fakeCLI{dir: t.TempDir(), tmp: t.TempDir()}
	t.Setenv("FAKECODE_DIR", c.dir)
	for _, k := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(k, c.tmp)
	}
	return c
}

func (c fakeCLI) calls(t *testing.T) []codeCall {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(c.dir, "calls.jsonl"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []codeCall
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var call codeCall
		if err := json.Unmarshal(sc.Bytes(), &call); err != nil {
			t.Fatal(err)
		}
		out = append(out, call)
	}
	return out
}

// actions are the recorded calls without the --list-extensions queries.
func (c fakeCLI) actions(t *testing.T) []codeCall {
	t.Helper()
	var out []codeCall
	for _, call := range c.calls(t) {
		if len(call.Args) == 0 || call.Args[0] != "--list-extensions" {
			out = append(out, call)
		}
	}
	return out
}

func (c fakeCLI) installed(t *testing.T) bool {
	t.Helper()
	raw, _ := os.ReadFile(filepath.Join(c.dir, "installed"))
	return strings.Contains(string(raw), extensionID)
}

// tmpEmpty fails when a download was left in the temporary directory.
func (c fakeCLI) tmpEmpty(t *testing.T) {
	t.Helper()
	entries, err := os.ReadDir(c.tmp)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("temporary files left: %v", entries)
	}
}

func (f fixture) extOpts() target.Options { return f.opts(map[string]string{flagMode: modeExtension}) }

func (f fixture) handoffPath() string {
	return filepath.Join(f.userDir, "globalStorage", "op-ai-gateway.op-ai-gateway", "handoff.json")
}

func (f fixture) extSetup(t *testing.T, g *gateway, token string) target.Result {
	t.Helper()
	res, err := New().Setup(context.Background(), f.env, target.Connection{Root: g.url, Token: token}, f.extOpts())
	if err != nil {
		t.Fatalf("Setup(extension): %v", err)
	}
	assertNoSecret(t, res, token)
	return res
}

func assertNoSecret(t *testing.T, res target.Result, token string) {
	t.Helper()
	for _, s := range append(append([]string{res.Message, res.BackupDir}, res.Changed...), res.Warnings...) {
		if strings.Contains(s, token) {
			t.Fatalf("token in result text %q", s)
		}
	}
}

// assertTokenOnlyIn fails when a file under the home other than allowed
// holds token.
func (f fixture) assertTokenOnlyIn(t *testing.T, token string, allowed ...string) {
	t.Helper()
	err := filepath.WalkDir(f.env.Home, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if bytes.Contains(readFile(t, p), []byte(token)) && !slices.Contains(allowed, p) {
			t.Errorf("token written to %s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// handoff returns the decoded handoff file.
func (f fixture) handoff(t *testing.T) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal(readFile(t, f.handoffPath()), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestExtensionSetupInstallsAndWritesHandoff(t *testing.T) {
	code := newFakeCLI(t)
	g := newGateway(t, threeWires())
	f := newFixture(t)
	writeFile(t, f.settingsPath(), userSettings)

	res := f.extSetup(t, g, testToken)

	actions := code.actions(t)
	if len(actions) != 1 {
		t.Fatalf("code calls = %+v", actions)
	}
	install := actions[0]
	if len(install.Args) != 3 || install.Args[0] != "--install-extension" || install.Args[2] != "--force" {
		t.Fatalf("install args = %q", install.Args)
	}
	if install.SHA256 != sha(g.ext.vsix) {
		t.Errorf("installed %s, gateway served %s", install.SHA256, sha(g.ext.vsix))
	}
	if runtime.GOOS != "windows" && install.Mode != "600" {
		t.Errorf("download mode = %s", install.Mode)
	}
	if !code.installed(t) {
		t.Error("extension not installed")
	}
	code.tmpEmpty(t)

	// vsix_sha256 names the verified build the extension now runs.
	want := map[string]any{"gateway_url": g.url, "token": testToken, "vsix_sha256": sha(g.ext.vsix)}
	if got := f.handoff(t); !reflect.DeepEqual(got, want) {
		t.Fatalf("handoff = %v", got)
	}
	assertMode(t, f.handoffPath(), 0o600)
	assertMode(t, filepath.Dir(f.handoffPath()), 0o700)
	assertMode(t, filepath.Dir(filepath.Dir(f.handoffPath())), 0o700)

	f.wantSetting(t, "chat.agentHost.byokModels.enabled", true)
	f.wantSetting(t, "chat.byokUtilityModelDefault", "mainAgent")
	f.wantSetting(t, "chat.utilityModel", "op-ai-gateway/gpt-x-mini")
	f.wantSetting(t, "chat.utilitySmallModel", "op-ai-gateway/gpt-x-mini")
	if _, err := os.Stat(f.groupsPath()); !os.IsNotExist(err) {
		t.Errorf("extension setup wrote chatLanguageModels.json: %v", err)
	}
	if st := f.stateJSON(t); st["mode"] != modeExtension || st["gateway"] != g.url || st["active"] != true {
		t.Errorf("state = %v", st)
	}

	uris, auths := g.seen()
	if !reflect.DeepEqual(uris, []string{"/v1/models?flavors=all", manifestPath, extensionPath}) {
		t.Errorf("gateway saw %v", uris)
	}
	for _, a := range auths {
		if a != "Bearer "+testToken {
			t.Errorf("auth = %q", a)
		}
	}
	for _, want := range []string{"neu laden", "Konten-Menü", "abmelden"} {
		if !strings.Contains(res.Message, want) {
			t.Errorf("message lacks %q:\n%s", want, res.Message)
		}
	}
	if strings.Contains(res.Message, "Update API Key") || strings.Contains(res.Message, "API-Schlüssel") {
		t.Errorf("message asks for an API key:\n%s", res.Message)
	}
	if !slices.Contains(res.Changed, f.handoffPath()) {
		t.Errorf("changed = %v", res.Changed)
	}
	f.assertTokenOnlyIn(t, testToken, f.handoffPath())

	st := New().Status(context.Background(), f.env, f.opts(nil))
	if !st.Configured || !st.Active || len(st.Warnings) != 0 {
		t.Fatalf("status = %+v", st)
	}
	for _, want := range []string{"Extension", "0.1.0", "beim nächsten Start von VS Code übernommen"} {
		if !strings.Contains(st.Detail, want) {
			t.Errorf("status detail lacks %q: %s", want, st.Detail)
		}
	}
	// The extension consumed the handoff: no pending note.
	if err := os.Remove(f.handoffPath()); err != nil {
		t.Fatal(err)
	}
	if st := New().Status(context.Background(), f.env, f.opts(nil)); strings.Contains(st.Detail, "übernommen") {
		t.Errorf("status after consume = %+v", st)
	}
}

func TestExtensionSetupRejectsChecksumMismatch(t *testing.T) {
	wrong := strings.Repeat("0", 64)
	for _, c := range []struct {
		name string
		ext  extension
		want string
	}{
		{"header", extension{headerSum: wrong}, "Prüfsumme"},
		{"manifest", extension{manifestSum: wrong}, "Prüfsumme"},
		{"no header", extension{noHeader: true}, "Prüfsumme"},
		{"unavailable", extension{unavailable: true}, "keine VS-Code-Erweiterung"},
	} {
		t.Run(c.name, func(t *testing.T) {
			code := newFakeCLI(t)
			g := newGateway(t, threeWires())
			c.ext.vsix = []byte("PK tampered")
			g.setExtension(c.ext)
			f := newFixture(t)
			_, err := New().Setup(context.Background(), f.env, target.Connection{Root: g.url, Token: testToken}, f.extOpts())
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v", err)
			}
			if calls := code.actions(t); len(calls) != 0 {
				t.Errorf("code ran: %+v", calls)
			}
			code.tmpEmpty(t)
			if entries, _ := os.ReadDir(f.userDir); len(entries) != 0 {
				t.Errorf("files written: %v", entries)
			}
		})
	}
}

func TestExtensionSetupNeedsTheCLI(t *testing.T) {
	g := newGateway(t, threeWires())
	f := newFixture(t)
	withoutCLI(t)
	conn := target.Connection{Root: g.url, Token: testToken}
	err := New().(target.Preflighter).PreflightSetup(context.Background(), f.env, g.url, f.extOpts())
	if err == nil || !strings.Contains(err.Error(), "Install 'code' command in PATH") || !strings.Contains(err.Error(), "--mode byok") {
		t.Fatalf("preflight: %v", err)
	}
	if _, err := New().Setup(context.Background(), f.env, conn, f.extOpts()); err == nil {
		t.Fatal("setup without CLI succeeded")
	}
	if uris, _ := g.seen(); len(uris) != 0 {
		t.Fatalf("gateway contacted: %v", uris)
	}
}

func TestExtensionSetupReportsCLIFailure(t *testing.T) {
	code := newFakeCLI(t)
	t.Setenv("FAKECODE_FAIL", "Unable to install extension: "+strings.Repeat("x", 600))
	g := newGateway(t, threeWires())
	f := newFixture(t)
	_, err := New().Setup(context.Background(), f.env, target.Connection{Root: g.url, Token: testToken}, f.extOpts())
	if err == nil || !strings.Contains(err.Error(), "Unable to install extension") || len(err.Error()) > 700 {
		t.Fatalf("err = %v", err)
	}
	code.tmpEmpty(t)
	if entries, _ := os.ReadDir(f.userDir); len(entries) != 0 {
		t.Errorf("files written: %v", entries)
	}
}

func TestSecondSetupReplacesHandoff(t *testing.T) {
	newFakeCLI(t)
	g := newGateway(t, threeWires())
	f := newFixture(t)
	f.extSetup(t, g, "first-token-1")
	// VS Code was not started: the first handoff is still there.
	res := f.extSetup(t, g, "second-token-2")

	if got := f.handoff(t); !reflect.DeepEqual(got, map[string]any{"gateway_url": g.url, "token": "second-token-2", "vsix_sha256": sha(g.ext.vsix)}) {
		t.Fatalf("handoff = %v", got)
	}
	assertMode(t, f.handoffPath(), 0o600)
	if !slices.Contains(res.Changed, f.handoffPath()) {
		t.Errorf("changed = %v", res.Changed)
	}
	// The replaced token is gone, backups included.
	f.assertTokenOnlyIn(t, "first-token-1")
	f.assertTokenOnlyIn(t, "second-token-2", f.handoffPath())
}

func TestSwitchByokToExtensionRemovesGroup(t *testing.T) {
	code := newFakeCLI(t)
	g := newGateway(t, threeWires())
	f := newFixture(t)
	writeFile(t, f.groupsPath(), "[\n\t// mine\n\t"+userGroup+"\n]\n")
	writeFile(t, f.settingsPath(), userSettings)
	f.setup(t, g)
	f.enterAPIKey(t)

	f.extSetup(t, g, testToken)

	if f.ours(t) != nil {
		t.Fatal("BYOK group left")
	}
	if groups := f.groups(t); len(groups) != 1 || groups[0].(map[string]any)["name"] != "Mine" {
		t.Fatalf("groups = %v", groups)
	}
	if !strings.Contains(string(readFile(t, f.groupsPath())), "// mine") {
		t.Error("user comment lost")
	}
	stored, _ := f.stateJSON(t)["group"].(map[string]any)
	if stored["apiKey"] != apiKeyRef {
		t.Errorf("stored group = %v", stored)
	}
	f.wantSetting(t, "chat.utilityModel", "op-ai-gateway/gpt-x-mini")
	if !code.installed(t) {
		t.Error("extension not installed")
	}
	st := New().Status(context.Background(), f.env, f.opts(nil))
	if !st.Active || !strings.Contains(st.Detail, "Extension") {
		t.Errorf("status = %+v", st)
	}

	// Off restores the values from before the first (BYOK) setup.
	f.switchTo(t, false)
	f.wantSetting(t, "chat.utilityModel", "mine/x")
	f.wantSetting(t, "chat.agentHost.byokModels.enabled", false)
	f.wantSetting(t, "chat.byokUtilityModelDefault", nil)
}

func TestSwitchExtensionToByokUninstalls(t *testing.T) {
	code := newFakeCLI(t)
	g := newGateway(t, threeWires())
	f := newFixture(t)
	writeFile(t, f.settingsPath(), userSettings)
	f.setup(t, g)
	f.enterAPIKey(t)
	f.extSetup(t, g, testToken)

	res := f.setup(t, g)

	actions := code.actions(t)
	last := actions[len(actions)-1]
	if !reflect.DeepEqual(last.Args, []string{"--uninstall-extension", extensionID}) {
		t.Fatalf("last code call = %q", last.Args)
	}
	if code.installed(t) {
		t.Error("extension still installed")
	}
	if _, err := os.Stat(f.handoffPath()); !os.IsNotExist(err) {
		t.Errorf("leftover handoff kept: %v", err)
	}
	want := expectedGroup(g.url)
	want["apiKey"] = apiKeyRef
	if ours := f.ours(t); !reflect.DeepEqual(ours, want) {
		t.Fatalf("group = %v", ours)
	}
	if strings.Contains(res.Message, "Update API Key") {
		t.Errorf("setup asks for a key VS Code already holds:\n%s", res.Message)
	}
	f.wantSetting(t, "chat.utilityModel", "customendpoint/gpt-x-mini")
	if st := f.stateJSON(t); st["mode"] != modeBYOK || st["group"] != nil {
		t.Errorf("state = %v", st)
	}
	f.assertTokenNowhere(t)

	f.switchTo(t, false)
	f.wantSetting(t, "chat.utilityModel", "mine/x")
	f.wantSetting(t, "chat.agentHost.byokModels.enabled", false)
}

func TestOffUninstallsAndRevertsKeys(t *testing.T) {
	code := newFakeCLI(t)
	g := newGateway(t, threeWires())
	f := newFixture(t)
	writeFile(t, f.settingsPath(), userSettings)
	f.extSetup(t, g, testToken)
	v := New()
	ta := v.(target.TokenActor)

	res := f.switchTo(t, false)

	actions := code.actions(t)
	if last := actions[len(actions)-1]; !reflect.DeepEqual(last.Args, []string{"--uninstall-extension", extensionID}) {
		t.Fatalf("last code call = %q", last.Args)
	}
	if code.installed(t) {
		t.Error("extension still installed")
	}
	if _, err := os.Stat(f.handoffPath()); !os.IsNotExist(err) {
		t.Errorf("leftover handoff kept: %v", err)
	}
	f.wantSetting(t, "chat.agentHost.byokModels.enabled", false)
	f.wantSetting(t, "chat.byokUtilityModelDefault", nil)
	f.wantSetting(t, "chat.utilityModel", "mine/x")
	f.wantSetting(t, "chat.utilitySmallModel", nil)
	if settings := string(readFile(t, f.settingsPath())); !strings.Contains(settings, "\t// my editor\n\t\"editor.fontSize\": 14, // keep\n") {
		t.Errorf("settings.json lost user content:\n%s", settings)
	}
	if !strings.Contains(res.Message, "GitHub Copilot") {
		t.Errorf("off message = %q", res.Message)
	}
	if st := v.Status(context.Background(), f.env, f.opts(nil)); !st.Configured || st.Active || !strings.Contains(st.Detail, "Extension") {
		t.Errorf("status after off = %+v", st)
	}
	if again := f.switchTo(t, false); len(again.Changed) != 0 || !strings.Contains(again.Message, "bereits") {
		t.Errorf("second off = %+v", again)
	}
	f.assertTokenNowhere(t)

	// On reinstalls from the gateway, which needs the token.
	if !v.NeedsCredentials(target.ActionOn, f.opts(nil)) {
		t.Fatal("on needs no credentials")
	}
	if need, err := ta.NeedsToken(context.Background(), f.env, target.ActionOn, f.opts(nil)); err != nil || !need {
		t.Fatalf("NeedsToken(on) = %v %v", need, err)
	}
	if need, err := ta.NeedsToken(context.Background(), f.env, target.ActionOff, f.opts(nil)); err != nil || need {
		t.Fatalf("NeedsToken(off) = %v %v", need, err)
	}
	if _, err := v.Switch(context.Background(), f.env, true, f.opts(nil)); err == nil {
		t.Fatal("on without token succeeded")
	}
	res, err := ta.RunWithToken(context.Background(), f.env, target.ActionOn, testToken, f.opts(nil))
	if err != nil {
		t.Fatal(err)
	}
	assertNoToken(t, res)
	if h := f.handoff(t); !code.installed(t) || h["token"] != testToken || h["vsix_sha256"] != sha(g.ext.vsix) {
		t.Fatalf("on did not reinstall and hand the token and build over: %v", h)
	}
	f.wantSetting(t, "chat.utilityModel", "op-ai-gateway/gpt-x-mini")
	f.wantSetting(t, "chat.agentHost.byokModels.enabled", true)
	if !strings.Contains(res.Message, "Konten-Menü") {
		t.Errorf("on message = %q", res.Message)
	}
	// Already on: no token, nothing to do.
	if need, err := ta.NeedsToken(context.Background(), f.env, target.ActionOn, f.opts(nil)); err != nil || need {
		t.Fatalf("NeedsToken(on) while on = %v %v", need, err)
	}
	if again := f.switchTo(t, true); len(again.Changed) != 0 || !strings.Contains(again.Message, "bereits") {
		t.Errorf("second on = %+v", again)
	}
	// Off and on round-trip the user's values.
	f.switchTo(t, false)
	f.wantSetting(t, "chat.utilityModel", "mine/x")
}

func TestExtensionUpdateIsANoop(t *testing.T) {
	newFakeCLI(t)
	g := newGateway(t, threeWires())
	f := newFixture(t)
	f.extSetup(t, g, testToken)
	uris, _ := g.seen()
	ta := New().(target.TokenActor)
	if need, err := ta.NeedsToken(context.Background(), f.env, target.ActionUpdate, f.opts(nil)); err != nil || need {
		t.Fatalf("NeedsToken(update) = %v %v", need, err)
	}
	res, err := New().Update(context.Background(), f.env, f.opts(nil))
	if err != nil || len(res.Changed) != 0 || !strings.Contains(res.Message, "aktualisiert sich die OP-AI-Gateway-Erweiterung selbst") {
		t.Fatalf("update = %+v %v", res, err)
	}
	if after, _ := g.seen(); len(after) != len(uris) {
		t.Error("update contacted the gateway")
	}
}

func TestTokenNeverInArgs(t *testing.T) {
	code := newFakeCLI(t)
	g := newGateway(t, threeWires())
	f := newFixture(t)
	f.setup(t, g)
	f.extSetup(t, g, testToken)
	f.switchTo(t, false)
	if _, err := New().(target.TokenActor).RunWithToken(context.Background(), f.env, target.ActionOn, testToken, f.opts(nil)); err != nil {
		t.Fatal(err)
	}
	New().Status(context.Background(), f.env, f.opts(nil))
	f.setup(t, g)

	calls := code.calls(t)
	if len(calls) < 4 {
		t.Fatalf("code calls = %d", len(calls))
	}
	for _, call := range calls {
		for _, s := range append(slices.Clone(call.Args), call.Env...) {
			if strings.Contains(s, testToken) {
				t.Fatalf("token passed to code: %q", s)
			}
		}
	}
	uris, _ := g.seen()
	for _, u := range uris {
		if strings.Contains(u, testToken) {
			t.Fatalf("token in URL %q", u)
		}
	}
}

func TestExtensionDryRunInstallsAndWritesNothing(t *testing.T) {
	code := newFakeCLI(t)
	g := newGateway(t, threeWires())
	f := newFixture(t)
	o := f.extOpts()
	o.DryRun = true
	res, err := New().Setup(context.Background(), f.env, target.Connection{Root: g.url, Token: testToken}, o)
	if err != nil || !slices.Contains(res.Changed, f.handoffPath()) || res.Message != "" {
		t.Fatalf("dry run: %+v %v", res, err)
	}
	if calls := code.calls(t); len(calls) != 0 {
		t.Errorf("code ran: %+v", calls)
	}
	code.tmpEmpty(t)
	if entries, _ := os.ReadDir(f.userDir); len(entries) != 0 {
		t.Fatalf("dry run wrote %v", entries)
	}
}

func TestExtensionSwitchNeedsTheCLI(t *testing.T) {
	newFakeCLI(t)
	g := newGateway(t, threeWires())
	f := newFixture(t)
	f.extSetup(t, g, testToken)
	withoutCLI(t)
	if _, err := New().Switch(context.Background(), f.env, false, f.opts(nil)); err == nil || !strings.Contains(err.Error(), "Install 'code' command in PATH") {
		t.Fatalf("off without CLI: %v", err)
	}
	if _, err := New().Setup(context.Background(), f.env, target.Connection{Root: g.url, Token: testToken}, f.setupOpts()); err == nil || !strings.Contains(err.Error(), "code") {
		t.Fatalf("switch to BYOK without CLI: %v", err)
	}
	if _, err := os.Stat(f.handoffPath()); err != nil {
		t.Fatalf("handoff removed by a failed run: %v", err)
	}
	testCLI = fakeCode
	f.switchTo(t, false)
	withoutCLI(t)
	if _, err := New().(target.TokenActor).NeedsToken(context.Background(), f.env, target.ActionOn, f.opts(nil)); err == nil || !strings.Contains(err.Error(), "code") {
		t.Fatalf("on without CLI: %v", err)
	}
	// Off without a CLI has nothing to uninstall: BYOK setup proceeds.
	f.setup(t, g)
	if st := f.stateJSON(t); st["mode"] != modeBYOK {
		t.Fatalf("state = %v", st)
	}
}

func TestExtensionStatusWarnings(t *testing.T) {
	code := newFakeCLI(t)
	g := newGateway(t, threeWires())
	f := newFixture(t)
	f.extSetup(t, g, testToken)
	// The user uninstalled the extension behind gateway-connect's back.
	if err := os.Remove(filepath.Join(code.dir, "installed")); err != nil {
		t.Fatal(err)
	}
	st := New().Status(context.Background(), f.env, f.opts(nil))
	if !st.Active || !slices.Contains(st.Warnings, msgExtNotInstalled) {
		t.Fatalf("status = %+v", st)
	}
	t.Setenv("FAKECODE_FAIL", "boom")
	st = New().Status(context.Background(), f.env, f.opts(nil))
	if !slices.Contains(st.Warnings, msgExtListFailed) {
		t.Fatalf("status = %+v", st)
	}
	// A hanging CLI costs status a short wait and a warning, not an error.
	t.Setenv("FAKECODE_FAIL", "")
	t.Setenv("FAKECODE_SLEEP", "10s")
	statusListTimeout = 200 * time.Millisecond
	t.Cleanup(func() { statusListTimeout = 10 * time.Second })
	start := time.Now()
	st = New().Status(context.Background(), f.env, f.opts(nil))
	if !slices.Contains(st.Warnings, msgExtListFailed) || !st.Active || time.Since(start) > 5*time.Second {
		t.Fatalf("status with a hanging CLI = %+v after %v", st, time.Since(start))
	}
	withoutCLI(t)
	if st := New().Status(context.Background(), f.env, f.opts(nil)); len(st.Warnings) != 0 || !st.Active {
		t.Fatalf("status without CLI = %+v", st)
	}
}

func TestBrokenExtensionStateIsRejected(t *testing.T) {
	newFakeCLI(t)
	f := newFixture(t)
	f.extSetup(t, newGateway(t, threeWires()), testToken)
	for _, bad := range []string{
		`{"schema": 1, "mode": "extension", "settings": {}, "group": null}`,
		`{"schema": 1, "mode": "extension", "gateway": "ftp://x", "active": true, "settings": {}, "group": null}`,
		`{"schema": 1, "mode": "extension", "gateway": "https://gw.example/v1", "active": true, "settings": {}, "group": null}`,
		`{"schema": 1, "mode": "extension", "gateway": "https://gw.example", "active": "yes", "settings": {}, "group": null}`,
		`{"schema": 1, "mode": "byok", "gateway": "https://gw.example", "active": true, "settings": {}, "group": null}`,
	} {
		writeFile(t, f.statePath(), bad)
		if _, err := New().Switch(context.Background(), f.env, false, f.opts(nil)); err == nil || !strings.Contains(err.Error(), "gateway-switch-state.json") {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

func TestConsumedHandoffDoesNotBlockOffOrBYOK(t *testing.T) {
	for _, toBYOK := range []bool{false, true} {
		code := newFakeCLI(t)
		g := newGateway(t, threeWires())
		f := newFixture(t)
		f.extSetup(t, g, testToken)
		// The extension consumed the handoff on its first start.
		if err := os.Remove(f.handoffPath()); err != nil {
			t.Fatal(err)
		}
		if toBYOK {
			f.setup(t, g)
			if f.ours(t) == nil {
				t.Fatal("no BYOK group")
			}
		} else {
			f.switchTo(t, false)
		}
		if code.installed(t) {
			t.Errorf("toBYOK=%v: extension still installed", toBYOK)
		}
		if _, err := os.Stat(f.handoffPath()); !os.IsNotExist(err) {
			t.Errorf("toBYOK=%v: handoff recreated: %v", toBYOK, err)
		}
	}
}

func TestFailedWriteAfterUninstallSaysRerunCompletes(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions enforced")
	}
	code := newFakeCLI(t)
	g := newGateway(t, threeWires())
	f := newFixture(t)
	f.extSetup(t, g, testToken)
	own := filepath.Dir(f.statePath())
	if err := os.Chmod(own, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(own, 0o700) })

	_, err := New().Switch(context.Background(), f.env, false, f.opts(nil))
	if err == nil || !strings.Contains(err.Error(), "bereits deinstalliert") || !strings.Contains(err.Error(), "Denselben Befehl erneut ausführen") {
		t.Fatalf("err = %v", err)
	}
	if code.installed(t) {
		t.Error("extension still installed")
	}
	if st := f.stateJSON(t); st["active"] != true {
		t.Fatalf("state changed: %v", st)
	}

	// Running off again completes the switch.
	if err := os.Chmod(own, 0o700); err != nil {
		t.Fatal(err)
	}
	f.switchTo(t, false)
	if st := f.stateJSON(t); st["active"] != false {
		t.Fatalf("state after rerun = %v", st)
	}
	if _, err := os.Stat(f.handoffPath()); !os.IsNotExist(err) {
		t.Errorf("handoff kept: %v", err)
	}
}

// TestExtensionSetupNotesTheAuthSchemeDoesNotApply: in Extension mode the
// extension sends the bearer on every wire, so a configured x-api-key scheme
// gets a note that says so, not the BYOK one about Copilot Chat's per-model
// choice.
func TestExtensionSetupNotesTheAuthSchemeDoesNotApply(t *testing.T) {
	newFakeCLI(t)
	g := newGateway(t, threeWires())
	f := newFixture(t)
	res, err := New().Setup(context.Background(), f.env, target.Connection{Root: g.url, Token: testToken, Scheme: gatewayapi.XAPIKey}, f.extOpts())
	if err != nil {
		t.Fatal(err)
	}
	notes := schemeNotes(res.Warnings)
	if len(notes) != 1 {
		t.Fatalf("warnings = %v", res.Warnings)
	}
	for _, want := range []string{"Erweiterung OP AI Gateway", "„Authorization: Bearer“"} {
		if !strings.Contains(notes[0], want) {
			t.Errorf("note lacks %q: %s", want, notes[0])
		}
	}
	if strings.Contains(notes[0], "Copilot Chat") {
		t.Errorf("extension note speaks of Copilot Chat's header choice: %s", notes[0])
	}
}
