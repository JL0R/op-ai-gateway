// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package prefill

import (
	"context"
	"encoding/json"
	"net/url"
	"op-ai-server-agent/internal/mirror/clientcfg"
	"op-ai-server-agent/internal/mirror/conda"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// condaSystemPath is micromamba's PATH: the system directories only, so
// nothing from the agent's own PATH is found. Without CONDA_OVERRIDE_CUDA,
// libmamba's virtual package detection would run nvidia-smi from it;
// condaEnv always sets that override.
const condaSystemPath = "/usr/local/bin:/usr/bin:/bin"

// condaSource is a conda source of the run: its name and the channel it
// serves.
type condaSource struct {
	name, channel string
}

// condaTarget is the run's target for micromamba (conda.ValidTarget).
type condaTarget struct {
	subdir, python, cuda, glibc string
}

// condaRun is what the conda entries of a run share: the private tree the
// first one prepares and the package fetches done so far.
type condaRun struct {
	started bool
	tree    string // "" until created
	sources []condaSource
	// code is what every conda entry of the run fails with ("" = the tree
	// is ready).
	code string
	// fetches are the codes of the package fetches of the run so far ("" =
	// fetched), keyed by "<source>/<store key>": each is fetched once per
	// run.
	fetches map[string]string
}

func newCondaRun() *condaRun { return &condaRun{fetches: map[string]string{}} }

// remove deletes the run's tree.
func (c *condaRun) remove() {
	if c.tree != "" {
		_ = os.RemoveAll(c.tree)
	}
}

// removeEntry deletes the package cache and prefix of the entry at index
// once its call is over, whatever its outcome: libmamba keeps its repodata
// cache (the decompressed repodata and its .solv, several hundred MB for
// conda-forge) in the package cache, and the package fetches go through the
// endpoint, never through that cache, so nothing of it is needed later.
func (c *condaRun) removeEntry(index int) {
	_ = os.RemoveAll(filepath.Join(c.tree, "pkgs-"+strconv.Itoa(index)))
	_ = os.RemoveAll(filepath.Join(c.tree, "env-"+strconv.Itoa(index)))
}

// isSource reports whether name is one of the run's conda sources.
func (c *condaRun) isSource(name string) bool {
	for _, s := range c.sources {
		if s.name == name {
			return true
		}
	}
	return false
}

// condaEntry resolves one conda entry by a micromamba dry run in a fresh
// package cache (so its FETCH list is complete; removed right after the
// call) with the tree as working directory, and fetches every package
// it names through the endpoint, returning its error code ("" = ok). Every
// fetch is tried; the entry fails with the first failure's code.
func (r *Runner) condaEntry(ctx context.Context, env *entryEnv, e transfer.MirrorPrefillEntry) string {
	srcs, tgt, code := r.condaRefusal(env, e)
	if code != "" {
		return code
	}
	c := env.conda
	if !c.started {
		c.started = true
		c.code = r.condaPrepare(env, srcs, tgt.python)
	}
	if c.code != "" {
		return c.code
	}
	mark := len(env.records())
	out, code := r.runTool(ctx, env, "micromamba", r.opts.Micromamba, c.tree, condaArgs(c.tree, e.Index, tgt.subdir, e.Spec), condaEnv(c.tree, e.Index, tgt))
	c.removeEntry(e.Index)
	env.addRecords(mark, c.isSource)
	if !env.fileDone() {
		return "" // over the report bound: the run ends
	}
	if code != "" {
		return code
	}
	pkgs, code := r.condaPackages(env, out)
	if code != "" {
		return code
	}
	return r.condaFetch(ctx, env, pkgs)
}

// condaRefusal returns the conda sources and target of an entry that can
// run, else the code of one that cannot.
func (r *Runner) condaRefusal(env *entryEnv, e transfer.MirrorPrefillEntry) ([]condaSource, condaTarget, string) {
	runID := env.run.RunID
	if !conda.ValidSpec(e.Spec) {
		r.log.Warn("mirror: prefill conda spec refused", "run", runID, "entry", e.Index)
		return nil, condaTarget{}, codeSpecInvalid
	}
	if r.opts.Micromamba == "" {
		r.log.Warn("mirror: prefill needs micromamba, which is not configured", "run", runID, "entry", e.Index)
		return nil, condaTarget{}, codeToolMissing
	}
	srcs := condaSources(env.run.Sources)
	if len(srcs) == 0 {
		return nil, condaTarget{}, codeNoSource
	}
	subdir, python, cuda, glibc, ok := conda.ValidTarget(env.run.Target)
	if !ok {
		r.log.Warn("mirror: conda prefill cannot run: the profile's conda target is not valid", "run", runID, "entry", e.Index)
		return nil, condaTarget{}, codeResolveFailed
	}
	if env.base == nil {
		r.log.Warn("mirror: conda prefill cannot run: the internal endpoint URL is not usable", "run", runID)
		return nil, condaTarget{}, codeResolveFailed
	}
	return srcs, condaTarget{subdir: subdir, python: python, cuda: cuda, glibc: glibc}, ""
}

// condaSources lists the run's conda sources with a valid name and
// channel, in run order.
func condaSources(sources []transfer.MirrorRouteSource) []condaSource {
	var out []condaSource
	for _, s := range sources {
		ch := s.Config[conda.ChannelField]
		if s.Type == typeConda && clientcfg.ValidSourceName(s.Name) && conda.ValidChannel(ch) {
			out = append(out, condaSource{name: s.Name, channel: ch})
		}
	}
	return out
}

// condaPrepare writes the run's tree with its condarc (the channels on the
// endpoint, the run token included, so the file is 0600 in a 0700 tree).
// It returns the code every conda entry of the run then fails with.
func (r *Runner) condaPrepare(env *entryEnv, srcs []condaSource, python string) string {
	runID := env.run.RunID
	base := env.base.String()
	if strings.ContainsAny(base, unquotable) {
		r.log.Warn("mirror: conda prefill cannot run: the internal endpoint URL cannot be written to the condarc", "run", runID)
		return codeResolveFailed
	}
	tree, err := newTree(r.opts.TempDir, "op-mirror-conda-")
	if err != nil {
		r.log.Warn("mirror: conda prefill could not create its directory", "run", runID, "error", logErr(err))
		return codeResolveFailed
	}
	c := env.conda
	c.tree, c.sources = tree, srcs
	if writePrivate(filepath.Join(tree, "condarc"), condarc(base, srcs, python)) != nil {
		r.log.Warn("mirror: conda prefill could not write its configuration", "run", runID)
		return codeResolveFailed
	}
	return ""
}

// condarc is the run's micromamba configuration: each conda source's
// channel on the endpoint, python pinned to the target's version when it
// names one, and the zstd repodata the adapter serves. Every value is
// double-quoted; none can hold a quote or a backslash (the source name and
// channel by their rules, the base by condaPrepare's check).
func condarc(base string, srcs []condaSource, python string) string {
	var b strings.Builder
	b.WriteString("channels:\n")
	for _, s := range srcs {
		b.WriteString(`  - "` + base + s.name + "/" + s.channel + "\"\n")
	}
	if python != "" {
		b.WriteString("pinned_packages:\n  - \"python " + python + ".*\"\n")
	}
	b.WriteString("repodata_use_zst: true\n")
	return b.String()
}

// condaArgs is micromamba's argv (after the program name): a JSON dry run
// creating spec's environment for subdir in the entry's own prefix, reading
// nothing but the tree's condarc (an rc file on the command line replaces
// every other rc source).
func condaArgs(tree string, index int, subdir, spec string) []string {
	return []string{
		"create", "--dry-run", "--json", "--yes",
		"--rc-file", filepath.Join(tree, "condarc"),
		"--prefix", filepath.Join(tree, "env-"+strconv.Itoa(index)),
		"--platform", subdir, spec,
	}
}

// condaEnv is micromamba's whole environment for the entry at index: the
// tree as home and root prefix, a package cache of the entry's own (fresh,
// so the dry run fetches every package) and the target's virtual packages.
// The prefill runs on the storage server, not the target, so the host's
// GPU must not shape the solve: CONDA_OVERRIDE_CUDA is always set, empty
// when the target names no conda_cuda (no __cuda: CPU builds; a profile
// that wants CUDA builds sets conda_cuda). CONDA_OVERRIDE_GLIBC is set only
// when the target names conda_glibc; else libmamba's own value applies
// (the host's glibc).
func condaEnv(tree string, index int, t condaTarget) []string {
	env := []string{
		"PATH=" + condaSystemPath,
		"HOME=" + tree,
		"LC_ALL=C",
		"MAMBA_ROOT_PREFIX=" + filepath.Join(tree, "root"),
		"CONDA_PKGS_DIRS=" + filepath.Join(tree, "pkgs-"+strconv.Itoa(index)),
		"MAMBA_NO_BANNER=1",
	}
	env = append(env, "CONDA_OVERRIDE_CUDA="+t.cuda)
	if t.glibc != "" {
		env = append(env, "CONDA_OVERRIDE_GLIBC="+t.glibc)
	}
	return env
}

// condaPackage is one package of a dry run: its source and its store key
// below the source ("<channel>/<subdir>/<file>").
type condaPackage struct {
	source, key string
}

// condaDryRun is the part of micromamba's dry-run JSON prefill reads.
type condaDryRun struct {
	Success bool `json:"success"`
	Actions struct {
		Fetch []condaAction `json:"FETCH"`
		Link  []condaAction `json:"LINK"`
	} `json:"actions"`
}

type condaAction struct {
	URL string `json:"url"`
}

// condaPackages reads a dry run's output and returns its packages: every
// FETCH entry and every LINK entry carrying a URL, deduplicated by URL in
// that order. A URL that is no package of a conda source of the run on the
// endpoint fails the entry. The output is bounded by the tool runner
// (execRun keeps at most maxToolStdout, 16 MiB, and fails a call past it),
// far above a dry run's JSON.
func (r *Runner) condaPackages(env *entryEnv, out []byte) ([]condaPackage, string) {
	runID, index := env.run.RunID, env.entry
	var dr condaDryRun
	switch {
	case json.Unmarshal(out, &dr) != nil:
		r.log.Warn("mirror: conda prefill could not read the dry run output", "run", runID, "entry", index)
		return nil, codeResolveFailed
	case !dr.Success:
		r.log.Warn("mirror: conda prefill dry run did not succeed", "run", runID, "entry", index)
		return nil, codeResolveFailed
	}
	actions := dr.Actions.Fetch
	for _, a := range dr.Actions.Link {
		if a.URL != "" {
			actions = append(actions, a)
		}
	}
	var pkgs []condaPackage
	seen := map[string]bool{}
	for _, a := range actions {
		if seen[a.URL] {
			continue
		}
		seen[a.URL] = true
		p, ok := condaPackageOf(env.base.String(), env.conda.sources, a.URL)
		if !ok {
			// The URL is not logged: a channel URL may carry credentials.
			r.log.Warn("mirror: conda prefill dry run names a package outside the mirror", "run", runID, "entry", index)
			return nil, codeResolveFailed
		}
		pkgs = append(pkgs, p)
	}
	return pkgs, ""
}

// condaPackageOf maps a package URL to its package: the URL must start with
// <base><source>/<channel>/ of one of srcs and continue with one escaped
// "<subdir>/<file>" of valid parts, without a query or fragment.
func condaPackageOf(base string, srcs []condaSource, u string) (condaPackage, bool) {
	for _, s := range srcs {
		rest, ok := strings.CutPrefix(u, base+s.name+"/"+s.channel+"/")
		if !ok {
			continue
		}
		if strings.ContainsAny(rest, "?#") {
			return condaPackage{}, false
		}
		decoded, err := url.PathUnescape(rest)
		if err != nil {
			return condaPackage{}, false
		}
		subdir, fn, ok := strings.Cut(decoded, "/")
		if !ok || !conda.ValidSubdir(subdir) || !conda.ValidFilename(fn) {
			return condaPackage{}, false
		}
		return condaPackage{source: s.name, key: s.channel + "/" + decoded}, true
	}
	return condaPackage{}, false
}

// condaFetch fetches the packages through the endpoint, publishing progress
// after each, and returns the first failure's code.
func (r *Runner) condaFetch(ctx context.Context, env *entryEnv, pkgs []condaPackage) string {
	first := ""
	for _, p := range pkgs {
		if ctx.Err() != nil {
			return ""
		}
		if code := r.condaFetchPackage(ctx, env, p); code != "" && first == "" {
			first = code
		}
		if ctx.Err() != nil {
			return ""
		}
		if !env.fileDone() {
			return first // over the report bound: the run ends
		}
	}
	return first
}

// condaFetchPackage fetches p (once per run; the adapter verifies it) and
// returns the fetch's code.
func (r *Runner) condaFetchPackage(ctx context.Context, env *entryEnv, p condaPackage) string {
	c := env.conda
	id := p.source + "/" + p.key
	if code, done := c.fetches[id]; done {
		return code
	}
	holder, code := r.fetchArtifact(ctx, env.run.RunID, env.base.String()+id, nil)
	c.fetches[id] = code
	if code == "" {
		env.arts.add(p.source, holder, p.key)
	}
	return code
}
