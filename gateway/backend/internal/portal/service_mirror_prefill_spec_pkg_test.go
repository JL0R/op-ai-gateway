// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"errors"
	"maps"
	"strconv"
	"strings"
	"testing"
)

// mirrorCondaTypeDTO is the conda descriptor as the agent's adapter reports
// it (server-agent/internal/mirror/conda, adapter.Type): python_version is
// pypi's pattern byte for byte, but optional.
func mirrorCondaTypeDTO() MirrorTypeDTO {
	return MirrorTypeDTO{
		Type: "conda", AdapterVersion: 1, Tool: "micromamba",
		ConfigFields: []MirrorFieldDTO{
			{Name: "base_url", Kind: "url", Required: true},
			{Name: "channel", Kind: "pattern", Required: true, Pattern: "[a-z0-9][a-z0-9._-]{0,62}"},
		},
		TargetFields: []MirrorFieldDTO{
			{Name: "conda_subdir", Kind: "enum", Enum: []string{"linux-64", "linux-aarch64", "linux-ppc64le"}, Default: "linux-64"},
			{Name: "python_version", Kind: "pattern", Pattern: `^3\.[0-9]{1,2}$`},
			{Name: "conda_cuda", Kind: "pattern", Pattern: `[0-9]{1,2}(\.[0-9]{1,2})?`},
			{Name: "conda_glibc", Kind: "pattern", Pattern: `2\.[0-9]{1,2}`},
		},
		Presets: []MirrorPresetDTO{{
			Name: "conda-forge", Config: map[string]string{"base_url": "https://conda.anaconda.org/conda-forge/", "channel": "conda-forge"}, RedirectHosts: []string{},
		}},
	}
}

// mirrorNPMTypeDTO is the npm descriptor as the agent's adapter reports it
// (server-agent/internal/mirror/npm, adapter.Type).
func mirrorNPMTypeDTO() MirrorTypeDTO {
	return MirrorTypeDTO{
		Type: "npm", AdapterVersion: 1, Tool: "npm", Primary: true,
		ConfigFields: []MirrorFieldDTO{{Name: "base_url", Kind: "url", Required: true}},
		TargetFields: []MirrorFieldDTO{
			{Name: "npm_os", Kind: "enum", Enum: []string{"linux", "darwin", "win32"}, Default: "linux"},
			{Name: "npm_cpu", Kind: "enum", Enum: []string{"x64", "arm64"}, Default: "x64"},
		},
		Presets: []MirrorPresetDTO{{Name: "npmjs", Config: map[string]string{"base_url": "https://registry.npmjs.org/"}, RedirectHosts: []string{}}},
	}
}

// mirrorMavenTypeDTO is the maven descriptor as the agent's adapter reports
// it (server-agent/internal/mirror/maven, adapter.Type).
func mirrorMavenTypeDTO() MirrorTypeDTO {
	return MirrorTypeDTO{
		Type: "maven", AdapterVersion: 1, Tool: "mvn", Primary: true,
		ConfigFields: []MirrorFieldDTO{{Name: "base_url", Kind: "url", Required: true}},
		TargetFields: []MirrorFieldDTO{},
		Presets: []MirrorPresetDTO{{
			Name: "maven-central", Config: map[string]string{"base_url": "https://repo.maven.apache.org/maven2/"}, RedirectHosts: []string{},
		}},
	}
}

// reportPkg makes the fixture's storage server report the pypi, conda, npm
// and maven descriptors.
func (m *mirrorFixture) reportPkg(t *testing.T) {
	t.Helper()
	m.reportServe(t, m.st.ID, mirrorPypiType(1), mirrorCondaTypeDTO(), mirrorNPMTypeDTO(), mirrorMavenTypeDTO())
}

func condaForgeConfig(channel string) map[string]string {
	return map[string]string{"base_url": "https://conda.anaconda.org/" + channel + "/", "channel": channel}
}

// checkPkgSpecs runs a spec checker over the accepted and refused examples:
// an accepted spec is its own canonical form, a refused one carries reason.
func checkPkgSpecs(t *testing.T, check func(string) (string, string), reason string, accepted, refused []string) {
	t.Helper()
	for _, spec := range accepted {
		if canonical, got := check(spec); got != "" || canonical != spec {
			t.Errorf("%q: canonical %q, reason %q", spec, canonical, got)
		}
	}
	for _, spec := range refused {
		if canonical, got := check(spec); got != reason || canonical != "" {
			t.Errorf("%q: canonical %q, reason %q; want refused with %q", spec, canonical, got, reason)
		}
	}
}

// TestCondaPrefillSpec pins the conda spec rule to the agent's conda.ValidSpec
// with the agent test's own examples (conda_test.go, TestCondaDescriptor).
func TestCondaPrefillSpec(t *testing.T) {
	checkPkgSpecs(t, checkCondaPrefillSpec, "not a conda package spec",
		[]string{"numpy", "numpy>=1.26", "numpy 1.26.*", "pytorch 2.5.* *cuda*", "python=3.12", "libgcc-ng >=12,<14", "_openmp_mutex"},
		[]string{
			"conda-forge::numpy", "-c", "numpy[build=x]", "./local", "https://x/y.conda", "", "Numpy", "numpy ", "numpy 1.0 py_0 extra",
			"numpy:1", strings.Repeat("a", 257),
		})
	// 256 bytes is in bounds (a 128-byte name, a space and a 127-byte
	// version part).
	if _, reason := checkCondaPrefillSpec(strings.Repeat("a", 128) + " " + strings.Repeat("1", 127)); reason != "" {
		t.Fatalf("a 256-byte spec refused: %s", reason)
	}
}

// TestNPMPrefillSpec pins the npm spec rule to the agent's npm.ValidSpec with
// the agent test's own examples (npm_test.go, TestNPMDescriptor).
func TestNPMPrefillSpec(t *testing.T) {
	checkPkgSpecs(t, checkNPMPrefillSpec, "not an npm package spec",
		[]string{"lodash", "lodash@^4.17.0", "@types/node@>=20 <23", "JSONStream@1.3.5", "@demo/scoped", "a.b~c-d"},
		[]string{
			"-g", ".hidden", "npm:lodash@1", "user/repo", "git+https://x", "file:../x", "a@b:c", "", "lodash@", "_x", "@/x", "@a/",
			"lodash@1/2", strings.Repeat("a", 215), "a@" + strings.Repeat("1", 129),
		})
	// The name bound is 214 bytes, the range bound 128, the spec bound 256;
	// a scoped name may hold no second "/" and a bare "@scope" is no name.
	if _, reason := checkNPMPrefillSpec(strings.Repeat("a", 214)); reason != "" {
		t.Fatalf("a 214-byte name refused: %s", reason)
	}
	if _, reason := checkNPMPrefillSpec("a@" + strings.Repeat("1", 128)); reason != "" {
		t.Fatalf("a 128-byte range refused: %s", reason)
	}
	for _, spec := range []string{"@a/b/c", "@scope", "@.demo/x", "-lodash@1", strings.Repeat("a", 200) + "@" + strings.Repeat("1", 56)} {
		if canonical, reason := checkNPMPrefillSpec(spec); reason == "" {
			t.Errorf("%q accepted as %q", spec, canonical)
		}
	}
}

// TestMavenPrefillSpec pins the maven coordinate rule to the agent's
// maven.ValidCoordinate with the agent test's own examples (maven_test.go,
// TestMavenDescriptor): the snapshot rule is case-insensitive and applies
// to the version only.
func TestMavenPrefillSpec(t *testing.T) {
	checkPkgSpecs(t, checkMavenPrefillSpec, "not a Maven coordinate",
		[]string{"org.slf4j:slf4j-api:2.0.16", "com.example:app:1.0:jar:tests", "a:b:1.0+build", "a_b:c-d:1:pom", "a:b:1.0-snapshot-x"},
		[]string{
			"a:b", "a:b:1.0-SNAPSHOT", "a:b:[1.0,2.0)", "-Dx:y:1", "a:b:1:c:d:e", "", "a::1", "a:b:1:JAR", "a:b+c:1",
			"a:b:1:jar:x+y", "a b:c:1", "a:b:1.0-snapshot", "a:b:1.0SNAPSHOT", "a:b:1.0-Snapshot", strings.Repeat("a", 251) + ":b:1.0", "a:b:1:", "a:b:1:jar:",
		})
	// A group or artifact ending in "snapshot" is no snapshot.
	for _, spec := range []string{"x.snapshot:my-snapshot:1.0", "a:b:1.0:jar:SNAPSHOT"} {
		if _, reason := checkMavenPrefillSpec(spec); reason != "" {
			t.Errorf("%q refused: %s", spec, reason)
		}
	}
}

// TestPkgPrefillEntries: conda, npm and maven entries go through their
// checkers when a profile is saved (stored canonical: the trimmed spec) and
// need no coverage.
func TestPkgPrefillEntries(t *testing.T) {
	m := newMirrorFixture(t)
	m.reportPkg(t)
	conda := m.typedSource(t, "conda-forge", "conda", condaForgeConfig("conda-forge"))
	npm := m.typedSource(t, "npmjs", "npm", map[string]string{"base_url": "https://registry.npmjs.org/"})
	maven := m.typedSource(t, "central", "maven", map[string]string{"base_url": "https://repo.maven.apache.org/maven2/"})
	sources := []MirrorProfileSourceRequest{{SourceID: conda.ID}, {SourceID: npm.ID, Primary: true}, {SourceID: maven.ID, Primary: true}}
	create := func(entries ...MirrorPrefillEntryDTO) (MirrorProfileDTO, error) {
		return m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{Name: "pkg", Sources: sources, Prefill: entries})
	}
	dto, err := create(
		MirrorPrefillEntryDTO{Type: "conda", Spec: "  pytorch 2.5.* *cuda* "},
		MirrorPrefillEntryDTO{Type: "npm", Spec: " @types/node@>=20 <23"},
		MirrorPrefillEntryDTO{Type: "maven", Spec: "org.slf4j:slf4j-api:2.0.16 "},
	)
	if err != nil {
		t.Fatalf("valid entries refused: %v", err)
	}
	want := []string{"pytorch 2.5.* *cuda*", "@types/node@>=20 <23", "org.slf4j:slf4j-api:2.0.16"}
	if len(dto.Prefill) != len(want) {
		t.Fatalf("stored %d entries, want %d", len(dto.Prefill), len(want))
	}
	for i, e := range dto.Prefill {
		if e.Spec != want[i] {
			t.Errorf("entry %d stored as %q, want %q", i, e.Spec, want[i])
		}
	}
	for typ, spec := range map[string]string{"conda": "conda-forge::numpy", "npm": "-g", "maven": "a:b:1.0-SNAPSHOT"} {
		_, err := create(MirrorPrefillEntryDTO{Type: typ, Spec: spec})
		if !errors.Is(err, ErrMirrorConfigInvalid) || !strings.Contains(err.Error(), "prefill entry 0 spec refused") {
			t.Errorf("%s %q = %v", typ, spec, err)
		}
	}
}

// TestProfileTwoCondaSourcesSameChannelRefused: a profile holds at most one
// conda source per channel (the client's .condarc maps a channel to one
// source), on a profile write and on a source edit that changes a channel;
// different channels are fine.
func TestProfileTwoCondaSourcesSameChannelRefused(t *testing.T) {
	m := newMirrorFixture(t)
	m.reportPkg(t)
	forge := m.typedSource(t, "conda-forge", "conda", condaForgeConfig("conda-forge"))
	forge2 := m.typedSource(t, "conda-forge2", "conda", map[string]string{"base_url": "https://mirror.example.com/conda-forge/", "channel": "conda-forge"})
	pytorch := m.typedSource(t, "pytorch", "conda", condaForgeConfig("pytorch"))
	_, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{Name: "two", Sources: []MirrorProfileSourceRequest{{SourceID: forge.ID}, {SourceID: forge2.ID}}})
	if !errors.Is(err, ErrMirrorProfileConflict) || !strings.Contains(err.Error(), `two conda sources for channel "conda-forge" in one profile`) {
		t.Fatalf("two conda-forge sources = %v", err)
	}
	if _, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{Name: "one", Sources: []MirrorProfileSourceRequest{{SourceID: forge.ID}, {SourceID: pytorch.ID}}}); err != nil {
		t.Fatalf("different channels refused: %v", err)
	}
	_, err = m.svc.UpdateMirrorSource(m.e.ctx, m.system, pytorch.ID, MirrorSourceRequest{Name: "pytorch", Type: "conda", Config: condaForgeConfig("conda-forge")})
	if !errors.Is(err, ErrMirrorProfileConflict) || !strings.Contains(err.Error(), `two conda sources for channel "conda-forge"`) {
		t.Fatalf("a source edit making a second conda-forge source = %v", err)
	}
}

// TestProfileCondaSetupListCap: a profile holds at most 16 conda sources
// (mirror-setup's --conda limit).
func TestProfileCondaSetupListCap(t *testing.T) {
	m := newMirrorFixture(t)
	m.reportPkg(t)
	create := func(n int) error {
		var srcs []MirrorProfileSourceRequest
		for i := range n {
			name := "ch" + strconv.Itoa(i) + "-" + strconv.Itoa(n)
			src := m.typedSource(t, name, "conda", condaForgeConfig(name))
			srcs = append(srcs, MirrorProfileSourceRequest{SourceID: src.ID})
		}
		_, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{Name: "conda" + strconv.Itoa(n), Sources: srcs})
		return err
	}
	if err := create(16); err != nil {
		t.Fatalf("16 conda sources: %v", err)
	}
	err := create(17)
	if !errors.Is(err, ErrMirrorProfileConflict) || !strings.Contains(err.Error(), "more than 16 conda sources in one profile") {
		t.Fatalf("17 conda sources = %v", err)
	}
}

// TestTargetFieldsSharePythonVersion: pypi and conda both declare
// python_version (the same pattern); a profile holding both checks the value
// against both descriptors and fills the conda subdir default; conda alone
// needs no python_version.
func TestTargetFieldsSharePythonVersion(t *testing.T) {
	m := newMirrorFixture(t)
	m.reportPkg(t)
	pypi := m.source(t, "pypi", "https://pypi.org/simple", "")
	conda := m.typedSource(t, "conda-forge", "conda", condaForgeConfig("conda-forge"))
	both := []MirrorProfileSourceRequest{{SourceID: pypi.ID, Primary: true}, {SourceID: conda.ID}}
	create := func(name string, target map[string]string, sources []MirrorProfileSourceRequest) (MirrorProfileDTO, error) {
		return m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{Name: name, Target: target, Sources: sources})
	}
	dto, err := create("full", map[string]string{"platform": "linux-x86_64", "python_version": "3.12", "conda_subdir": "linux-aarch64"}, both)
	if err != nil {
		t.Fatalf("full target refused: %v", err)
	}
	if dto.Target["conda_subdir"] != "linux-aarch64" || dto.Target["python_version"] != "3.12" {
		t.Fatalf("target = %v", dto.Target)
	}
	dto, err = create("defaults", map[string]string{"platform": "linux-x86_64", "python_version": "3.12"}, both)
	if err != nil {
		t.Fatalf("target without conda_subdir refused: %v", err)
	}
	if dto.Target["conda_subdir"] != "linux-64" {
		t.Fatalf("conda_subdir default not filled: %v", dto.Target)
	}
	alone := []MirrorProfileSourceRequest{{SourceID: conda.ID}}
	if _, err := create("conda-alone", map[string]string{}, alone); err != nil {
		t.Fatalf("conda alone without python_version refused: %v", err)
	}
	for what, c := range map[string]struct {
		target  map[string]string
		sources []MirrorProfileSourceRequest
	}{
		"python 2.7 with pypi": {map[string]string{"platform": "linux-x86_64", "python_version": "2.7"}, both},
		"python 2.7 alone":     {map[string]string{"python_version": "2.7"}, alone},
		"bad subdir":           {map[string]string{"conda_subdir": "win-64"}, alone},
		"bad cuda":             {map[string]string{"conda_cuda": "12.x"}, alone},
		"bad glibc":            {map[string]string{"conda_glibc": "3.17"}, alone},
	} {
		_, err := create("bad", c.target, c.sources)
		wantErr(t, what, err, ErrMirrorProfileTargetInvalid)
	}
}

// TestClientSectionCondaChannel: for an agent declaring mirror_oci_ports, a
// conda route carries its channel (the client's .condarc and mirror-setup
// --conda read it); npm and maven routes carry no config.
func TestClientSectionCondaChannel(t *testing.T) {
	m := newMirrorDocFixture(t)
	m.reportPkg(t)
	conda := m.typedSource(t, "conda-forge", "conda", condaForgeConfig("conda-forge"))
	npm := m.typedSource(t, "npmjs", "npm", map[string]string{"base_url": "https://registry.npmjs.org/"})
	maven := m.typedSource(t, "central", "maven", map[string]string{"base_url": "https://repo.maven.apache.org/maven2/"})
	p, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{
		Name: "p", Sources: []MirrorProfileSourceRequest{{SourceID: conda.ID}, {SourceID: npm.ID, Primary: true}, {SourceID: maven.ID, Primary: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: conda.ID}, StorageMirrorSourceRequest{SourceID: npm.ID},
		StorageMirrorSourceRequest{SourceID: maven.ID})
	m.assign(t, m.ai.ID, p.ID, false)
	m.features[m.ai.ID] = []string{AgentFeatureMirrorClient, AgentFeatureMirrorOCIPorts}
	doc := m.doc(t, m.ai.ID)
	if doc.Mirror == nil || len(doc.Mirror.Sources) != 3 {
		t.Fatalf("client section = %+v", doc.Mirror)
	}
	got := map[string]AgentMirrorRouteSourceDTO{}
	for _, r := range doc.Mirror.Sources {
		got[r.Name] = r
	}
	if r := got["conda-forge"]; r.PortOffset != nil || !maps.Equal(r.Config, map[string]string{"channel": "conda-forge"}) {
		t.Fatalf("conda route = %+v", r)
	}
	for _, name := range []string{"npmjs", "central"} {
		if r := got[name]; r.PortOffset != nil || r.Config != nil {
			t.Fatalf("%s route = %+v", name, r)
		}
	}
	// Without mirror_oci_ports the conda route carries no config.
	m.features[m.ai.ID] = []string{AgentFeatureMirrorClient}
	doc = m.doc(t, m.ai.ID)
	if doc.Mirror == nil {
		t.Fatal("no client section without mirror_oci_ports")
	}
	found := false
	for _, r := range doc.Mirror.Sources {
		if r.Name == "conda-forge" {
			found = true
			if r.Config != nil {
				t.Fatalf("conda route without mirror_oci_ports carries config %v", r.Config)
			}
		}
	}
	if !found {
		t.Fatal("conda route missing without mirror_oci_ports")
	}
}
