// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package serve

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/clientcfg"
	"op-ai-server-agent/internal/mirror/conda"
	"op-ai-server-agent/internal/mirror/prefill"
	"op-ai-server-agent/internal/transfer"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	// realCondaEnv opts in to TestRealCondaPrefill: it needs micromamba and
	// access to conda-forge.
	realCondaEnv = "OP_TEST_REAL_MICROMAMBA"
	// realCondaBinEnv names the micromamba binary (an absolute path); unset,
	// micromamba is looked up on PATH.
	realCondaBinEnv = "OP_TEST_MICROMAMBA_BIN"
	// realCondaSource is the conda source (and channel) the test mirrors.
	realCondaSource = "conda-forge"
	// realCondaSpec is a small noarch package without dependencies, so the
	// test fetches one package file besides the repodata.
	realCondaSpec = "tzdata"
)

// TestRealCondaPrefill runs the real conda path end to end against
// conda-forge, in two halves.
//
// Prefill: the prefill runner drives micromamba's JSON dry run through this
// service's internal endpoint and the conda adapter. It proves what the
// unit tests fake: the dry run's JSON shape (success, actions.FETCH/LINK
// with url), the flags (--rc-file, --platform), the package URLs coming out
// as <base><source>/<channel>/<subdir>/<file> (not canonicalized against a
// channel_alias), the zstd repodata the run's condarc asks for, and the
// package fetched, verified against the repodata and stored. The run's
// tree is removed afterwards.
//
// Client: with internet access turned off, a real `micromamba create`
// (not a dry run) installs the package through a loopback stand-in for the
// mirror client's forwarder with the .condarc clientcfg generates, so the
// client's request pattern (custom_channels routing, the repodata variant
// it asks for, the conditional requests) is served from what the prefill
// stored.
//
// Opt in with OP_TEST_REAL_MICROMAMBA=1, micromamba on PATH (or its
// absolute path in OP_TEST_MICROMAMBA_BIN) and internet access:
//
//	OP_TEST_REAL_MICROMAMBA=1 go test -run TestRealCondaPrefill -v ./internal/mirror/serve/
func TestRealCondaPrefill(t *testing.T) {
	if os.Getenv(realCondaEnv) != "1" {
		t.Skipf("set %s=1 to run against conda-forge", realCondaEnv)
	}
	if runtime.GOOS == "windows" {
		t.Skip("conda prefill trees refuse Windows paths")
	}
	bin := realMicromamba(t)
	tmp := t.TempDir()
	e := newSvc(t, func(o *Options) {
		o.Adapters = []mirror.Adapter{conda.New()}
		o.Prefill = prefill.New(prefill.Options{Micromamba: bin, TempDir: tmp, Timeout: 15 * time.Minute})
		o.upstream = nil // the real network
	})
	src := transfer.MirrorSourceSpec{
		Name: realCondaSource, Type: "conda",
		Config:        map[string]string{conda.BaseURLField: "https://conda.anaconda.org/conda-forge/", conda.ChannelField: realCondaSource},
		RedirectHosts: []string{},
	}
	m := &transfer.MirrorServeSection{
		Internet: true, Retention: transfer.MirrorRetention{Mode: "keep"},
		Sources: []transfer.MirrorSourceSpec{src},
		Keys:    []transfer.MirrorKeyGrant{grant(aiKey, "ai", realCondaSource), grant(storageKey, "storage", realCondaSource)},
		PeerKey: peerSecret,
		Prefill: []transfer.MirrorPrefillRun{{
			RunID:   "pre-conda",
			Target:  map[string]string{conda.TargetSubdir: "linux-64"},
			Sources: []transfer.MirrorRouteSource{{Name: realCondaSource, Type: "conda", Primary: true, Config: src.Config}},
			Entries: []transfer.MirrorPrefillEntry{
				{Index: 0, Type: "conda", Spec: realCondaSpec},
				{Index: 1, Type: "conda", Spec: "op-mirror-does-not-exist"},
			},
		}},
	}
	e.s.Apply(docOf(m))
	r := waitReportFor(t, e.s, 20*time.Minute, func(m *transfer.MirrorReport) bool {
		return len(m.Prefill) == 1 && m.Prefill[0].State != "running"
	})
	p := r.Prefill[0]
	t.Logf("result: state %s code %q entries %+v", p.State, p.Code, p.Entries)
	if p.State != "done" || len(p.Entries) != 2 {
		t.Fatalf("prefill result %+v", p)
	}
	if p.Entries[0].State != "ok" {
		t.Fatalf("%s: %+v", realCondaSpec, p.Entries[0])
	}
	if p.Entries[1].State == "ok" || p.Entries[1].Code != "mirror.prefill_resolve_failed" {
		t.Fatalf("the missing package: %+v, want mirror.prefill_resolve_failed", p.Entries[1])
	}
	checkRealCondaArtifacts(t, e, p.Artifacts)
	if left, _ := filepath.Glob(filepath.Join(tmp, "op-mirror-conda-*")); len(left) != 0 {
		t.Fatalf("the run's conda tree was not removed: %v", left)
	}

	m.Internet, m.Prefill = false, nil
	e.s.Apply(docOf(m))
	realCondaClient(t, e, bin)
}

// realMicromamba is the micromamba binary to run (absolute), else the test
// is skipped.
func realMicromamba(t *testing.T) string {
	t.Helper()
	if bin := os.Getenv(realCondaBinEnv); bin != "" {
		if !filepath.IsAbs(bin) {
			t.Fatalf("%s must be an absolute path", realCondaBinEnv)
		}
		if _, err := os.Stat(bin); err != nil {
			t.Skipf("%s: %v", realCondaBinEnv, err)
		}
		return bin
	}
	bin, err := exec.LookPath("micromamba")
	if err != nil {
		t.Skipf("needs micromamba on PATH or in %s (%v)", realCondaBinEnv, err)
	}
	if bin, err = filepath.Abs(bin); err != nil {
		t.Fatal(err)
	}
	return bin
}

// checkRealCondaArtifacts: the run reported, for the local holder, the
// zstd repodata of linux-64 and noarch and the package file below noarch,
// each a key of the store.
func checkRealCondaArtifacts(t *testing.T, e *svcEnv, arts []transfer.MirrorArtifacts) {
	t.Helper()
	if len(arts) != 1 || arts[0].Source != realCondaSource || arts[0].HolderServerID != "" {
		t.Fatalf("artifacts %+v", arts)
	}
	paths := arts[0].Paths
	t.Logf("%d paths reported: %v", len(paths), paths)
	for _, path := range paths {
		if _, ok := e.s.st.Lookup(realCondaSource, path); !ok {
			t.Errorf("reported path %s is not stored", path)
		}
	}
	for _, want := range []string{"conda-forge/linux-64/repodata.json.zst", "conda-forge/noarch/repodata.json.zst"} {
		if !slices.Contains(paths, want) {
			t.Errorf("paths lack %s", want)
		}
	}
	if !slices.ContainsFunc(paths, func(p string) bool {
		return strings.HasPrefix(p, "conda-forge/noarch/"+realCondaSpec+"-") && (strings.HasSuffix(p, ".conda") || strings.HasSuffix(p, ".tar.bz2"))
	}) {
		t.Errorf("paths lack the %s package below noarch", realCondaSpec)
	}
}

// realCondaClient installs realCondaSpec with the .condarc clientcfg
// generates, through a loopback forwarder stand-in, with the storage
// server's internet access off: everything the client asks must be what
// the prefill stored.
func realCondaClient(t *testing.T, e *svcEnv, bin string) {
	t.Helper()
	fwd, requests := newCondaForwarder(t, e.srv.URL)
	port, err := strconv.Atoi(strings.TrimPrefix(fwd.URL, "http://127.0.0.1:"))
	if err != nil {
		t.Fatalf("forwarder URL %s: %v", fwd.URL, err)
	}
	dir := t.TempDir()
	rc := filepath.Join(dir, ".condarc")
	profile := clientcfg.Profile{Host: "127.0.0.1", Port: port, Conda: []clientcfg.CondaChannel{{Source: realCondaSource, Channel: realCondaSource}}}
	if err := os.WriteFile(rc, clientcfg.Condarc(profile), 0o600); err != nil {
		t.Fatal(err)
	}
	prefix := filepath.Join(dir, "env")
	cmd := exec.Command(bin, "create", "--yes", "--json", "--rc-file", rc, "--prefix", prefix, "--platform", "linux-64", realCondaSpec)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + dir, "LC_ALL=C", "MAMBA_NO_BANNER=1",
		"MAMBA_ROOT_PREFIX=" + filepath.Join(dir, "root"), "CONDA_PKGS_DIRS=" + filepath.Join(dir, "pkgs"),
		"CONDA_OVERRIDE_CUDA=",
	}
	out, err := cmd.CombinedOutput()
	t.Logf("client requests: %q", requests())
	if err != nil {
		t.Fatalf("micromamba create through the mirror (offline): %v\n%s", err, out)
	}
	if got, _ := filepath.Glob(filepath.Join(prefix, "conda-meta", realCondaSpec+"-*.json")); len(got) != 1 {
		t.Fatalf("%s not installed in %s: %v\n%s", realCondaSpec, prefix, got, out)
	}
}

// newCondaForwarder is a loopback stand-in for the mirror client's
// forwarder: /<source>/<rest> goes to the storage server's
// /v1/mirror/<source>/<rest> with the AI read key, as the forwarder sends
// it. It returns the server and a function listing the requests with their
// answers' status codes.
func newCondaForwarder(t *testing.T, storage string) (*httptest.Server, func() []string) {
	t.Helper()
	target, err := url.Parse(storage)
	if err != nil {
		t.Fatal(err)
	}
	var (
		mu   sync.Mutex
		seen []string
	)
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.URL.Path = "/v1/mirror" + pr.In.URL.Path
			if pr.In.URL.RawPath != "" {
				pr.Out.URL.RawPath = "/v1/mirror" + pr.In.URL.RawPath
			}
			pr.Out.Header.Set("Authorization", "Bearer "+aiKey)
		},
		ModifyResponse: func(resp *http.Response) error {
			mu.Lock()
			seen = append(seen, resp.Request.Method+" "+strings.TrimPrefix(resp.Request.URL.Path, "/v1/mirror")+" "+strconv.Itoa(resp.StatusCode))
			mu.Unlock()
			return nil
		},
	}
	srv := httptest.NewServer(rp)
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(seen)
	}
}
