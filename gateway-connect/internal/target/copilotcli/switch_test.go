// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package copilotcli

import (
	"context"
	"op-ai-gateway-connect/internal/jsonobj"
	"op-ai-gateway-connect/internal/target"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// copilotFile is the name of the real CLI in a PATH directory.
func copilotFile() string {
	if runtime.GOOS == "windows" {
		return "copilot.exe"
	}
	return "copilot"
}

func expectedWrapperPath(env target.Env) string {
	name := "copilot"
	if runtime.GOOS == "windows" {
		name = "copilot.cmd"
	}
	return filepath.Join(env.Home, ".copilot", "bin", name)
}

func expectedBinDir(env target.Env) string {
	return filepath.Join(env.Home, ".copilot", "bin")
}

// fakeCopilot writes a copilot into dir that prints its environment and
// arguments.
func fakeCopilot(t *testing.T, dir string) string {
	t.Helper()
	p := filepath.Join(dir, copilotFile())
	writeFile(t, p, "#!/bin/sh\n/usr/bin/env\nprintf 'ARGS:%s\\n' \"$*\"\n")
	if err := os.Chmod(p, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// withEnv returns env with other variables (same home).
func withEnv(env target.Env, vars map[string]string) target.Env {
	env.Getenv = func(k string) string { return vars[k] }
	return env
}

func pathList(dirs ...string) string {
	return strings.Join(dirs, string(os.PathListSeparator))
}

func readText(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func assertPerm(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != want {
		t.Fatalf("%s mode = %v, want %v", path, fi.Mode().Perm(), want)
	}
}

func switchTo(t *testing.T, env target.Env, on bool) target.Result {
	t.Helper()
	res, err := New().Switch(context.Background(), env, on, opts(false))
	if err != nil {
		t.Fatalf("Switch(%v): %v", on, err)
	}
	assertNoToken(t, res, testToken)
	return res
}

// addUserModel appends a model of the user's provider to providers.json.
func addUserModel(t *testing.T, path, id string) {
	t.Helper()
	obj, err := jsonobj.DecodeObject([]byte(readText(t, path)))
	if err != nil {
		t.Fatal(err)
	}
	m := &jsonobj.Object{}
	m.Set("id", id)
	m.Set("provider", "mine")
	models, _ := obj.Get("models")
	obj.Set("models", append(models.([]any), m))
	raw, err := jsonobj.Encode(obj)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, string(raw))
}

func TestOffSwitchRemovesOnlyGatewayEntries(t *testing.T) {
	g := newGateway(t, threeWires())
	realDir := t.TempDir()
	fakeCopilot(t, realDir)
	env := testEnv(t, map[string]string{"PATH": realDir})
	path := defaultProvidersPath(env)
	writeFile(t, path, `{"providers": [`+userProvider+`], "models": [`+userModel+`]}`)
	setup(t, env, g, withOffline(opts(false), offlineWrapper))
	if _, err := os.Stat(expectedWrapperPath(env)); err != nil {
		t.Fatalf("wrapper missing after setup: %v", err)
	}
	// A model the user adds after setup survives off.
	addUserModel(t, path, "later")
	before, _ := g.seen()

	res := switchTo(t, env, false)

	got := decode(t, path)
	want := map[string]any{
		"providers": []any{asJSON(t, userProvider)},
		"models":    []any{asJSON(t, userModel), map[string]any{"id": "later", "provider": "mine"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("providers.json = %v", got)
	}
	if _, err := os.Stat(expectedWrapperPath(env)); !os.IsNotExist(err) {
		t.Fatalf("wrapper kept: %v", err)
	}
	wantChanged := []string{path, defaultStatePath(env), expectedWrapperPath(env)}
	if !reflect.DeepEqual(res.Changed, wantChanged) || res.BackupDir == "" {
		t.Fatalf("result = %+v", res)
	}
	if !slices.Contains(res.Warnings, msgTokenKept) || res.Message != msgRestartGitHub {
		t.Fatalf("result = %+v", res)
	}
	// The state remembers the gateway, token included, privately.
	if !strings.Contains(readText(t, defaultStatePath(env)), testToken) {
		t.Fatal("token not remembered for on")
	}
	assertPerm(t, defaultStatePath(env), 0o600)
	if after, _ := g.seen(); len(after) != len(before) {
		t.Fatal("off contacted the gateway")
	}
	if st := New().Status(context.Background(), env, opts(false)); !st.Installed || !st.Configured || st.Active {
		t.Fatalf("status after off = %+v", st)
	}

	res = switchTo(t, env, false)
	if len(res.Changed) != 0 || res.Message != msgAlreadyGitHub {
		t.Fatalf("second off = %+v", res)
	}
}

func TestOnRestoresGatewayEntriesWithoutToken(t *testing.T) {
	g := newGateway(t, threeWires())
	realDir := t.TempDir()
	fakeCopilot(t, realDir)
	env := testEnv(t, map[string]string{"PATH": realDir})
	path := defaultProvidersPath(env)
	writeFile(t, path, `{"providers": [`+userProvider+`], "models": [`+userModel+`]}`)
	setup(t, env, g, withOffline(opts(false), offlineWrapper))
	wrapper := readText(t, expectedWrapperPath(env))
	switchTo(t, env, false)
	addUserModel(t, path, "while-off")
	before, _ := g.seen()

	res := switchTo(t, env, true)

	got := decode(t, path)
	want := map[string]any{
		"providers": append([]any{asJSON(t, userProvider)}, expectedGatewayProviders(g.url, testToken)...),
		"models": append([]any{asJSON(t, userModel), map[string]any{"id": "while-off", "provider": "mine"}},
			expectedGatewayModels()...),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("providers.json = %v", got)
	}
	if readText(t, expectedWrapperPath(env)) != wrapper {
		t.Fatal("wrapper not restored as setup wrote it")
	}
	assertPerm(t, expectedWrapperPath(env), 0o755)
	if strings.Contains(readText(t, defaultStatePath(env)), testToken) {
		t.Fatal("state keeps the token while the gateway is on")
	}
	wantChanged := []string{path, defaultStatePath(env), expectedWrapperPath(env)}
	if !reflect.DeepEqual(res.Changed, wantChanged) || !strings.HasPrefix(res.Message, msgRestartOn) {
		t.Fatalf("result = %+v", res)
	}
	if after, _ := g.seen(); len(after) != len(before) {
		t.Fatal("on contacted the gateway")
	}
	if st := New().Status(context.Background(), env, opts(false)); !st.Configured || !st.Active {
		t.Fatalf("status after on = %+v", st)
	}

	res = switchTo(t, env, true)
	if len(res.Changed) != 0 || res.Message != msgAlreadyGateway {
		t.Fatalf("second on = %+v", res)
	}

	t.Run("warn mode writes no wrapper", func(t *testing.T) {
		env := testEnv(t, nil)
		setup(t, env, g, opts(false))
		switchTo(t, env, false)
		res := switchTo(t, env, true)
		if !reflect.DeepEqual(res.Changed, []string{defaultProvidersPath(env), defaultStatePath(env)}) {
			t.Fatalf("Changed = %q", res.Changed)
		}
		if _, err := os.Stat(expectedWrapperPath(env)); !os.IsNotExist(err) {
			t.Fatalf("wrapper written in warn mode: %v", err)
		}
	})

	t.Run("nothing stored", func(t *testing.T) {
		env := testEnv(t, nil)
		writeFile(t, defaultProvidersPath(env), `{"providers": [`+userProvider+`]}`)
		_, err := New().Switch(context.Background(), env, true, opts(false))
		if err == nil || err.Error() != msgNoGateway {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("dry run", func(t *testing.T) {
		env := testEnv(t, nil)
		setup(t, env, g, opts(false))
		before := readText(t, defaultProvidersPath(env))
		res, err := New().Switch(context.Background(), env, false, opts(true))
		if err != nil || len(res.Changed) != 2 || res.BackupDir != "" || res.Message != "" {
			t.Fatalf("dry-run off = %+v, %v", res, err)
		}
		if readText(t, defaultProvidersPath(env)) != before {
			t.Fatal("dry-run off changed providers.json")
		}
	})

	t.Run("broken state", func(t *testing.T) {
		env := testEnv(t, nil)
		setup(t, env, g, opts(false))
		writeFile(t, defaultStatePath(env), `{"schema": 1, "offline": "setting"}`)
		_, err := New().Switch(context.Background(), env, false, opts(false))
		if err == nil || err.Error() != msgBrokenState {
			t.Fatalf("err = %v", err)
		}
		// An update while on does not need the switch state.
		if _, err := New().Update(context.Background(), env, opts(false)); err != nil {
			t.Fatalf("update while on: %v", err)
		}
	})
}

func TestWrapperExecsRealBinaryOffline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("runs the POSIX wrapper")
	}
	g := newGateway(t, threeWires())
	realDir := t.TempDir()
	realCLI := fakeCopilot(t, realDir)
	env := testEnv(t, nil)
	bin := expectedBinDir(env)
	// The wrapper directory is already ahead on PATH: resolving the real
	// binary must skip it, also once the wrapper exists there.
	env = withEnv(env, map[string]string{"PATH": pathList(bin, realDir)})
	for range 2 {
		res := setup(t, env, g, withOffline(opts(false), offlineWrapper))
		if strings.Contains(res.Message, "export PATH") {
			t.Fatalf("PATH hint although the wrapper is ahead: %q", res.Message)
		}
	}
	wrapper := expectedWrapperPath(env)
	assertPerm(t, wrapper, 0o755)
	text := readText(t, wrapper)
	if !strings.Contains(text, realCLI) || strings.Contains(text, testToken) {
		t.Fatalf("wrapper =\n%s", text)
	}

	cmd := exec.Command(wrapper, "--model", "a b")
	cmd.Env = []string{"PATH=/usr/bin:/bin", "COPILOT_OFFLINE=false"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("wrapper failed: %v\n%s", err, out)
	}
	lines := strings.Split(string(out), "\n")
	if !slices.Contains(lines, "COPILOT_OFFLINE=true") || !slices.Contains(lines, "ARGS:--model a b") {
		t.Fatalf("real copilot saw:\n%s", out)
	}

	if st := New().Status(context.Background(), env, opts(false)); len(st.Warnings) != 0 {
		t.Fatalf("warnings with the wrapper ahead: %q", st.Warnings)
	}
	behind := withEnv(env, map[string]string{"PATH": pathList(realDir, bin)})
	st := New().Status(context.Background(), behind, opts(false))
	if len(st.Warnings) != 1 || !strings.Contains(st.Warnings[0], bin) {
		t.Fatalf("warnings with the wrapper behind = %q", st.Warnings)
	}
	res := setup(t, behind, g, withOffline(opts(false), offlineWrapper))
	if !strings.Contains(res.Message, `export PATH="`+bin+`:$PATH"`) {
		t.Fatalf("setup message lacks the PATH line: %q", res.Message)
	}

	if err := os.Remove(wrapper); err != nil {
		t.Fatal(err)
	}
	st = New().Status(context.Background(), env, opts(false))
	if len(st.Warnings) != 1 || !strings.Contains(st.Warnings[0], "copilot-cli setup") {
		t.Fatalf("warnings without the wrapper = %q", st.Warnings)
	}
}

func TestStatusWarnsOnGitHubTokenEnv(t *testing.T) {
	g := newGateway(t, threeWires())
	const value = "ghp-secret-value"
	for _, name := range []string{"GH_TOKEN", "GITHUB_TOKEN", "COPILOT_GITHUB_TOKEN"} {
		t.Run(name, func(t *testing.T) {
			env := testEnv(t, map[string]string{"COPILOT_OFFLINE": "true"})
			setup(t, env, g, opts(false))
			if st := New().Status(context.Background(), env, opts(false)); len(st.Warnings) != 0 {
				t.Fatalf("warnings without %s = %q", name, st.Warnings)
			}
			st := New().Status(context.Background(), withEnv(env, map[string]string{"COPILOT_OFFLINE": "true", name: value}), opts(false))
			if len(st.Warnings) != 1 || !strings.Contains(st.Warnings[0], name) {
				t.Fatalf("warnings = %q", st.Warnings)
			}
			if strings.Contains(st.Warnings[0], value) || strings.Contains(st.Detail, value) {
				t.Fatal("token value in status")
			}
		})
	}
}

func TestWarnModeStatusWarnsWhileOfflineUnset(t *testing.T) {
	g := newGateway(t, threeWires())
	env := testEnv(t, nil)
	res := setup(t, env, g, withOffline(opts(false), offlineWarn))
	if !strings.Contains(res.Message, offlineLine(env)) {
		t.Fatalf("setup message lacks the COPILOT_OFFLINE line: %q", res.Message)
	}
	st := New().Status(context.Background(), env, opts(false))
	if len(st.Warnings) != 1 || !strings.Contains(st.Warnings[0], "COPILOT_OFFLINE") {
		t.Fatalf("warnings = %q", st.Warnings)
	}
	set := withEnv(env, map[string]string{"COPILOT_OFFLINE": "true"})
	if st := New().Status(context.Background(), set, opts(false)); len(st.Warnings) != 0 {
		t.Fatalf("warnings with COPILOT_OFFLINE=true = %q", st.Warnings)
	}
	if res := setup(t, set, g, opts(false)); strings.Contains(res.Message, "COPILOT_OFFLINE") {
		t.Fatalf("hint although COPILOT_OFFLINE is set: %q", res.Message)
	}
	// Off: nothing to warn about while GitHub Copilot is in use, except a
	// COPILOT_OFFLINE that still keeps the CLI off GitHub.
	if res := switchTo(t, set, false); !slices.Contains(res.Warnings, msgOfflineStillSet) {
		t.Fatalf("off warnings = %q", res.Warnings)
	}
	if st := New().Status(context.Background(), env, opts(false)); len(st.Warnings) != 0 {
		t.Fatalf("warnings while off = %q", st.Warnings)
	}
}

func TestUpdateWhileOffRefreshesStoredGateway(t *testing.T) {
	g := newGateway(t, threeWires())
	env := testEnv(t, nil)
	path := defaultProvidersPath(env)
	setup(t, env, g, opts(false))
	switchTo(t, env, false)
	before := readText(t, path)
	g.setRows([]map[string]any{
		{"id": "gpt-y", "kind": "chat", "api": []string{"responses"}, "native_api": "responses"},
	})

	res, err := New().Update(context.Background(), env, opts(false))
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if !reflect.DeepEqual(res.Changed, []string{defaultStatePath(env)}) || res.Message != msgStoredUpdated {
		t.Fatalf("result = %+v", res)
	}
	assertNoToken(t, res, testToken)
	if readText(t, path) != before {
		t.Fatal("update while off changed providers.json")
	}
	_, auths := g.seen()
	if auths[len(auths)-1] != "Bearer "+testToken {
		t.Fatalf("update used %q, want the stored token", auths[len(auths)-1])
	}

	switchTo(t, env, true)
	got := decode(t, path)
	want := map[string]any{
		"providers": []any{expectedGatewayProviders(g.url, testToken)[1]},
		"models": []any{map[string]any{
			"id": "gpt-y", "provider": "op-ai-gateway-responses", "name": "gpt-y", "capabilities": supports(false),
		}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("providers.json after on = %v", got)
	}
}

func TestSetupOfflineChoice(t *testing.T) {
	g := newGateway(t, threeWires())
	ctx := context.Background()
	conn := target.Connection{Root: g.url, Token: testToken}

	choices := New().(target.SetupChooser).SetupChoices(testEnv(t, nil), opts(false))
	if len(choices) != 1 || choices[0].Flag != "offline" || len(choices[0].Options) != 2 ||
		choices[0].Options[0].Value != "wrapper" || choices[0].Options[1].Value != "warn" {
		t.Fatalf("choices = %+v", choices)
	}

	for name, o := range map[string]target.Options{
		"missing": opts(false),
		"setting": withOffline(opts(false), "setting"),
	} {
		t.Run(name, func(t *testing.T) {
			env := testEnv(t, nil)
			before, _ := g.seen()
			_, err := New().Setup(ctx, env, conn, o)
			if err == nil || !strings.Contains(err.Error(), "--offline") {
				t.Fatalf("err = %v", err)
			}
			err = New().(target.Preflighter).PreflightSetup(ctx, env, g.url, o)
			if err == nil || !strings.Contains(err.Error(), "--offline") {
				t.Fatalf("preflight err = %v", err)
			}
			if after, _ := g.seen(); len(after) != len(before) {
				t.Fatal("gateway contacted")
			}
		})
	}

	t.Run("wrapper without copilot on PATH", func(t *testing.T) {
		env := testEnv(t, map[string]string{"PATH": t.TempDir()})
		o := withOffline(opts(false), offlineWrapper)
		if err := New().(target.Preflighter).PreflightSetup(ctx, env, g.url, o); err == nil || err.Error() != msgNoRealCopilot {
			t.Fatalf("preflight err = %v", err)
		}
		if _, err := New().Setup(ctx, env, conn, o); err == nil || err.Error() != msgNoRealCopilot {
			t.Fatalf("err = %v", err)
		}
		if _, err := os.Stat(filepath.Join(env.Home, ".copilot")); !os.IsNotExist(err) {
			t.Fatalf("files written: %v", err)
		}
	})

	t.Run("foreign file at the wrapper path", func(t *testing.T) {
		realDir := t.TempDir()
		fakeCopilot(t, realDir)
		env := testEnv(t, map[string]string{"PATH": realDir})
		writeFile(t, expectedWrapperPath(env), "#!/bin/sh\necho mine\n")
		if _, err := New().Setup(ctx, env, conn, withOffline(opts(false), offlineWrapper)); err == nil || err.Error() != msgForeignWrapper {
			t.Fatalf("err = %v", err)
		}
		// warn mode and off leave the user's file alone.
		setup(t, env, g, opts(false))
		switchTo(t, env, false)
		if readText(t, expectedWrapperPath(env)) != "#!/bin/sh\necho mine\n" {
			t.Fatal("foreign file changed")
		}
	})

	t.Run("warn removes the own wrapper", func(t *testing.T) {
		realDir := t.TempDir()
		fakeCopilot(t, realDir)
		env := testEnv(t, map[string]string{"PATH": realDir})
		setup(t, env, g, withOffline(opts(false), offlineWrapper))
		res := setup(t, env, g, withOffline(opts(false), offlineWarn))
		if !slices.Contains(res.Changed, expectedWrapperPath(env)) {
			t.Fatalf("Changed = %q", res.Changed)
		}
		if _, err := os.Stat(expectedWrapperPath(env)); !os.IsNotExist(err) {
			t.Fatalf("wrapper kept: %v", err)
		}
	})

	t.Run("setup only", func(t *testing.T) {
		env := testEnv(t, nil)
		setup(t, env, g, opts(false))
		o := withOffline(opts(false), offlineWrapper)
		if _, err := New().Switch(ctx, env, false, o); err == nil || err.Error() != msgOfflineSetupOnly {
			t.Fatalf("switch err = %v", err)
		}
		if _, err := New().Update(ctx, env, o); err == nil || err.Error() != msgOfflineSetupOnly {
			t.Fatalf("update err = %v", err)
		}
	})
}

func TestWindowsFindsTheNpmCopilotCmd(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "copilot.cmd"), "@echo off\r\n")
	env := testEnv(t, map[string]string{"PATH": dir})
	env.GOOS = "windows"
	got, ok := findCopilot(env, "")
	if !ok || got != filepath.Join(dir, "copilot.cmd") {
		t.Fatalf("findCopilot = %q, %v", got, ok)
	}
	if st := New().Status(context.Background(), env, opts(false)); !st.Installed {
		t.Fatalf("status = %+v", st)
	}
	if _, ok := findCopilot(env, dir); ok {
		t.Fatal("skipped directory searched")
	}
}

func TestWindowsWrapperScript(t *testing.T) {
	got := string(wrapperScript("windows", `C:\Users\a%b\AppData\Roaming\npm\copilot.cmd`))
	for _, want := range []string{
		"@echo off\r\n", "setlocal\r\n", `set "COPILOT_OFFLINE=true"` + "\r\n",
		`call "C:\Users\a%%b\AppData\Roaming\npm\copilot.cmd" %*` + "\r\n", wrapperMarker,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("wrapper lacks %q:\n%s", want, got)
		}
	}
	posix := string(wrapperScript("darwin", `/opt/it's/copilot`))
	if !strings.Contains(posix, `exec '/opt/it'\''s/copilot' "$@"`) {
		t.Fatalf("POSIX wrapper:\n%s", posix)
	}
}

func TestOnWithForeignWrapperFileNamesSetup(t *testing.T) {
	g := newGateway(t, threeWires())
	realDir := t.TempDir()
	fakeCopilot(t, realDir)
	env := testEnv(t, map[string]string{"PATH": realDir})
	setup(t, env, g, withOffline(opts(false), offlineWrapper))
	switchTo(t, env, false)
	writeFile(t, expectedWrapperPath(env), "#!/bin/sh\necho mine\n")
	_, err := New().Switch(context.Background(), env, true, opts(false))
	if err == nil || !strings.Contains(err.Error(), "gateway-connect copilot-cli setup --offline warn") {
		t.Fatalf("err = %v", err)
	}
	if readText(t, expectedWrapperPath(env)) != "#!/bin/sh\necho mine\n" {
		t.Fatal("foreign file changed")
	}
}

func TestOnWarnsWhenTheRealCopilotIsGone(t *testing.T) {
	g := newGateway(t, threeWires())
	realDir := t.TempDir()
	realCLI := fakeCopilot(t, realDir)
	env := testEnv(t, map[string]string{"PATH": realDir})
	setup(t, env, g, withOffline(opts(false), offlineWrapper))
	switchTo(t, env, false)
	if err := os.Remove(realCLI); err != nil {
		t.Fatal(err)
	}
	res := switchTo(t, env, true)
	if !slices.Contains(res.Warnings, msgRealMissing) {
		t.Fatalf("warnings = %q", res.Warnings)
	}
	if _, err := os.Stat(expectedWrapperPath(env)); err != nil {
		t.Fatalf("wrapper not restored: %v", err)
	}
}

func TestStatusReportsABrokenSwitchState(t *testing.T) {
	g := newGateway(t, threeWires())
	env := testEnv(t, nil)
	setup(t, env, g, opts(false))
	writeFile(t, defaultStatePath(env), `{"schema": 2}`)
	st := New().Status(context.Background(), env, opts(false))
	if !st.Active || !reflect.DeepEqual(st.Warnings, []string{msgBrokenState}) {
		t.Fatalf("status = %+v", st)
	}
}
