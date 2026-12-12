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
	name      string
	args, env []string
	tree      string
	treeMode  os.FileMode
	settings  npmFile
	repoFresh bool // the local repository did not exist yet
}

// fakeMvn plays mvn: per coordinate (the -Dartifact= argument) it appends
// records[spec] to the endpoint's records and fails with err[spec].
type fakeMvn struct {
	mu      sync.Mutex
	calls   []mavenCall
	records map[string][]mirror.FetchRecord
	err     map[string]error
	fetched []mirror.FetchRecord
}

func (f *fakeMvn) run(_ context.Context, name string, args, env []string, _ []byte) ([]byte, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := mavenCall{name: name, args: slices.Clone(args), env: slices.Clone(env)}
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
	// mvn creates its local repository on its first download.
	_ = os.MkdirAll(filepath.Join(c.tree, "repo"), 0o700)
	f.fetched = append(f.fetched, f.records[spec]...)
	if err := f.err[spec]; err != nil {
		return nil, []byte("[ERROR] Failed to execute goal"), err
	}
	return nil, nil, nil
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
				"MAVEN_SKIP_RC=true", "MAVEN_OPTS=", "MAVEN_ARGS=",
			}, c.extra...)
			for i, call := range calls {
				spec := []string{slf4jSpec, guavaSpec}[i]
				if call.name != mvnTool {
					t.Errorf("program %q", call.name)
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
	if got := logs.String(); !strings.Contains(got, "call=org.apache.maven.plugins:maven-dependency-plugin:3.8.1:get") || strings.Contains(got, token) || strings.Contains(got, "settings.xml") {
		t.Errorf("log:\n%s", got)
	}

	f = &fakeMvn{err: map[string]error{slf4jSpec: &os.PathError{Op: "fork/exec", Path: mvnTool, Err: os.ErrNotExist}}}
	res, _ = runMaven(newMavenRunner(t, f, nil), mavenPrefillRun(slf4jSpec), e.base(), f)
	wantCode(t, res, 0, "mirror.prefill_tool_missing")
}
