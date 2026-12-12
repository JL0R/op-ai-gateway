// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package forward

import (
	"context"
	"encoding/json"
	"op-ai-server-agent/internal/mirror/clientcfg"
	"op-ai-server-agent/internal/transfer"
	"slices"
	"strconv"
	"testing"
)

// pkgFeatures are the five features of a current helper.
var pkgFeatures = []string{"mirror_env", "mirror_config", "mirror_env_hf", "mirror_setup_apt_oci", "mirror_conda_npm_maven"}

// hfFeatures are the features of a Phase 2 helper (no apt/oci, no package
// managers).
var hfFeatures = []string{"mirror_env", "mirror_config", "mirror_env_hf"}

// npmOnlySection routes one npm source (primary) and nothing else.
func npmOnlySection(ep transfer.MirrorEndpoint) *transfer.MirrorClientSection {
	return &transfer.MirrorClientSection{ReadKey: testKey, Sources: []transfer.MirrorRouteSource{
		{Name: "npmjs", Type: "npm", Primary: true, Endpoints: []transfer.MirrorEndpoint{ep}},
	}}
}

// TestWSLNewHelperPerFileHeader: a helper listing mirror_conda_npm_maven
// gets every non-nil content alone (no remove, no pip/uv without pypi) and
// a setup row with all eight flags.
func TestWSLNewHelperPerFileHeader(t *testing.T) {
	st := newStorage(t, ok("index"))
	port := freePort(t)
	h := &fakeHelper{distro: "Ubuntu", running: true, features: pkgFeatures, files: writtenFiles()}
	c := newTestClient(t, Options{Port: port, WSL: []HelperCaller{h}})
	c.Apply(docWith(npmOnlySection(st.endpoint(t, "s1"))))
	c.wslPass(context.Background())

	_, cfgs := h.calls()
	npmrc := string(clientcfg.Npmrc(clientcfg.Profile{Host: "127.0.0.1", Port: port, NPM: "npmjs"}))
	want := mirrorConfigHeader{Npmrc: npmrc}
	if len(cfgs) != 1 || cfgs[0] != want {
		t.Fatalf("headers = %+v, want only the npmrc", cfgs)
	}
	b, err := json.Marshal(cfgs[0])
	if err != nil || string(b) != `{"npmrc":`+strconv.Quote(npmrc)+`}` {
		t.Fatalf("wire header = %s (%v)", b, err)
	}
	if row := setupRow(c.Caps(), "wsl:Ubuntu"); !slices.Equal(row.Flags, allSetupFlags) {
		t.Fatalf("flags = %v, want %v", row.Flags, allSetupFlags)
	}

	// Inactive: remove alone.
	c.Apply(docWith(nil))
	c.wslPass(context.Background())
	if _, cfgs := h.calls(); len(cfgs) != 2 || cfgs[1] != (mirrorConfigHeader{Remove: true}) {
		t.Fatalf("headers after a nil section = %+v, want remove", cfgs)
	}
}

// TestWSLOldHelperGetsOldShape: a helper predating mirror_conda_npm_maven,
// with a profile of npm and conda only, gets the Phase 1-3 behaviour: the
// remove header (no pip/uv content), the EnvNamesHF subset, a setup row
// without the new flags and no comparison of them.
func TestWSLOldHelperGetsOldShape(t *testing.T) {
	st := newStorage(t, ok("index"))
	port := freePort(t)
	p := strconv.Itoa(port)
	setup := json.RawMessage(`{"version":1,"port":` + p + `,"system_tools":true,"pypi":"","npm":"npmjs","conda":[{"name":"cf","channel":"conda-forge"}]}`)
	h := &fakeHelper{distro: "Old", running: true, features: hfFeatures, files: writtenFiles(), setup: setup}
	c := newTestClient(t, Options{Port: port, WSL: []HelperCaller{h}})
	ep := st.endpoint(t, "s1")
	c.Apply(docWith(pkgSection(ep, "npmjs", false)))
	c.wslPass(context.Background())

	if _, cfgs := h.calls(); len(cfgs) != 1 || cfgs[0] != (mirrorConfigHeader{Remove: true}) {
		t.Fatalf("headers = %+v, want remove alone", cfgs)
	}
	native := c.Env()
	if !hasName(native, "npm_config_registry") || !hasName(native, "OP_MIRROR_CONDA_URL") {
		t.Fatalf("native env lacks the package entries: %v", native)
	}
	got := c.EnvFor("wsl:Old")
	if !slices.Equal(got, clientcfg.FilterEnv(native, clientcfg.EnvNamesHF)) || hasName(got, "npm_config_registry") || hasName(got, "OP_MIRROR_CONDA_URL") {
		t.Fatalf("EnvFor(wsl:Old) = %v, want the EnvNamesHF subset", got)
	}
	row := setupRow(c.Caps(), "wsl:Old")
	if !slices.Equal(row.Flags, []string{"hf", "no-pypi"}) || row.State != setupCurrent {
		t.Fatalf("setup = %+v, want current with flags [hf no-pypi]", row)
	}
	c.Apply(docWith(pkgSection(ep, "npm2", false)))
	if row := setupRow(c.Caps(), "wsl:Old"); row.State != setupCurrent {
		t.Fatalf("setup after an npm change = %+v, want current", row)
	}
}

// TestWSLNewHelperPerFileHeaderWithPyPI: with pypi and package sources, a
// helper listing mirror_conda_npm_maven gets all five contents; with pypi
// only, pip_conf and uv_toml alone (the absent three remove the agent's
// files there).
func TestWSLNewHelperPerFileHeaderWithPyPI(t *testing.T) {
	st := newStorage(t, ok("index"))
	port := freePort(t)
	h := &fakeHelper{distro: "Ubuntu", running: true, features: pkgFeatures, files: writtenFiles()}
	c := newTestClient(t, Options{Port: port, WSL: []HelperCaller{h}})
	ep := st.endpoint(t, "s1")
	c.Apply(docWith(pkgSection(ep, "npmjs", true)))
	c.wslPass(context.Background())

	profile := testProfile(port)
	profile.Conda = []clientcfg.CondaChannel{{Source: "cf", Channel: "conda-forge"}}
	profile.NPM, profile.Maven = "npmjs", "maven-central"
	all := mirrorConfigHeader{
		PipConf: string(clientcfg.PipConf(profile)), UVToml: string(clientcfg.UVToml(profile)),
		Condarc: string(clientcfg.Condarc(profile)), Npmrc: string(clientcfg.Npmrc(profile)),
		M2Settings: string(clientcfg.MavenSettings(profile)),
	}
	if _, cfgs := h.calls(); len(cfgs) != 1 || cfgs[0] != all {
		t.Fatalf("headers = %+v, want all five contents", cfgs)
	}

	c.Apply(docWith(testSection(ep)))
	c.wslPass(context.Background())
	pyOnly := mirrorConfigHeader{PipConf: string(clientcfg.PipConf(testProfile(port))), UVToml: string(clientcfg.UVToml(testProfile(port)))}
	if _, cfgs := h.calls(); len(cfgs) != 2 || cfgs[1] != pyOnly {
		t.Fatalf("headers = %+v, want pip_conf and uv_toml alone", cfgs)
	}
}
