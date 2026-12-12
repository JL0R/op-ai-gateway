// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package prefill

import (
	"context"
	"errors"
	"net/http"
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

const micromambaTool = "/opt/conda/bin/micromamba"

// condaCall is one recorded micromamba run with the tree as it was during
// it.
type condaCall struct {
	name      string
	args, env []string
	tree      string
	treeMode  os.FileMode
	condarc   npmFile
	pkgsFresh bool // the entry's package cache did not exist yet
	dir       string
	// leftover are the package caches and prefixes of earlier entries
	// still in the tree during the call (pkgs-*, env-*).
	leftover []string
}

// fakeMicromamba plays micromamba: per spec (the last argument) it fills
// the entry's package cache (as libmamba's repodata cache does), prints
// out[spec] (with BASE/ replaced by the endpoint base), appends
// records[spec] to the endpoint's records and fails with err[spec].
type fakeMicromamba struct {
	base    string
	mu      sync.Mutex
	calls   []condaCall
	out     map[string]string
	records map[string][]mirror.FetchRecord
	err     map[string]error
	fetched []mirror.FetchRecord
}

func (f *fakeMicromamba) run(_ context.Context, dir, name string, args, env []string, _ []byte) ([]byte, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := condaCall{name: name, args: slices.Clone(args), env: slices.Clone(env), dir: dir}
	pkgs := ""
	for _, kv := range env {
		if home, ok := strings.CutPrefix(kv, "HOME="); ok {
			c.tree = home
		}
		if p, ok := strings.CutPrefix(kv, "CONDA_PKGS_DIRS="); ok {
			pkgs = p
			_, err := os.Stat(pkgs)
			c.pkgsFresh = errors.Is(err, os.ErrNotExist)
		}
	}
	if fi, err := os.Stat(c.tree); err == nil {
		c.treeMode = fi.Mode()
	}
	c.condarc = readNPMFile(filepath.Join(c.tree, "condarc"))
	if entries, err := os.ReadDir(c.tree); err == nil {
		for _, de := range entries {
			if n := de.Name(); strings.HasPrefix(n, "pkgs-") || strings.HasPrefix(n, "env-") {
				c.leftover = append(c.leftover, n)
			}
		}
	}
	if pkgs != "" {
		if err := os.MkdirAll(filepath.Join(pkgs, "cache"), 0o700); err == nil {
			_ = os.WriteFile(filepath.Join(pkgs, "cache", "repodata.json"), []byte("{}"), 0o600)
		}
	}
	f.calls = append(f.calls, c)
	spec := args[len(args)-1]
	f.fetched = append(f.fetched, f.records[spec]...)
	if err := f.err[spec]; err != nil {
		return nil, []byte("critical libmamba could not solve"), err
	}
	return []byte(strings.ReplaceAll(f.out[spec], "BASE/", f.base)), nil, nil
}

func (f *fakeMicromamba) fetchedRecords() []mirror.FetchRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.fetched)
}

func (f *fakeMicromamba) recorded() []condaCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// newCondaRunner is a Runner with f as micromamba. Every conda test goes
// through it, so it skips them all on Windows, where a tree path holds "\"
// (newTree refuses it).
func newCondaRunner(t *testing.T, f *fakeMicromamba, mod func(*Options)) *Runner {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("a Windows tree path holds \\, which newTree refuses")
	}
	o := Options{Micromamba: micromambaTool, Run: f.run, TempDir: t.TempDir()}
	if mod != nil {
		mod(&o)
	}
	return New(o)
}

// condaTestSources: two conda sources with a valid name and channel (cf, nv),
// one with an invalid channel, and a pypi source.
func condaTestSources() []transfer.MirrorRouteSource {
	return []transfer.MirrorRouteSource{
		{Name: "pypi", Type: "pypi", Primary: true},
		{Name: "cf", Type: "conda", Primary: true, Config: map[string]string{"base_url": "https://conda.anaconda.org/conda-forge", "channel": "conda-forge"}},
		{Name: "bad", Type: "conda", Config: map[string]string{"base_url": "https://conda.example.org/x", "channel": "Bad Channel"}},
		{Name: "nv", Type: "conda", Config: map[string]string{"base_url": "https://conda.anaconda.org/nvidia", "channel": "nvidia"}},
	}
}

func condaPrefillRun(target map[string]string, specs ...string) transfer.MirrorPrefillRun {
	if target == nil {
		target = map[string]string{}
	}
	pr := transfer.MirrorPrefillRun{RunID: "run-conda", Target: target, Sources: condaTestSources()}
	for i, s := range specs {
		pr.Entries = append(pr.Entries, transfer.MirrorPrefillEntry{Index: i, Type: "conda", Spec: s})
	}
	return pr
}

// runConda runs r against e with f's records.
func runConda(r *Runner, pr transfer.MirrorPrefillRun, e *routed, f *fakeMicromamba) (transfer.MirrorPrefillResult, []transfer.MirrorPrefillResult) {
	f.base = e.base()
	var progress []transfer.MirrorPrefillResult
	res := r.Run(context.Background(), pr, e.base(), f.fetchedRecords, func(p transfer.MirrorPrefillResult) { progress = append(progress, p) })
	return res, progress
}

const (
	numpyPkg  = "cf/conda-forge/linux-64/numpy-1.26.4-py312h8753938_0.conda"
	tzdataPkg = "cf/conda-forge/noarch/tzdata-2024a-h0c530f3_0.conda"
	pythonPkg = "cf/conda-forge/linux-64/python-3.12.3-hab00c5b_0_cpython.conda"
	condaHold = "srv-b"
)

// demoDryRun is a dry run's JSON: two FETCH entries, a LINK entry carrying
// the URL of one of them again, a LINK entry with a URL of its own and one
// without a URL.
const demoDryRun = `{"actions":{
  "FETCH":[
    {"name":"numpy","fn":"numpy-1.26.4-py312h8753938_0.conda","subdir":"linux-64","url":"BASE/` + numpyPkg + `"},
    {"name":"tzdata","fn":"tzdata-2024a-h0c530f3_0.conda","subdir":"noarch","url":"BASE/` + tzdataPkg + `"}
  ],
  "LINK":[
    {"name":"numpy","url":"BASE/` + numpyPkg + `"},
    {"name":"python","url":"BASE/` + pythonPkg + `"},
    {"name":"local-thing"}
  ],
  "PREFIX":"/x/env-0"},
  "dry_run":true,"prefix":"/x/env-0","success":true}`

// serveConda serves demoDryRun's packages on e.
func serveConda(e *routed) {
	for _, p := range []string{numpyPkg, tzdataPkg, pythonPkg} {
		e.set(p, answer{holder: condaHold})
	}
}

// condaRecords are what micromamba's solve leaves in the endpoint's
// records: repodata of both conda sources and a record of another source.
func condaRecords(spec string) map[string][]mirror.FetchRecord {
	return map[string][]mirror.FetchRecord{spec: {
		{Source: "cf", Holder: recordsHold, Key: "conda-forge/linux-64/repodata.json"},
		{Source: "cf", Holder: recordsHold, Key: "conda-forge/noarch/repodata.json"},
		{Source: "pypi", Holder: recordsHold, Key: "simple/x/"},
		{Source: "nv", Holder: recordsHold, Key: "nvidia/channeldata.json"},
	}}
}

func TestCondaEntryPrivateTree(t *testing.T) {
	for name, c := range map[string]struct {
		target    map[string]string
		subdir    string
		pin       string
		overrides []string
	}{
		"python, cuda and glibc set": {
			target:    map[string]string{"python_version": "3.12", "conda_cuda": "12.4", "conda_glibc": "2.28", "conda_subdir": "linux-aarch64"},
			subdir:    "linux-aarch64",
			pin:       "pinned_packages:\n  - \"python 3.12.*\"\n",
			overrides: []string{"CONDA_OVERRIDE_CUDA=12.4", "CONDA_OVERRIDE_GLIBC=2.28"},
		},
		"nothing set": {target: map[string]string{}, subdir: "linux-64", overrides: []string{"CONDA_OVERRIDE_CUDA="}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newRouted(t)
			f := &fakeMicromamba{out: map[string]string{"numpy": `{"success":true}`, "scipy>=1.11": `{"success":true,"actions":{}}`}}
			tmp := realTempDir(t)
			r := newCondaRunner(t, f, func(o *Options) { o.TempDir = tmp })
			res, _ := runConda(r, condaPrefillRun(c.target, "numpy", "scipy>=1.11"), e, f)
			if res.State != "done" || entryOf(t, res, 0).State != "ok" || entryOf(t, res, 1).State != "ok" {
				t.Fatalf("run %+v", res)
			}
			calls := f.recorded()
			if len(calls) != 2 {
				t.Fatalf("calls %+v", calls)
			}
			tree := calls[0].tree
			if filepath.Dir(tree) != tmp || !strings.HasPrefix(filepath.Base(tree), "op-mirror-conda-") || calls[1].tree != tree {
				t.Errorf("trees %q, %q; want one op-mirror-conda-* tree below %q", tree, calls[1].tree, tmp)
			}
			wantRC := "channels:\n" +
				"  - \"" + e.base() + "cf/conda-forge\"\n" +
				"  - \"" + e.base() + "nv/nvidia\"\n" +
				c.pin +
				"repodata_use_zst: true\n"
			for i, call := range calls {
				idx := []string{"0", "1"}[i]
				spec := []string{"numpy", "scipy>=1.11"}[i]
				if call.name != micromambaTool {
					t.Errorf("program %q", call.name)
				}
				wantArgs := []string{
					"create", "--dry-run", "--json", "--yes", "--rc-file", tree + "/condarc",
					"--prefix", tree + "/env-" + idx, "--platform", c.subdir, spec,
				}
				if !slices.Equal(call.args, wantArgs) {
					t.Errorf("args %q, want %q", call.args, wantArgs)
				}
				wantEnv := append([]string{
					"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + tree, "LC_ALL=C",
					"MAMBA_ROOT_PREFIX=" + tree + "/root", "CONDA_PKGS_DIRS=" + tree + "/pkgs-" + idx, "MAMBA_NO_BANNER=1",
				}, c.overrides...)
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
				if !call.pkgsFresh {
					t.Errorf("entry %s: the package cache existed before the call", idx)
				}
				if len(call.leftover) != 0 {
					t.Errorf("entry %s: an earlier entry's package cache or prefix is still there: %v", idx, call.leftover)
				}
				if call.dir != tree {
					t.Errorf("entry %s: working directory %q, want the tree %q", idx, call.dir, tree)
				}
				if rc := call.condarc; rc.err != nil || rc.content != wantRC || rc.mode.Perm() != 0o600 {
					t.Errorf("condarc = %q mode %v (%v), want %q mode 0600", rc.content, rc.mode, rc.err, wantRC)
				}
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

// TestCondaEntryRemovesPackageCacheAfterFailure: a failed entry's package
// cache (libmamba's repodata cache, several hundred MB for conda-forge) is
// removed right after its call too, not only when the run ends.
func TestCondaEntryRemovesPackageCacheAfterFailure(t *testing.T) {
	e := newRouted(t)
	f := &fakeMicromamba{
		out: map[string]string{"numpy": `{"success":true}`},
		err: map[string]error{"nosuchpkg": exitError(t, 1)},
	}
	r := newCondaRunner(t, f, nil)
	res, _ := runConda(r, condaPrefillRun(nil, "nosuchpkg", "numpy"), e, f)
	wantCode(t, res, 0, "mirror.prefill_resolve_failed")
	if got := entryOf(t, res, 1); got.State != "ok" {
		t.Fatalf("entry 1 %+v", got)
	}
	calls := f.recorded()
	if len(calls) != 2 {
		t.Fatalf("calls %+v", calls)
	}
	if len(calls[1].leftover) != 0 {
		t.Errorf("the failed entry's package cache or prefix outlived its call: %v", calls[1].leftover)
	}
}

func TestCondaEntryFetchesPackages(t *testing.T) {
	e := newRouted(t)
	serveConda(e)
	f := &fakeMicromamba{out: map[string]string{"numpy": demoDryRun}, records: condaRecords("numpy")}
	res, progress := runConda(newCondaRunner(t, f, nil), condaPrefillRun(nil, "numpy"), e, f)
	if res.State != "done" || entryOf(t, res, 0).State != "ok" {
		t.Fatalf("run %+v", res)
	}
	want := []string{numpyPkg, tzdataPkg, pythonPkg}
	if got := e.requests(); !slices.Equal(got, want) {
		t.Fatalf("requests %q, want %q", got, want)
	}
	assertArtifacts(t, res.Artifacts, []transfer.MirrorArtifacts{
		{Source: "cf", HolderServerID: recordsHold, Paths: []string{"conda-forge/linux-64/repodata.json", "conda-forge/noarch/repodata.json"}},
		{Source: "nv", HolderServerID: recordsHold, Paths: []string{"nvidia/channeldata.json"}},
		{Source: "cf", HolderServerID: condaHold, Paths: []string{
			"conda-forge/linux-64/numpy-1.26.4-py312h8753938_0.conda",
			"conda-forge/noarch/tzdata-2024a-h0c530f3_0.conda",
			"conda-forge/linux-64/python-3.12.3-hab00c5b_0_cpython.conda",
		}},
	})
	// Progress after the dry run and after each of the three fetches, then
	// the entry's own report.
	if len(progress) != 5 {
		t.Errorf("progress reports %d, want 5 (dry run, three fetches, entry)", len(progress))
	}

	// A package two entries of a run share is fetched once per run.
	e = newRouted(t)
	serveConda(e)
	f = &fakeMicromamba{out: map[string]string{"numpy": demoDryRun, "python=3.12": `{"success":true,"actions":{"FETCH":[{"url":"BASE/` + pythonPkg + `"}]}}`}}
	res, _ = runConda(newCondaRunner(t, f, nil), condaPrefillRun(nil, "numpy", "python=3.12"), e, f)
	if entryOf(t, res, 0).State != "ok" || entryOf(t, res, 1).State != "ok" {
		t.Fatalf("run %+v", res)
	}
	if got := e.requests(); !slices.Equal(got, want) {
		t.Errorf("requests %q, want %q", got, want)
	}
}

func TestCondaEntryForeignURL(t *testing.T) {
	for name, u := range map[string]string{
		"another host":         "https://conda.anaconda.org/conda-forge/linux-64/x-1.0-0.conda",
		"another channel":      "BASE/cf/nvidia/linux-64/x-1.0-0.conda",
		"another source":       "BASE/pypi/conda-forge/linux-64/x-1.0-0.conda",
		"the endpoint, no url": "",
		"a query":              "BASE/cf/conda-forge/linux-64/x-1.0-0.conda?x=1",
		"a dot segment":        "BASE/cf/conda-forge/linux-64/../x-1.0-0.conda",
		"no package file":      "BASE/cf/conda-forge/linux-64/repodata.json",
		"too deep":             "BASE/cf/conda-forge/linux-64/a/x-1.0-0.conda",
	} {
		t.Run(name, func(t *testing.T) {
			e := newRouted(t)
			serveConda(e)
			out := `{"success":true,"actions":{"FETCH":[{"url":"BASE/` + numpyPkg + `"},{"url":"` + u + `"}]}}`
			f := &fakeMicromamba{out: map[string]string{"numpy": out}}
			r := newCondaRunner(t, f, nil)
			logs := logBuffer(r)
			res, _ := runConda(r, condaPrefillRun(nil, "numpy"), e, f)
			wantCode(t, res, 0, "mirror.prefill_resolve_failed")
			if got := e.requests(); len(got) != 0 {
				t.Errorf("requests %q, want none", got)
			}
			if got := logs.String(); !strings.Contains(got, "outside the mirror") || strings.Contains(got, "anaconda.org") || strings.Contains(got, token) {
				t.Errorf("log:\n%s", got)
			}
		})
	}
}

func TestCondaEntryCodes(t *testing.T) {
	for _, spec := range []string{"conda-forge::x", "-x", "x[build=1]", "https://example.org/x.conda", ""} {
		e := newRouted(t)
		f := &fakeMicromamba{}
		res, _ := runConda(newCondaRunner(t, f, nil), condaPrefillRun(nil, spec), e, f)
		wantCode(t, res, 0, "mirror.prefill_spec_invalid")
		if len(f.recorded()) != 0 {
			t.Errorf("spec %q: micromamba ran", spec)
		}
	}

	e := newRouted(t)
	f := &fakeMicromamba{out: map[string]string{"numpy": `{"success":true}`}}
	res, _ := runConda(newCondaRunner(t, f, func(o *Options) { o.Micromamba = "" }), condaPrefillRun(nil, "numpy"), e, f)
	wantCode(t, res, 0, "mirror.prefill_tool_missing")

	for name, srcs := range map[string][]transfer.MirrorRouteSource{
		"no conda source":        {{Name: "pypi", Type: "pypi"}},
		"no valid channel":       {{Name: "cf", Type: "conda", Config: map[string]string{"channel": "Conda Forge"}}, {Name: "nv", Type: "conda"}},
		"no valid source name":   {{Name: "CF", Type: "conda", Config: map[string]string{"channel": "conda-forge"}}},
		"reserved source name r": {{Name: "r", Type: "conda", Config: map[string]string{"channel": "conda-forge"}}},
	} {
		pr := condaPrefillRun(nil, "numpy")
		pr.Sources = srcs
		res, _ = runConda(newCondaRunner(t, f, nil), pr, e, f)
		if got := entryOf(t, res, 0); got.Code != "mirror.prefill_no_source" {
			t.Errorf("%s: entry %+v", name, got)
		}
	}

	for name, target := range map[string]map[string]string{
		"subdir":  {"conda_subdir": "win-64"},
		"python":  {"python_version": "2.7"},
		"cuda":    {"conda_cuda": "12.4.1"},
		"glibc":   {"conda_glibc": "3.1"},
		"newline": {"python_version": "3.12\n"},
	} {
		res, _ = runConda(newCondaRunner(t, f, nil), condaPrefillRun(target, "numpy"), e, f)
		if got := entryOf(t, res, 0); got.Code != "mirror.prefill_resolve_failed" {
			t.Errorf("invalid %s: entry %+v", name, got)
		}
	}
	if len(f.recorded()) != 0 {
		t.Errorf("micromamba ran: %+v", f.recorded())
	}

	r := newCondaRunner(t, f, nil)
	res = r.Run(context.Background(), condaPrefillRun(nil, "numpy"), "not-a-base", f.fetchedRecords, nil)
	wantCode(t, res, 0, "mirror.prefill_resolve_failed")

	f = &fakeMicromamba{err: map[string]error{"numpy": exitError(t, 1)}}
	res, _ = runConda(newCondaRunner(t, f, nil), condaPrefillRun(nil, "numpy"), e, f)
	wantCode(t, res, 0, "mirror.prefill_resolve_failed")

	f = &fakeMicromamba{err: map[string]error{"numpy": &os.PathError{Op: "fork/exec", Path: micromambaTool, Err: os.ErrNotExist}}}
	res, _ = runConda(newCondaRunner(t, f, nil), condaPrefillRun(nil, "numpy"), e, f)
	wantCode(t, res, 0, "mirror.prefill_tool_missing")

	// micromamba exits 0 but the output is no successful dry run.
	for name, out := range map[string]string{
		"success false": `{"success":false}`,
		"no success":    `{"actions":{}}`,
		"not JSON":      "{",
		"empty":         "",
		"trailing data": `{"success":true} {}`,
	} {
		f = &fakeMicromamba{out: map[string]string{"numpy": out}}
		res, _ = runConda(newCondaRunner(t, f, nil), condaPrefillRun(nil, "numpy"), e, f)
		if got := entryOf(t, res, 0); got.Code != "mirror.prefill_resolve_failed" {
			t.Errorf("%s: entry %+v", name, got)
		}
	}

	// A package the endpoint does not find fails the entry with that code;
	// every other fetch is still tried.
	e = newRouted(t)
	serveConda(e)
	e.set(tzdataPkg, answer{status: http.StatusNotFound})
	f = &fakeMicromamba{out: map[string]string{"numpy": demoDryRun}}
	res, _ = runConda(newCondaRunner(t, f, nil), condaPrefillRun(nil, "numpy"), e, f)
	wantCode(t, res, 0, "mirror.prefill_not_found")
	if got, want := e.requests(), []string{numpyPkg, tzdataPkg, pythonPkg}; !slices.Equal(got, want) {
		t.Errorf("requests %q, want %q", got, want)
	}
}
