// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package prefill

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/npm"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const npmTool = "/opt/node/bin/npm"

// npmFile is one file of the run's tree as npm saw it.
type npmFile struct {
	content string
	mode    os.FileMode
	err     error
}

// npmCall is one recorded npm run with the tree as it was during it.
type npmCall struct {
	name      string
	args, env []string
	tree      string
	treeMode  os.FileMode
	prefix    string
	prefMode  os.FileMode
	files     map[string]npmFile // npmrc, npmrc-global, package.json
	dir       string
}

// fakeNPM plays npm: per spec (the last argument) it writes lock[spec]
// (with BASE/ replaced by the endpoint base) as the prefix's
// package-lock.json, appends records[spec] to the endpoint's records and
// fails with err[spec].
type fakeNPM struct {
	base    string
	mu      sync.Mutex
	calls   []npmCall
	lock    map[string]string
	records map[string][]mirror.FetchRecord
	err     map[string]error
	fetched []mirror.FetchRecord
}

func readNPMFile(path string) npmFile {
	f := npmFile{}
	raw, err := os.ReadFile(path)
	f.content, f.err = string(raw), err
	if fi, err := os.Stat(path); err == nil {
		f.mode = fi.Mode()
	}
	return f
}

func (f *fakeNPM) run(_ context.Context, dir, name string, args, env []string, _ []byte) ([]byte, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := npmCall{name: name, args: slices.Clone(args), env: slices.Clone(env), files: map[string]npmFile{}, dir: dir}
	for _, kv := range env {
		if home, ok := strings.CutPrefix(kv, "HOME="); ok {
			c.tree = home
		}
	}
	if i := slices.Index(args, "--prefix"); i >= 0 && i+1 < len(args) {
		c.prefix = args[i+1]
	}
	if fi, err := os.Stat(c.tree); err == nil {
		c.treeMode = fi.Mode()
	}
	if fi, err := os.Stat(c.prefix); err == nil {
		c.prefMode = fi.Mode()
	}
	c.files["npmrc"] = readNPMFile(filepath.Join(c.tree, "npmrc"))
	c.files["npmrc-global"] = readNPMFile(filepath.Join(c.tree, "npmrc-global"))
	c.files["package.json"] = readNPMFile(filepath.Join(c.prefix, "package.json"))
	f.calls = append(f.calls, c)
	spec := args[len(args)-1]
	f.fetched = append(f.fetched, f.records[spec]...)
	if err := f.err[spec]; err != nil {
		return nil, []byte("npm error"), err
	}
	if lock, ok := f.lock[spec]; ok && c.prefix != "" {
		if err := os.WriteFile(filepath.Join(c.prefix, "package-lock.json"), []byte(strings.ReplaceAll(lock, "BASE/", f.base)), 0o644); err != nil {
			return nil, nil, err
		}
	}
	return nil, nil, nil
}

func (f *fakeNPM) fetchedRecords() []mirror.FetchRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.fetched)
}

func (f *fakeNPM) recorded() []npmCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// newNPMRunner is a Runner with f as npm. Every npm test goes through it,
// so it skips them all on Windows, where a tree path holds "\" (newTree
// refuses it).
func newNPMRunner(t *testing.T, f *fakeNPM, mod func(*Options)) *Runner {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("a Windows tree path holds \\, which newTree refuses")
	}
	o := Options{NPM: npmTool, Run: f.run, TempDir: t.TempDir()}
	if mod != nil {
		mod(&o)
	}
	return New(o)
}

func npmSources() []transfer.MirrorRouteSource {
	return []transfer.MirrorRouteSource{
		{Name: "pypi", Type: "pypi", Primary: true},
		{Name: "npm-extra", Type: "npm", Config: map[string]string{"base_url": "https://npm.example.org/"}},
		{Name: "npmjs", Type: "npm", Primary: true, Config: map[string]string{"base_url": "https://registry.npmjs.org/"}},
	}
}

func npmPrefillRun(target map[string]string, specs ...string) transfer.MirrorPrefillRun {
	if target == nil {
		target = map[string]string{}
	}
	pr := transfer.MirrorPrefillRun{RunID: "run-npm", Target: target, Sources: npmSources()}
	for i, s := range specs {
		pr.Entries = append(pr.Entries, transfer.MirrorPrefillEntry{Index: i, Type: "npm", Spec: s})
	}
	return pr
}

// runNPM runs r against e with f's records.
func runNPM(r *Runner, pr transfer.MirrorPrefillRun, e *routed, f *fakeNPM) (transfer.MirrorPrefillResult, []transfer.MirrorPrefillResult) {
	f.base = e.base()
	var progress []transfer.MirrorPrefillResult
	res := r.Run(context.Background(), pr, e.base(), f.fetchedRecords, func(p transfer.MirrorPrefillResult) { progress = append(progress, p) })
	return res, progress
}

const emptyLock = `{"name":"op-mirror-prefill","lockfileVersion":3,"packages":{"":{"name":"op-mirror-prefill"}}}`

// demoLock: demo-pkg with its dependency demo-dep, an optional esbuild
// binary for darwin/arm64 only, a bundled package and a link.
const demoLock = `{"name":"op-mirror-prefill","lockfileVersion":3,"packages":{
  "":{"name":"op-mirror-prefill","dependencies":{"demo-pkg":"^1.0.0"}},
  "node_modules/demo-pkg":{"version":"1.0.0","resolved":"BASE/npmjs/demo-pkg/-/demo-pkg-1.0.0.tgz","integrity":"sha512-AAAA","dependencies":{"demo-dep":"^2.0.0"},"optionalDependencies":{"@esbuild/darwin-arm64":"0.20.0"}},
  "node_modules/demo-pkg/node_modules/bundled":{"version":"1.0.0","resolved":"BASE/npmjs/bundled/-/bundled-1.0.0.tgz","inBundle":true},
  "node_modules/demo-dep":{"version":"2.1.0","resolved":"BASE/npmjs/demo-dep/-/demo-dep-2.1.0.tgz","integrity":"sha512-BBBB"},
  "node_modules/@esbuild/darwin-arm64":{"version":"0.20.0","resolved":"BASE/npmjs/@esbuild/darwin-arm64/-/darwin-arm64-0.20.0.tgz","optional":true,"os":["darwin"],"cpu":["arm64"]},
  "node_modules/linked":{"resolved":"../linked","link":true}
}}`

const (
	demoPkgTgz  = "npmjs/demo-pkg/-/demo-pkg-1.0.0.tgz"
	demoDepTgz  = "npmjs/demo-dep/-/demo-dep-2.1.0.tgz"
	esbuildTgz  = "npmjs/@esbuild/darwin-arm64/-/darwin-arm64-0.20.0.tgz"
	corgiRoute  = "npmjs/-/op-mirror/corgi/"
	demoHolder  = "srv-b"
	recordsHold = "srv-a"
)

// serveDemo serves demoLock's tarballs and abbreviated packuments on e.
func serveDemo(e *routed) {
	for _, p := range []string{demoPkgTgz, demoDepTgz, esbuildTgz, "npmjs/bundled/-/bundled-1.0.0.tgz"} {
		e.set(p, answer{holder: demoHolder})
	}
	for _, n := range []string{"demo-pkg", "demo-dep", "@esbuild/darwin-arm64", "bundled", "linked"} {
		e.set(corgiRoute+n, answer{holder: demoHolder, header: map[string]string{mirror.HeaderKey: npm.CorgiPrefix + n, "Content-Type": npm.AcceptCorgi}, body: `{}`})
	}
}

// demoRecords are what npm's resolve leaves in the endpoint's records: the
// full packuments of the npm source, and a record of another source.
func demoRecords() map[string][]mirror.FetchRecord {
	return map[string][]mirror.FetchRecord{"demo-pkg@^1.0.0": {
		{Source: "npmjs", Holder: recordsHold, Key: "demo-pkg"},
		{Source: "npmjs", Holder: recordsHold, Key: "demo-dep"},
		{Source: "pypi", Holder: recordsHold, Key: "simple/x/"},
	}}
}

func TestNPMEntryPrivateTree(t *testing.T) {
	e := newRouted(t)
	f := &fakeNPM{lock: map[string]string{"demo-pkg@^1.0.0": emptyLock, "other@2": emptyLock}}
	tmp := realTempDir(t)
	r := newNPMRunner(t, f, func(o *Options) { o.TempDir = tmp })
	res, _ := runNPM(r, npmPrefillRun(nil, "demo-pkg@^1.0.0", "other@2"), e, f)
	if res.State != "done" || entryOf(t, res, 0).State != "ok" || entryOf(t, res, 1).State != "ok" {
		t.Fatalf("run %+v", res)
	}
	calls := f.recorded()
	if len(calls) != 2 {
		t.Fatalf("calls %+v", calls)
	}
	tree := calls[0].tree
	if filepath.Dir(tree) != tmp || !strings.HasPrefix(filepath.Base(tree), "op-mirror-npm-") || calls[1].tree != tree {
		t.Errorf("trees %q, %q; want one op-mirror-npm-* tree below %q", tree, calls[1].tree, tmp)
	}
	for i, c := range calls {
		spec := []string{"demo-pkg@^1.0.0", "other@2"}[i]
		prefix := tree + "/e" + []string{"0", "1"}[i]
		if c.name != npmTool {
			t.Errorf("program %q", c.name)
		}
		if c.dir != tree {
			t.Errorf("working directory %q, want the tree %q", c.dir, tree)
		}
		wantArgs := []string{"install", "--package-lock-only", "--ignore-scripts", "--no-audit", "--no-fund", "--prefix", prefix, spec}
		if !slices.Equal(c.args, wantArgs) {
			t.Errorf("args %q, want %q", c.args, wantArgs)
		}
		wantEnv := []string{
			"PATH=/opt/node/bin:/usr/local/bin:/usr/bin:/bin", "HOME=" + tree, "LC_ALL=C",
			"npm_config_userconfig=" + tree + "/npmrc", "npm_config_globalconfig=" + tree + "/npmrc-global",
			"npm_config_cache=" + tree + "/cache", "npm_config_update_notifier=false",
		}
		if !slices.Equal(c.env, wantEnv) {
			t.Errorf("env %q, want %q", c.env, wantEnv)
		}
		for _, a := range c.args {
			if strings.Contains(a, "/r/") || strings.Contains(a, token) {
				t.Errorf("argument %q carries the run token", a)
			}
		}
		if !c.treeMode.IsDir() || c.treeMode.Perm() != 0o700 || !c.prefMode.IsDir() || c.prefMode.Perm() != 0o700 {
			t.Errorf("tree mode %v, prefix mode %v; want 0700 directories", c.treeMode, c.prefMode)
		}
		want := map[string]string{
			"npmrc":        "registry=" + e.base() + "npmjs/\n",
			"npmrc-global": "",
			"package.json": `{"name":"op-mirror-prefill","version":"0.0.0","private":true}`,
		}
		for name, content := range want {
			got := c.files[name]
			if got.err != nil || got.content != content || got.mode.Perm() != 0o600 {
				t.Errorf("%s = %q mode %v (%v), want %q mode 0600", name, got.content, got.mode, got.err, content)
			}
		}
		if !strings.Contains(c.files["npmrc"].content, "/r/"+token+"/") {
			t.Errorf("npmrc %q lacks the run token", c.files["npmrc"].content)
		}
	}
	if _, err := os.Stat(tree); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("tree still there: %v", err)
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Errorf("left behind %v", left)
	}
}

func TestNPMEntryFetchesLockfile(t *testing.T) {
	e := newRouted(t)
	serveDemo(e)
	f := &fakeNPM{lock: map[string]string{"demo-pkg@^1.0.0": demoLock}, records: demoRecords()}
	res, progress := runNPM(newNPMRunner(t, f, nil), npmPrefillRun(nil, "demo-pkg@^1.0.0"), e, f)
	if res.State != "done" || entryOf(t, res, 0).State != "ok" {
		t.Fatalf("run %+v", res)
	}
	want := []string{demoDepTgz, demoPkgTgz, corgiRoute + "demo-dep", corgiRoute + "demo-pkg"}
	if got := e.requests(); !slices.Equal(got, want) {
		t.Fatalf("requests %q, want %q", got, want)
	}
	if got := e.header(t, corgiRoute+"demo-dep").Get("Accept"); got != npm.AcceptCorgi {
		t.Errorf("corgi Accept %q", got)
	}
	assertArtifacts(t, res.Artifacts, []transfer.MirrorArtifacts{
		{Source: "npmjs", HolderServerID: recordsHold, Paths: []string{"demo-pkg", "demo-dep"}},
		{Source: "npmjs", HolderServerID: demoHolder, Paths: []string{
			"demo-dep/-/demo-dep-2.1.0.tgz", "demo-pkg/-/demo-pkg-1.0.0.tgz",
			npm.CorgiPrefix + "demo-dep", npm.CorgiPrefix + "demo-pkg",
		}},
	})
	// Progress after the resolve and after each of the four fetches, then
	// the entry's own report.
	if len(progress) < 5 {
		t.Errorf("progress reports %d, want one per fetch", len(progress))
	}

	// A darwin/arm64 target takes the esbuild binary too.
	e = newRouted(t)
	serveDemo(e)
	f = &fakeNPM{lock: map[string]string{"demo-pkg@^1.0.0": demoLock}, records: demoRecords()}
	res, _ = runNPM(newNPMRunner(t, f, nil), npmPrefillRun(map[string]string{"npm_os": "darwin", "npm_cpu": "arm64"}, "demo-pkg@^1.0.0"), e, f)
	want = []string{esbuildTgz, demoDepTgz, demoPkgTgz, corgiRoute + "@esbuild/darwin-arm64", corgiRoute + "demo-dep", corgiRoute + "demo-pkg"}
	if got := e.requests(); entryOf(t, res, 0).State != "ok" || !slices.Equal(got, want) {
		t.Fatalf("darwin/arm64: entry %+v, requests %q, want %q", entryOf(t, res, 0), got, want)
	}
}

// TestNPMEntryTargetRule: npm's os/cpu rule -- an empty list and ["any"]
// allow all, a list naming "!v" excludes v, a list with any plain item must
// name v; in a lockfile, null is no list and a single string a list of one.
func TestNPMEntryTargetRule(t *testing.T) {
	for _, c := range []struct {
		list []string
		v    string
		want bool
	}{
		{nil, "linux", true},
		{[]string{"linux"}, "linux", true},
		{[]string{"darwin", "win32"}, "linux", false},
		{[]string{"!win32"}, "linux", true},
		{[]string{"!linux"}, "linux", false},
		{[]string{"!win32", "darwin"}, "linux", false},
		{[]string{"linux", "!linux"}, "linux", false},
		{[]string{"any"}, "linux", true},
		{[]string{"any", "darwin"}, "linux", false},
	} {
		if got := npmAllows(c.list, c.v); got != c.want {
			t.Errorf("npmAllows(%q, %q) = %v, want %v", c.list, c.v, got, c.want)
		}
	}
	for raw, want := range map[string]stringList{
		`{"os":null}`:                nil,
		`{}`:                         nil,
		`{"os":"darwin"}`:            {"darwin"},
		`{"os":["darwin","!win32"]}`: {"darwin", "!win32"},
	} {
		var lp lockPackage
		if err := json.Unmarshal([]byte(raw), &lp); err != nil || !slices.Equal(lp.OS, want) {
			t.Errorf("%s: os %q (%v), want %q", raw, lp.OS, err, want)
		}
	}
	// A null os or cpu does not restrict the package; ["any"] neither.
	e := newRouted(t)
	serveDemo(e)
	f := &fakeNPM{lock: map[string]string{"demo-pkg@1": `{"packages":{` +
		`"node_modules/demo-pkg":{"resolved":"BASE/npmjs/demo-pkg/-/demo-pkg-1.0.0.tgz","os":null,"cpu":null},` +
		`"node_modules/demo-dep":{"resolved":"BASE/npmjs/demo-dep/-/demo-dep-2.1.0.tgz","os":["any"],"cpu":"any"}}}`}}
	res, _ := runNPM(newNPMRunner(t, f, nil), npmPrefillRun(nil, "demo-pkg@1"), e, f)
	if got := e.requestsWith("npmjs/demo-"); entryOf(t, res, 0).State != "ok" || len(got) != 2 {
		t.Errorf("entry %+v, tarball requests %q; want both tarballs", entryOf(t, res, 0), got)
	}
}

// TestNPMLockfileOverBound: a lockfile over the bound fails the entry with
// nothing fetched.
func TestNPMLockfileOverBound(t *testing.T) {
	old := maxLockfileBytes
	maxLockfileBytes = len(demoLock) - 1
	t.Cleanup(func() { maxLockfileBytes = old })
	e := newRouted(t)
	serveDemo(e)
	f := &fakeNPM{lock: map[string]string{"demo-pkg@^1.0.0": demoLock}}
	r := newNPMRunner(t, f, nil)
	logs := logBuffer(r)
	res, _ := runNPM(r, npmPrefillRun(nil, "demo-pkg@^1.0.0"), e, f)
	wantCode(t, res, 0, "mirror.prefill_resolve_failed")
	if got := e.requests(); len(got) != 0 {
		t.Errorf("requests %q, want none", got)
	}
	if !strings.Contains(logs.String(), "too large") {
		t.Errorf("log:\n%s", logs)
	}
	// Under the bound it is read.
	maxLockfileBytes = len(demoLock) + 4096 // BASE/ grows into the endpoint base
	e = newRouted(t)
	serveDemo(e)
	res, _ = runNPM(r, npmPrefillRun(nil, "demo-pkg@^1.0.0"), e, f)
	if entryOf(t, res, 0).State != "ok" {
		t.Errorf("under the bound: %+v", entryOf(t, res, 0))
	}
}

// TestRunToolDeadline: a tool call that outlives Options.Timeout is
// mirror.prefill_resolve_failed with a timed-out warning, and the tool's
// context ends.
func TestRunToolDeadline(t *testing.T) {
	ended := make(chan struct{})
	r := New(Options{Timeout: 20 * time.Millisecond, Run: func(ctx context.Context, _, _ string, _, _ []string, _ []byte) ([]byte, []byte, error) {
		<-ctx.Done()
		close(ended)
		return nil, []byte("killed at " + "http://127.0.0.1:1/r/" + token + "/npmjs/x"), ctx.Err()
	}})
	logs := logBuffer(r)
	env := &entryEnv{run: transfer.MirrorPrefillRun{RunID: "run-t"}, entry: 3}
	out, code := r.runTool(context.Background(), env, "npm", npmTool, "", []string{"install", "--prefix", "/x", "demo"}, nil)
	<-ended
	if out != nil || code != "mirror.prefill_resolve_failed" {
		t.Fatalf("runTool = %q, %q; want resolve_failed", out, code)
	}
	got := logs.String()
	for _, want := range []string{"mirror: prefill tool timed out", "tool=npm", "call=install", "entry=3", "timeout=20ms"} {
		if !strings.Contains(got, want) {
			t.Errorf("log lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, token) || strings.Contains(got, "--prefix") {
		t.Errorf("log carries the token or the argv:\n%s", got)
	}
}

// tokenSpellings writes the run token in spellings the patterns of redact
// do not know: a base without its trailing slash, URL-encoded, in upper
// case and on its own.
func tokenSpellings() string {
	return "GET http://127.0.0.1:1/r/" + token + "\n" +
		"url=http%3A%2F%2F127.0.0.1%3A1%2Fr%2F" + token + "%2Fnpmjs%2Fx\n" +
		"TOKEN " + strings.ToUpper(token) + "\n" +
		"bare:" + token + "."
}

// TestRunToolRedactsRunTokenAnySpelling: a failed tool call's error and
// output are logged with every occurrence of the run's token replaced, in
// whatever spelling or position it appears.
func TestRunToolRedactsRunTokenAnySpelling(t *testing.T) {
	r := New(Options{Timeout: time.Minute, Run: func(context.Context, string, string, []string, []string, []byte) ([]byte, []byte, error) {
		return []byte(tokenSpellings()), []byte(tokenSpellings()), errors.New("exit status 1 for " + token)
	}})
	logs := logBuffer(r)
	env := &entryEnv{run: transfer.MirrorPrefillRun{RunID: "run-t"}, entry: 0, base: endpointBase("http://127.0.0.1:1/r/" + token + "/")}
	if _, code := r.runTool(context.Background(), env, "npm", npmTool, "", []string{"install"}, nil); code != "mirror.prefill_resolve_failed" {
		t.Fatalf("code %q", code)
	}
	got := logs.String()
	if strings.Contains(strings.ToLower(got), strings.ToLower(token)) {
		t.Errorf("the run token reached the log:\n%s", got)
	}
	if !strings.Contains(got, "bare:<redacted>.") || !strings.Contains(got, "stderr=") || !strings.Contains(got, "stdout=") {
		t.Errorf("log lacks the redacted output:\n%s", got)
	}
}

func TestNPMEntryFallbackBase(t *testing.T) {
	e := newRouted(t)
	serveDemo(e)
	f := &fakeNPM{lock: map[string]string{
		"demo-pkg@1": `{"packages":{"node_modules/demo-pkg":{"resolved":"http://mirror.invalid/npmjs/demo-pkg/-/demo-pkg-1.0.0.tgz"}}}`,
		"demo-dep@2": `{"packages":{"node_modules/demo-dep":{"resolved":"BASE/npmjs/demo-dep/-/demo-dep-2.1.0.tgz"},` +
			`"node_modules/demo-x":{"resolved":"https://registry.npmjs.org/demo-x/-/demo-x-1.0.0.tgz"}}}`,
	}}
	r := newNPMRunner(t, f, nil)
	logs := logBuffer(r)
	res, _ := runNPM(r, npmPrefillRun(nil, "demo-pkg@1", "demo-dep@2"), e, f)
	if entryOf(t, res, 0).State != "ok" {
		t.Errorf("entry 0 %+v", entryOf(t, res, 0))
	}
	wantCode(t, res, 1, "mirror.prefill_resolve_failed")
	if got, want := e.requests(), []string{demoPkgTgz, corgiRoute + "demo-pkg"}; !slices.Equal(got, want) {
		t.Errorf("requests %q, want %q (nothing for entry 1)", got, want)
	}
	if out := logs.String(); strings.Contains(out, "registry.npmjs.org") || strings.Contains(out, token) {
		t.Errorf("log names the URL:\n%s", out)
	}
}

// TestNPMEntryCorgiKeyFromAnswer: an abbreviated packument answered with the
// held full form is reported under the key the answer names.
func TestNPMEntryCorgiKeyFromAnswer(t *testing.T) {
	e := newRouted(t)
	serveDemo(e)
	e.set(corgiRoute+"demo-dep", answer{holder: "srv-c", header: map[string]string{mirror.HeaderKey: "demo-dep"}, body: `{}`})
	e.set(corgiRoute+"demo-pkg", answer{holder: "srv-c", body: `{}`}) // no key header: the request path
	f := &fakeNPM{lock: map[string]string{"demo-pkg@^1.0.0": demoLock}}
	res, _ := runNPM(newNPMRunner(t, f, nil), npmPrefillRun(nil, "demo-pkg@^1.0.0"), e, f)
	assertArtifacts(t, res.Artifacts, []transfer.MirrorArtifacts{
		{Source: "npmjs", HolderServerID: demoHolder, Paths: []string{"demo-dep/-/demo-dep-2.1.0.tgz", "demo-pkg/-/demo-pkg-1.0.0.tgz"}},
		{Source: "npmjs", HolderServerID: "srv-c", Paths: []string{"demo-dep", npm.CorgiPrefix + "demo-pkg"}},
	})
}

// TestNPMEntryDedupesPerRun: a tarball or packument two entries share is
// fetched once per run; an aliased package's packument is its real name's.
func TestNPMEntryDedupesPerRun(t *testing.T) {
	e := newRouted(t)
	serveDemo(e)
	f := &fakeNPM{lock: map[string]string{
		"demo-pkg@^1.0.0": demoLock,
		"alias@2":         `{"packages":{"node_modules/alias":{"name":"demo-dep","resolved":"BASE/npmjs/demo-dep/-/demo-dep-2.1.0.tgz"}}}`,
	}}
	res, _ := runNPM(newNPMRunner(t, f, nil), npmPrefillRun(nil, "demo-pkg@^1.0.0", "alias@2"), e, f)
	if entryOf(t, res, 0).State != "ok" || entryOf(t, res, 1).State != "ok" {
		t.Fatalf("run %+v", res)
	}
	want := []string{demoDepTgz, demoPkgTgz, corgiRoute + "demo-dep", corgiRoute + "demo-pkg"}
	if got := e.requests(); !slices.Equal(got, want) {
		t.Errorf("requests %q, want %q", got, want)
	}
	// A fetch that failed fails the later entry sharing it too.
	e = newRouted(t)
	serveDemo(e)
	e.set(demoDepTgz, answer{status: http.StatusNotFound})
	f.calls = nil
	res, _ = runNPM(newNPMRunner(t, f, nil), npmPrefillRun(nil, "demo-pkg@^1.0.0", "alias@2"), e, f)
	wantCode(t, res, 0, "mirror.prefill_not_found")
	wantCode(t, res, 1, "mirror.prefill_not_found")
	if n := len(e.requestsWith(demoDepTgz)); n != 1 {
		t.Errorf("failed tarball fetched %d times, want 1", n)
	}
}

func TestNPMEntryCodes(t *testing.T) {
	for _, spec := range []string{"npm:x@1", "-x", "demo pkg", "demo-pkg@file:../x", "git+https://example.org/x.git"} {
		e := newRouted(t)
		f := &fakeNPM{}
		res, _ := runNPM(newNPMRunner(t, f, nil), npmPrefillRun(nil, spec), e, f)
		wantCode(t, res, 0, "mirror.prefill_spec_invalid")
		if len(f.recorded()) != 0 {
			t.Errorf("spec %q: npm ran", spec)
		}
	}

	e := newRouted(t)
	f := &fakeNPM{lock: map[string]string{"demo-pkg@1": emptyLock}}
	res, _ := runNPM(newNPMRunner(t, f, func(o *Options) { o.NPM = "" }), npmPrefillRun(nil, "demo-pkg@1"), e, f)
	wantCode(t, res, 0, "mirror.prefill_tool_missing")

	pr := npmPrefillRun(nil, "demo-pkg@1")
	pr.Sources = []transfer.MirrorRouteSource{{Name: "pypi", Type: "pypi"}}
	res, _ = runNPM(newNPMRunner(t, f, nil), pr, e, f)
	wantCode(t, res, 0, "mirror.prefill_no_source")
	if len(f.recorded()) != 0 {
		t.Errorf("npm ran: %+v", f.recorded())
	}

	r := newNPMRunner(t, f, nil)
	res = r.Run(context.Background(), npmPrefillRun(nil, "demo-pkg@1"), "not-a-base", f.fetchedRecords, nil)
	wantCode(t, res, 0, "mirror.prefill_resolve_failed")

	f = &fakeNPM{err: map[string]error{"demo-pkg@1": exitError(t, 1)}}
	res, _ = runNPM(newNPMRunner(t, f, nil), npmPrefillRun(nil, "demo-pkg@1"), e, f)
	wantCode(t, res, 0, "mirror.prefill_resolve_failed")

	f = &fakeNPM{err: map[string]error{"demo-pkg@1": &os.PathError{Op: "fork/exec", Path: npmTool, Err: os.ErrNotExist}}}
	res, _ = runNPM(newNPMRunner(t, f, nil), npmPrefillRun(nil, "demo-pkg@1"), e, f)
	wantCode(t, res, 0, "mirror.prefill_tool_missing")

	// npm exits 0 but leaves no usable lockfile.
	for name, lock := range map[string]*string{
		"no lockfile":                  nil,
		"not JSON":                     ptr("{"),
		"no packages":                  ptr(`{"lockfileVersion":1,"dependencies":{}}`),
		"package outside node_modules": ptr(`{"packages":{"":{},"../../x/e0/node_modules/demo-pkg":{"resolved":"BASE/npmjs/demo-pkg/-/demo-pkg-1.0.0.tgz"}}}`),
	} {
		f = &fakeNPM{lock: map[string]string{}}
		if lock != nil {
			f.lock["demo-pkg@1"] = *lock
		}
		res, _ = runNPM(newNPMRunner(t, f, nil), npmPrefillRun(nil, "demo-pkg@1"), e, f)
		if got := entryOf(t, res, 0); got.Code != "mirror.prefill_resolve_failed" {
			t.Errorf("%s: entry %+v", name, got)
		}
	}

	// A tarball failing its hash check fails the entry with that code;
	// every other fetch is still tried.
	e = newRouted(t)
	serveDemo(e)
	e.set(demoDepTgz, answer{status: http.StatusBadGateway, body: `{"code":"mirror.integrity_failed"}`})
	f = &fakeNPM{lock: map[string]string{"demo-pkg@^1.0.0": demoLock}}
	res, _ = runNPM(newNPMRunner(t, f, nil), npmPrefillRun(nil, "demo-pkg@^1.0.0"), e, f)
	wantCode(t, res, 0, "mirror.integrity_failed")
	want := []string{demoDepTgz, demoPkgTgz, corgiRoute + "demo-dep", corgiRoute + "demo-pkg"}
	if got := e.requests(); !slices.Equal(got, want) {
		t.Errorf("requests %q, want %q", got, want)
	}
}

func ptr(s string) *string { return &s }

// TestNewTreeRefusesUnquotablePaths: a tree path that a configuration file
// cannot hold verbatim is refused and nothing is left behind.
func TestNewTreeRefusesUnquotablePaths(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("these characters are not valid in Windows file names")
	}
	for _, c := range []string{`"`, `\`, "\r", "\n", "<", ">", "&"} {
		parent := filepath.Join(t.TempDir(), "a"+c+"b")
		if err := os.Mkdir(parent, 0o700); err != nil {
			t.Fatal(err)
		}
		if tree, err := newTree(parent, "op-mirror-x-"); err == nil {
			t.Errorf("parent with %q: tree %q, want refused", c, tree)
		}
		if left, _ := os.ReadDir(parent); len(left) != 0 {
			t.Errorf("parent with %q: left behind %v", c, left)
		}
	}
	// Below a symbolic link the tree is returned as its real path.
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	tree, err := newTree(link, "op-mirror-x-")
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := filepath.EvalSymlinks(real); filepath.Dir(tree) != want {
		t.Errorf("tree %q, want it below the real path %q", tree, want)
	}
	if fi, err := os.Stat(tree); err != nil || fi.Mode().Perm() != 0o700 || !strings.HasPrefix(filepath.Base(tree), "op-mirror-x-") {
		t.Errorf("tree %q: %v %v", tree, fi, err)
	}
	p := filepath.Join(tree, "f")
	if err := writePrivate(p, "x"); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("writePrivate mode %v %v", fi, err)
	}
}

// realTempDir is a test temp dir as its real path, which is how newTree
// returns the trees below it (on macOS the temp dir is below a symlink).
func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}
