// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package prefill

import (
	"context"
	"errors"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
)

const mvnTool = "/opt/maven/bin/mvn"

// mavenCall is one recorded mvn run with the tree as it was during it.
type mavenCall struct {
	name, dir string
	args, env []string
	tree      string
	treeMode  os.FileMode
	settings  npmFile
	repoFresh bool // the local repository did not exist yet
}

// fakeMvn plays mvn: per coordinate (the -Dartifact= argument) it appends
// records[spec] to the endpoint's records and fails with err[spec], printing
// its error on stdout as mvn does (naming the endpoint, run token
// included). Like mvn's launcher it reads .mvn/maven.config from
// MAVEN_BASEDIR, else from the nearest working directory (or parent) that
// has a .mvn directory, and a pom.xml in its working directory: either
// makes it resolve nothing (a "-v" there would only print the version).
type fakeMvn struct {
	base    string // the endpoint base mvn's error names
	mu      sync.Mutex
	calls   []mavenCall
	records map[string][]mirror.FetchRecord
	err     map[string]error
	fetched []mirror.FetchRecord
}

func (f *fakeMvn) run(_ context.Context, dir, name string, args, env []string, _ []byte) ([]byte, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := mavenCall{name: name, dir: dir, args: slices.Clone(args), env: slices.Clone(env)}
	for _, kv := range env {
		if home, ok := strings.CutPrefix(kv, "HOME="); ok {
			c.tree = home
		}
	}
	if fi, err := os.Stat(c.tree); err == nil {
		c.treeMode = fi.Mode()
	}
	c.settings = readNPMFile(filepath.Join(c.tree, "settings.xml"))
	_, err := os.Stat(filepath.Join(c.tree, "repo"))
	c.repoFresh = errors.Is(err, os.ErrNotExist)
	f.calls = append(f.calls, c)
	spec := ""
	for _, a := range args {
		if s, ok := strings.CutPrefix(a, "-Dartifact="); ok {
			spec = s
		}
	}
	if ambientMavenConfig(dir, env) {
		return []byte("Apache Maven 3.9.10\n"), nil, nil
	}
	// mvn creates its local repository on its first download.
	_ = os.MkdirAll(filepath.Join(c.tree, "repo"), 0o700)
	f.fetched = append(f.fetched, f.records[spec]...)
	if err := f.err[spec]; err != nil {
		return []byte("[ERROR] Could not transfer artifact from/to op-ai-mirror (" + f.base + "maven-central/): status code: 502\n"), nil, err
	}
	return nil, nil, nil
}

// ambientMavenConfig reports whether mvn's launcher, run in dir ("" = this
// process's working directory) with env, would read a .mvn/maven.config,
// or Maven a pom.xml in its working directory.
func ambientMavenConfig(dir string, env []string) bool {
	if dir == "" {
		dir, _ = os.Getwd()
	}
	if _, err := os.Stat(filepath.Join(dir, "pom.xml")); err == nil {
		return true
	}
	base := ""
	for _, kv := range env {
		if b, ok := strings.CutPrefix(kv, "MAVEN_BASEDIR="); ok {
			base = b
		}
	}
	for d := dir; base == ""; d = filepath.Dir(d) {
		if fi, err := os.Stat(filepath.Join(d, ".mvn")); err == nil && fi.IsDir() {
			base = d
		}
		if filepath.Dir(d) == d {
			break
		}
	}
	_, err := os.Stat(filepath.Join(base, ".mvn", "maven.config"))
	return base != "" && err == nil
}

func (f *fakeMvn) fetchedRecords() []mirror.FetchRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.fetched)
}

func (f *fakeMvn) recorded() []mavenCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// newMavenRunner is a Runner with f as mvn. Every maven test goes through
// it, so it skips them all on Windows, where a tree path holds "\" (newTree
// refuses it).
func newMavenRunner(t *testing.T, f *fakeMvn, mod func(*Options)) *Runner {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("a Windows tree path holds \\, which newTree refuses")
	}
	o := Options{Mvn: mvnTool, Run: f.run, TempDir: t.TempDir(), Getenv: func(string) string { return "" }}
	if mod != nil {
		mod(&o)
	}
	return New(o)
}

// mavenTestSources: the primary maven source maven-central, a second maven
// source and a pypi source.
func mavenTestSources() []transfer.MirrorRouteSource {
	return []transfer.MirrorRouteSource{
		{Name: "pypi", Type: "pypi", Primary: true},
		{Name: "other", Type: "maven", Config: map[string]string{"base_url": "https://maven.example.org/m2/"}},
		{Name: "maven-central", Type: "maven", Primary: true, Config: map[string]string{"base_url": "https://repo.maven.apache.org/maven2/"}},
	}
}

func mavenPrefillRun(specs ...string) transfer.MirrorPrefillRun {
	pr := transfer.MirrorPrefillRun{RunID: "run-maven", Target: map[string]string{}, Sources: mavenTestSources()}
	for i, s := range specs {
		pr.Entries = append(pr.Entries, transfer.MirrorPrefillEntry{Index: i, Type: "maven", Spec: s})
	}
	return pr
}

// runMaven runs r against base with f's records.
func runMaven(r *Runner, pr transfer.MirrorPrefillRun, base string, f *fakeMvn) (transfer.MirrorPrefillResult, []transfer.MirrorPrefillResult) {
	f.base = base
	var progress []transfer.MirrorPrefillResult
	res := r.Run(context.Background(), pr, base, f.fetchedRecords, func(p transfer.MirrorPrefillResult) { progress = append(progress, p) })
	return res, progress
}

const (
	slf4jSpec = "org.slf4j:slf4j-api:2.0.13"
	guavaSpec = "com.google.guava:guava:33.2.1-jre:jar"
)

func TestMavenEntryPrivateTree(t *testing.T) {
	for name, c := range map[string]struct {
		javaHome string
		extra    []string
	}{
		"absolute JAVA_HOME": {javaHome: "/opt/jdk-21", extra: []string{"JAVA_HOME=/opt/jdk-21"}},
		"relative JAVA_HOME": {javaHome: "relative/jdk"},
		"no JAVA_HOME":       {},
	} {
		t.Run(name, func(t *testing.T) {
			e := newRouted(t)
			f := &fakeMvn{}
			tmp := realTempDir(t)
			var asked []string
			r := newMavenRunner(t, f, func(o *Options) {
				o.TempDir = tmp
				o.Getenv = func(k string) string {
					asked = append(asked, k)
					if k == "JAVA_HOME" {
						return c.javaHome
					}
					return ""
				}
			})
			res, _ := runMaven(r, mavenPrefillRun(slf4jSpec, guavaSpec), e.base(), f)
			if res.State != "done" || entryOf(t, res, 0).State != "ok" || entryOf(t, res, 1).State != "ok" {
				t.Fatalf("run %+v", res)
			}
			if slices.ContainsFunc(asked, func(k string) bool { return k != "JAVA_HOME" }) {
				t.Errorf("read the agent's environment %q, want JAVA_HOME only", asked)
			}
			calls := f.recorded()
			if len(calls) != 2 {
				t.Fatalf("calls %+v", calls)
			}
			tree := calls[0].tree
			if filepath.Dir(tree) != tmp || !strings.HasPrefix(filepath.Base(tree), "op-mirror-maven-") || calls[1].tree != tree {
				t.Errorf("trees %q, %q; want one op-mirror-maven-* tree below %q", tree, calls[1].tree, tmp)
			}
			settings := tree + "/settings.xml"
			wantSettings := "<settings>\n" +
				"  <localRepository>" + tree + "/repo</localRepository>\n" +
				"  <interactiveMode>false</interactiveMode>\n" +
				"  <mirrors><mirror><id>op-ai-mirror</id><mirrorOf>*</mirrorOf><url>" + e.base() + "maven-central/</url></mirror></mirrors>\n" +
				"</settings>\n"
			wantEnv := append([]string{
				"PATH=/opt/maven/bin:/usr/local/bin:/usr/bin:/bin", "HOME=" + tree, "LC_ALL=C",
				"MAVEN_SKIP_RC=true", "MAVEN_BASEDIR=" + tree, "MAVEN_OPTS=-Duser.home=" + tree, "MAVEN_ARGS=",
			}, c.extra...)
			for i, call := range calls {
				spec := []string{slf4jSpec, guavaSpec}[i]
				if call.name != mvnTool || call.dir != tree {
					t.Errorf("program %q in %q, want %q in the tree %q", call.name, call.dir, mvnTool, tree)
				}
				wantArgs := []string{
					"-B", "-q", "-s", settings, "-gs", settings,
					"org.apache.maven.plugins:maven-dependency-plugin:3.8.1:get",
					"-Dartifact=" + spec, "-Dtransitive=true",
				}
				if !slices.Equal(call.args, wantArgs) {
					t.Errorf("args %q, want %q", call.args, wantArgs)
				}
				if !slices.Equal(call.env, wantEnv) {
					t.Errorf("env %q, want %q", call.env, wantEnv)
				}
				for _, a := range call.args {
					if strings.Contains(a, "/r/") || strings.Contains(a, token) {
						t.Errorf("argument %q carries the run token", a)
					}
				}
				for _, kv := range call.env {
					if strings.Contains(kv, token) {
						t.Errorf("environment %q carries the run token", kv)
					}
				}
				if !call.treeMode.IsDir() || call.treeMode.Perm() != 0o700 {
					t.Errorf("tree mode %v, want a 0700 directory", call.treeMode)
				}
				if s := call.settings; s.err != nil || s.content != wantSettings || s.mode.Perm() != 0o600 {
					t.Errorf("settings.xml = %q mode %v (%v), want %q mode 0600", s.content, s.mode, s.err, wantSettings)
				}
			}
			if !calls[0].repoFresh || calls[1].repoFresh {
				t.Errorf("local repository fresh %v, %v; want fresh for the run's first call only", calls[0].repoFresh, calls[1].repoFresh)
			}
			if _, err := os.Stat(tree); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("tree still there: %v", err)
			}
			if left, _ := os.ReadDir(tmp); len(left) != 0 {
				t.Errorf("left behind %v", left)
			}
		})
	}
}

// TestMavenSettingsEscaped: every value of settings.xml is XML-escaped.
// newTree already refuses a tree path holding &, < or > (unquotable) and
// the base and source name cannot hold them; the escaping is defence in
// depth behind those rules, not dead code.
func TestMavenSettingsEscaped(t *testing.T) {
	got := mavenSettings("/t/a&b", "http://127.0.0.1:1/r/x<y>/", "src")
	for _, want := range []string{
		"<localRepository>/t/a&amp;b/repo</localRepository>",
		"<url>http://127.0.0.1:1/r/x&lt;y&gt;/src/</url>",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("settings %q lack %q", got, want)
		}
	}
}

func TestMavenEntryReportsRecords(t *testing.T) {
	e := newRouted(t)
	f := &fakeMvn{records: map[string][]mirror.FetchRecord{
		slf4jSpec: {
			{Source: "maven-central", Holder: recordsHold, Key: "org/apache/maven/plugins/maven-dependency-plugin/3.8.1/maven-dependency-plugin-3.8.1.jar"},
			{Source: "maven-central", Holder: recordsHold, Key: "org/slf4j/slf4j-api/2.0.13/slf4j-api-2.0.13.pom"},
			{Source: "pypi", Holder: recordsHold, Key: "simple/x/"},
			{Source: "other", Holder: recordsHold, Key: "org/x/x/1/x-1.jar"},
			{Source: "maven-central", Holder: "", Key: "org/slf4j/slf4j-api/2.0.13/slf4j-api-2.0.13.jar"},
		},
		guavaSpec: {
			{Source: "maven-central", Holder: "srv-b", Key: "com/google/guava/guava/33.2.1-jre/guava-33.2.1-jre.jar"},
			{Source: "maven-central", Holder: "srv-b", Key: "com/google/guava/guava/maven-metadata.xml"},
		},
	}}
	tmp := realTempDir(t)
	res, progress := runMaven(newMavenRunner(t, f, func(o *Options) { o.TempDir = tmp }), mavenPrefillRun(slf4jSpec, guavaSpec), e.base(), f)
	if res.State != "done" || entryOf(t, res, 0).State != "ok" || entryOf(t, res, 1).State != "ok" {
		t.Fatalf("run %+v", res)
	}
	assertArtifacts(t, res.Artifacts, []transfer.MirrorArtifacts{
		{Source: "maven-central", HolderServerID: recordsHold, Paths: []string{
			"org/apache/maven/plugins/maven-dependency-plugin/3.8.1/maven-dependency-plugin-3.8.1.jar",
			"org/slf4j/slf4j-api/2.0.13/slf4j-api-2.0.13.pom",
		}},
		{Source: "maven-central", Paths: []string{"org/slf4j/slf4j-api/2.0.13/slf4j-api-2.0.13.jar"}},
		{Source: "maven-central", HolderServerID: "srv-b", Paths: []string{
			"com/google/guava/guava/33.2.1-jre/guava-33.2.1-jre.jar",
			"com/google/guava/guava/maven-metadata.xml",
		}},
	})
	calls := f.recorded()
	if len(calls) != 2 || calls[0].tree != calls[1].tree {
		t.Errorf("calls %+v, want two in one tree", calls)
	}
	// Progress after each mvn call, then each entry's own report.
	if len(progress) != 4 {
		t.Errorf("progress reports %d, want 4", len(progress))
	}
	if len(e.requests()) != 0 {
		t.Errorf("the agent fetched %q itself, want nothing", e.requests())
	}
}

func TestMavenEntryCodes(t *testing.T) {
	e := newRouted(t)
	for _, spec := range []string{"a:b:1.0-SNAPSHOT", "a:b:1.0-snapshot", "-Dx=y:b:1", "a:b", "a:b:1:jar:c:d", "a:b:1 ", ""} {
		f := &fakeMvn{}
		res, _ := runMaven(newMavenRunner(t, f, nil), mavenPrefillRun(spec), e.base(), f)
		wantCode(t, res, 0, "mirror.prefill_spec_invalid")
		if len(f.recorded()) != 0 {
			t.Errorf("spec %q: mvn ran", spec)
		}
	}

	f := &fakeMvn{}
	res, _ := runMaven(newMavenRunner(t, f, func(o *Options) { o.Mvn = "" }), mavenPrefillRun(slf4jSpec), e.base(), f)
	wantCode(t, res, 0, "mirror.prefill_tool_missing")

	pr := mavenPrefillRun(slf4jSpec)
	pr.Sources = []transfer.MirrorRouteSource{{Name: "pypi", Type: "pypi", Primary: true}}
	res, _ = runMaven(newMavenRunner(t, f, nil), pr, e.base(), f)
	wantCode(t, res, 0, "mirror.prefill_no_source")

	pr = mavenPrefillRun(slf4jSpec)
	pr.Sources = []transfer.MirrorRouteSource{{Name: "Maven", Type: "maven", Primary: true}}
	res, _ = runMaven(newMavenRunner(t, f, nil), pr, e.base(), f)
	wantCode(t, res, 0, "mirror.prefill_resolve_failed")

	res, _ = runMaven(newMavenRunner(t, f, nil), mavenPrefillRun(slf4jSpec), "not-a-base", f)
	wantCode(t, res, 0, "mirror.prefill_resolve_failed")
	if len(f.recorded()) != 0 {
		t.Errorf("mvn ran: %+v", f.recorded())
	}

	// A failing call fails its entry; the next entry still runs, and the
	// failed call's records are reported.
	f = &fakeMvn{
		err:     map[string]error{slf4jSpec: exitError(t, 1)},
		records: map[string][]mirror.FetchRecord{slf4jSpec: {{Source: "maven-central", Key: "org/slf4j/slf4j-api/2.0.13/slf4j-api-2.0.13.pom"}}},
	}
	r := newMavenRunner(t, f, nil)
	logs := logBuffer(r)
	res, _ = runMaven(r, mavenPrefillRun(slf4jSpec, guavaSpec), e.base(), f)
	wantCode(t, res, 0, "mirror.prefill_resolve_failed")
	if got := entryOf(t, res, 1); got.State != "ok" || len(f.recorded()) != 2 {
		t.Errorf("entry %+v after a failed one, %d calls", got, len(f.recorded()))
	}
	assertArtifacts(t, res.Artifacts, []transfer.MirrorArtifacts{{Source: "maven-central", Paths: []string{"org/slf4j/slf4j-api/2.0.13/slf4j-api-2.0.13.pom"}}})
	got := logs.String()
	if !strings.Contains(got, "call=org.apache.maven.plugins:maven-dependency-plugin:3.8.1:get") || strings.Contains(got, token) || strings.Contains(got, "settings.xml") {
		t.Errorf("log:\n%s", got)
	}
	// mvn's error is on stdout: it is logged, its run token redacted.
	if !strings.Contains(got, "stdout=") || !strings.Contains(got, "from/to op-ai-mirror") || !strings.Contains(got, "/r/<redacted>/maven-central/") {
		t.Errorf("log lacks mvn's redacted stdout:\n%s", got)
	}

	// mvn's launcher expands MAVEN_OPTS unquoted: a tree path holding a
	// blank or a glob character is refused, and the tree removed.
	for _, name := range []string{"with blank", "glob*", "glob[x]", "glob?"} {
		tmp := filepath.Join(t.TempDir(), name)
		if err := os.Mkdir(tmp, 0o700); err != nil {
			t.Fatal(err)
		}
		f = &fakeMvn{}
		res, _ = runMaven(newMavenRunner(t, f, func(o *Options) { o.TempDir = tmp }), mavenPrefillRun(slf4jSpec), e.base(), f)
		wantCode(t, res, 0, "mirror.prefill_resolve_failed")
		if left, _ := os.ReadDir(tmp); len(f.recorded()) != 0 || len(left) != 0 {
			t.Errorf("%q: mvn ran (%d) or the tree is left (%v)", name, len(f.recorded()), left)
		}
	}

	f = &fakeMvn{err: map[string]error{slf4jSpec: &os.PathError{Op: "fork/exec", Path: mvnTool, Err: os.ErrNotExist}}}
	res, _ = runMaven(newMavenRunner(t, f, nil), mavenPrefillRun(slf4jSpec), e.base(), f)
	wantCode(t, res, 0, "mirror.prefill_tool_missing")
}

// TestMavenEntryIgnoresAmbientConfig: a .mvn directory (maven.config) in a
// parent of the agent's working directory or of the tree, and a pom.xml in
// the agent's working directory, are not read: mvn runs in the tree with
// MAVEN_BASEDIR set to it.
func TestMavenEntryIgnoresAmbientConfig(t *testing.T) {
	root := realTempDir(t)
	work, tmp := filepath.Join(root, "work"), filepath.Join(root, "tmp")
	for _, d := range []string{filepath.Join(root, ".mvn"), work, tmp} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for path, content := range map[string]string{
		filepath.Join(root, ".mvn", "maven.config"): "-v\n",
		filepath.Join(work, "pom.xml"):              "<project>",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(work)
	if !ambientMavenConfig("", nil) || !ambientMavenConfig(tmp, nil) {
		t.Fatal("the fake mvn does not read the ambient configuration it is meant to model")
	}
	e := newRouted(t)
	f := &fakeMvn{records: map[string][]mirror.FetchRecord{slf4jSpec: {{Source: "maven-central", Key: "org/slf4j/slf4j-api/2.0.13/slf4j-api-2.0.13.pom"}}}}
	res, _ := runMaven(newMavenRunner(t, f, func(o *Options) { o.TempDir = tmp }), mavenPrefillRun(slf4jSpec), e.base(), f)
	if entryOf(t, res, 0).State != "ok" {
		t.Fatalf("run %+v", res)
	}
	assertArtifacts(t, res.Artifacts, []transfer.MirrorArtifacts{{Source: "maven-central", Paths: []string{"org/slf4j/slf4j-api/2.0.13/slf4j-api-2.0.13.pom"}}})
	if calls := f.recorded(); len(calls) != 1 || calls[0].dir == "" || filepath.Dir(calls[0].dir) != tmp {
		t.Errorf("calls %+v, want one in a tree below %q", calls, tmp)
	}
}

func TestToolCall(t *testing.T) {
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"-q", "install", "--download-only", "-y", "curl"}, "install"},
		{[]string{"-B", "-q", "-s", "/t/settings.xml", "-gs", "/t/settings.xml", mavenDependencyPlugin, "-Dartifact=a:b:1"}, mavenDependencyPlugin},
		{[]string{"/abs/only", "-x"}, ""},
		{nil, ""},
	} {
		if got := toolCall(c.args); got != c.want {
			t.Errorf("toolCall(%q) = %q, want %q", c.args, got, c.want)
		}
	}
}
