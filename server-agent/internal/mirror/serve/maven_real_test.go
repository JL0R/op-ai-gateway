// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package serve

import (
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/maven"
	"op-ai-server-agent/internal/mirror/prefill"
	"op-ai-server-agent/internal/transfer"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"
)

// realMavenEnv opts in to TestRealMavenPrefill: it needs mvn (and a JDK)
// and access to Maven Central.
const realMavenEnv = "OP_TEST_REAL_MAVEN"

// TestRealMavenPrefill runs the real maven prefill path end to end: the
// prefill runner drives mvn's dependency:get through this service's
// internal endpoint and the maven adapter, against Maven Central. One entry
// resolves slf4j-api (its POM and its parent POMs); one coordinate that
// does not exist must fail. mvn bootstraps the dependency plugin through
// the same mirror, so the plugin's own files are reported too. Every
// reported path is in this server's store and the run's tree is removed.
//
// Opt in with OP_TEST_REAL_MAVEN=1 with mvn on PATH (JAVA_HOME as mvn
// needs it) and internet access:
//
//	OP_TEST_REAL_MAVEN=1 go test -run TestRealMavenPrefill -v ./internal/mirror/serve/
func TestRealMavenPrefill(t *testing.T) {
	if os.Getenv(realMavenEnv) != "1" {
		t.Skipf("set %s=1 to run against Maven Central", realMavenEnv)
	}
	if runtime.GOOS == "windows" {
		t.Skip("maven prefill trees refuse Windows paths")
	}
	mvn, err := exec.LookPath("mvn")
	if err != nil {
		t.Skipf("needs mvn on PATH (%v)", err)
	}
	if mvn, err = filepath.Abs(mvn); err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	e := newSvc(t, func(o *Options) {
		o.Adapters = []mirror.Adapter{maven.New()}
		o.Prefill = prefill.New(prefill.Options{Mvn: mvn, TempDir: tmp, Timeout: 10 * time.Minute})
		o.upstream = nil // the real network
	})
	src := transfer.MirrorSourceSpec{
		Name: "maven-central", Type: "maven",
		Config:        map[string]string{maven.BaseURLField: "https://repo.maven.apache.org/maven2/"},
		RedirectHosts: []string{},
	}
	e.s.Apply(docOf(&transfer.MirrorServeSection{
		Internet: true, Retention: transfer.MirrorRetention{Mode: "keep"},
		Sources: []transfer.MirrorSourceSpec{src},
		Keys:    []transfer.MirrorKeyGrant{grant(aiKey, "ai", "maven-central"), grant(storageKey, "storage", "maven-central")},
		PeerKey: peerSecret,
		Prefill: []transfer.MirrorPrefillRun{{
			RunID:   "pre-maven",
			Target:  map[string]string{},
			Sources: []transfer.MirrorRouteSource{{Name: "maven-central", Type: "maven", Primary: true, Config: src.Config}},
			Entries: []transfer.MirrorPrefillEntry{
				{Index: 0, Type: "maven", Spec: "org.slf4j:slf4j-api:2.0.13"},
				{Index: 1, Type: "maven", Spec: "org.example.op-mirror:does-not-exist:1.0"},
			},
		}},
	}))
	r := waitReportFor(t, e.s, 15*time.Minute, func(m *transfer.MirrorReport) bool {
		return len(m.Prefill) == 1 && m.Prefill[0].State != "running"
	})
	p := r.Prefill[0]
	t.Logf("result: state %s code %q entries %+v", p.State, p.Code, p.Entries)
	if p.State != "done" || len(p.Entries) != 2 {
		t.Fatalf("prefill result %+v", p)
	}
	if p.Entries[0].State != "ok" {
		t.Fatalf("slf4j-api: %+v", p.Entries[0])
	}
	if p.Entries[1].State == "ok" || p.Entries[1].Code != "mirror.prefill_resolve_failed" {
		t.Fatalf("the missing coordinate: %+v, want mirror.prefill_resolve_failed", p.Entries[1])
	}
	checkRealMavenArtifacts(t, e, p.Artifacts)
	if left, _ := filepath.Glob(filepath.Join(tmp, "op-mirror-maven-*")); len(left) != 0 {
		t.Fatalf("the run's maven tree was not removed: %v", left)
	}
}

// checkRealMavenArtifacts: the run reported, for the local holder, the
// slf4j-api jar and POM and the dependency plugin's jar, each a key of the
// store.
func checkRealMavenArtifacts(t *testing.T, e *svcEnv, arts []transfer.MirrorArtifacts) {
	t.Helper()
	if len(arts) != 1 || arts[0].Source != "maven-central" || arts[0].HolderServerID != "" {
		t.Fatalf("artifacts %+v", arts)
	}
	paths := arts[0].Paths
	t.Logf("%d paths reported", len(paths))
	for _, path := range paths {
		if _, ok := e.s.st.Lookup("maven-central", path); !ok {
			t.Errorf("reported path %s is not stored", path)
		}
	}
	for _, want := range []string{
		"org/slf4j/slf4j-api/2.0.13/slf4j-api-2.0.13.jar",
		"org/slf4j/slf4j-api/2.0.13/slf4j-api-2.0.13.pom",
		"org/apache/maven/plugins/maven-dependency-plugin/3.8.1/maven-dependency-plugin-3.8.1.jar",
	} {
		if !slices.Contains(paths, want) {
			t.Errorf("paths lack %s", want)
		}
	}
}
