// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package serve

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha1" //nolint:gosec // npm's shasum is SHA-1; the test publishes it as a registry does
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/npm"
	"op-ai-server-agent/internal/mirror/prefill"
	"op-ai-server-agent/internal/mirror/store"
	"op-ai-server-agent/internal/transfer"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// realNPMHost is the npm source's registry host; every request to it is
// answered by the test's loopback registry.
const realNPMHost = "registry.example.test"

// realNPMPackage is one package of the loopback registry.
type realNPMPackage struct {
	name, file string
	deps       map[string]string
	tgz        []byte
}

// tarballPath is the package's registry path (decoded).
func (p realNPMPackage) tarballPath() string { return npm.TarballPath(p.name, p.file) }

// packument is the package's full packument as a registry publishes it,
// with the tarball's integrity (sha512) and shasum (sha1).
func (p realNPMPackage) packument(t *testing.T) []byte {
	t.Helper()
	s512, s1 := sha512.Sum512(p.tgz), sha1.Sum(p.tgz) //nolint:gosec // see the import
	doc := map[string]any{
		"name":      p.name,
		"dist-tags": map[string]string{"latest": "1.0.0"},
		"versions": map[string]any{"1.0.0": map[string]any{
			"name": p.name, "version": "1.0.0", "dependencies": p.deps,
			"dist": map[string]string{
				"tarball":   "https://" + realNPMHost + "/" + p.tarballPath(),
				"integrity": "sha512-" + base64.StdEncoding.EncodeToString(s512[:]),
				"shasum":    hex.EncodeToString(s1[:]),
			},
		}},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// npmTgz is a package tarball holding package/package.json.
func npmTgz(t *testing.T, name string) []byte {
	t.Helper()
	pj := []byte(`{"name":"` + name + `","version":"1.0.0"}`)
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "package/package.json", Mode: 0o644, Size: int64(len(pj))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(pj); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// realNPMRegistry is a loopback npm registry: packuments at /<name> (a
// scoped name's slash arrives as %2f) and tarballs at their paths.
type realNPMRegistry struct {
	srv  *httptest.Server
	pkgs []realNPMPackage
	mu   sync.Mutex
	hits []string
}

func newRealNPMRegistry(t *testing.T, pkgs ...realNPMPackage) *realNPMRegistry {
	t.Helper()
	reg := &realNPMRegistry{pkgs: pkgs}
	docs := map[string][]byte{}
	for _, p := range pkgs {
		docs["/"+p.name] = p.packument(t)
		docs["/"+p.tarballPath()] = p.tgz
	}
	reg.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reg.mu.Lock()
		reg.hits = append(reg.hits, r.Host+" "+r.URL.Path)
		reg.mu.Unlock()
		body, ok := docs[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if strings.HasSuffix(r.URL.Path, ".tgz") {
			w.Header().Set("Content-Type", "application/octet-stream")
		} else {
			w.Header().Set("Content-Type", "application/json")
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(reg.srv.Close)
	return reg
}

// RoundTrip sends a request for realNPMHost to the loopback registry and
// refuses every other host, so the test never leaves loopback.
func (reg *realNPMRegistry) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != realNPMHost {
		return &http.Response{Request: r, StatusCode: http.StatusForbidden, Header: http.Header{}, Body: http.NoBody}, nil
	}
	out := r.Clone(r.Context())
	out.URL.Scheme, out.URL.Host, out.Host = "http", reg.srv.Listener.Addr().String(), realNPMHost
	resp, err := reg.srv.Client().Transport.RoundTrip(out)
	if resp != nil {
		resp.Request = r
	}
	return resp, err
}

func (reg *realNPMRegistry) requests() []string {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	return slices.Clone(reg.hits)
}

// TestRealNPMPrefill runs the real npm prefill path end to end with the npm
// binary on PATH (skipped without one): the prefill runner drives npm
// through this service's internal endpoint and the npm adapter, whose
// upstream is a loopback registry with an unscoped package depending on a
// scoped one. It proves what the unit tests fake: npm's lock-only resolve
// against the endpoint works; the lockfile's resolved URLs map back through
// the endpoint base (the tarballs are fetched, not refused); the adapter
// accepts the unescaped -/op-mirror/corgi/@scope/name path; every path the
// run reports (records, tarballs and the abbreviated packuments under the
// answer's X-OP-Mirror-Key) is a key of the store; and the tarballs are
// stored as verified artifacts with the registry's bytes. npm runs in the
// run's private tree (config and cache) and reaches nothing but loopback.
func TestRealNPMPrefill(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("npm prefill trees refuse Windows paths")
	}
	npmBin, err := exec.LookPath("npm")
	if err != nil {
		t.Skip("needs npm on PATH")
	}
	if npmBin, err = filepath.Abs(npmBin); err != nil {
		t.Fatal(err)
	}
	scoped := realNPMPackage{name: "@demo/scoped", file: "scoped-1.0.0.tgz", tgz: npmTgz(t, "@demo/scoped")}
	demo := realNPMPackage{name: "demo-pkg", file: "demo-pkg-1.0.0.tgz", deps: map[string]string{"@demo/scoped": "^1.0.0"}, tgz: npmTgz(t, "demo-pkg")}
	reg := newRealNPMRegistry(t, demo, scoped)

	tmp := t.TempDir()
	e := newSvc(t, func(o *Options) {
		o.Adapters = []mirror.Adapter{npm.New()}
		o.Prefill = prefill.New(prefill.Options{NPM: npmBin, TempDir: tmp, Timeout: 2 * time.Minute})
		o.upstream = reg
	})
	src := transfer.MirrorSourceSpec{
		Name: "npmjs", Type: "npm",
		Config:        map[string]string{npm.BaseURLField: "https://" + realNPMHost + "/"},
		RedirectHosts: []string{},
	}
	e.s.Apply(docOf(&transfer.MirrorServeSection{
		Internet: true, Retention: transfer.MirrorRetention{Mode: "keep"},
		Sources: []transfer.MirrorSourceSpec{src},
		Keys:    []transfer.MirrorKeyGrant{grant(aiKey, "ai", "npmjs"), grant(storageKey, "storage", "npmjs")},
		PeerKey: peerSecret,
		Prefill: []transfer.MirrorPrefillRun{{
			RunID:   "pre-npm",
			Target:  map[string]string{},
			Sources: []transfer.MirrorRouteSource{{Name: "npmjs", Type: "npm", Primary: true, Config: src.Config}},
			Entries: []transfer.MirrorPrefillEntry{
				{Index: 0, Type: "npm", Spec: "demo-pkg@^1.0.0"},
				{Index: 1, Type: "npm", Spec: "@demo/scoped@1"},
			},
		}},
	}))
	r := waitReportFor(t, e.s, 3*time.Minute, func(m *transfer.MirrorReport) bool {
		return len(m.Prefill) == 1 && m.Prefill[0].State != "running"
	})
	p := r.Prefill[0]
	t.Logf("result: state %s code %q entries %+v artifacts %+v", p.State, p.Code, p.Entries, p.Artifacts)
	if p.State != "done" || len(p.Entries) != 2 || p.Entries[0].State != "ok" || p.Entries[1].State != "ok" {
		t.Fatalf("prefill result %+v; registry requests %q", p, reg.requests())
	}
	checkRealNPMArtifacts(t, e, p.Artifacts, demo, scoped)
	for _, h := range reg.requests() {
		if !strings.HasPrefix(h, realNPMHost+" ") {
			t.Errorf("registry request with host %q", h)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(tmp, "op-mirror-npm-*")); len(left) != 0 {
		t.Errorf("the run's npm tree was not removed: %v", left)
	}
}

// checkRealNPMArtifacts: the run reported, for the local holder, every
// package's tarball and abbreviated packument, each a key of the store; the
// tarballs are verified artifacts holding the registry's bytes.
func checkRealNPMArtifacts(t *testing.T, e *svcEnv, arts []transfer.MirrorArtifacts, pkgs ...realNPMPackage) {
	t.Helper()
	if len(arts) != 1 || arts[0].Source != "npmjs" || arts[0].HolderServerID != "" {
		t.Fatalf("artifacts %+v", arts)
	}
	paths := arts[0].Paths
	for _, path := range paths {
		if _, ok := e.s.st.Lookup("npmjs", path); !ok {
			t.Errorf("reported path %s is not stored", path)
		}
	}
	for _, pkg := range pkgs {
		for _, want := range []string{pkg.tarballPath(), npm.CorgiPrefix + pkg.name} {
			if !slices.Contains(paths, want) {
				t.Errorf("paths %q lack %s", paths, want)
			}
		}
		ent, ok := e.s.st.Lookup("npmjs", pkg.tarballPath())
		sum := sha256.Sum256(pkg.tgz)
		if !ok || ent.Kind != store.KindArtifact || ent.Unverified || ent.SHA256 != hex.EncodeToString(sum[:]) {
			t.Errorf("tarball %s stored as %+v (found %v), want a verified artifact of the registry's bytes", pkg.tarballPath(), ent, ok)
		}
	}
}
