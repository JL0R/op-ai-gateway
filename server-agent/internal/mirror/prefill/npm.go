// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package prefill

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/clientcfg"
	"op-ai-server-agent/internal/mirror/npm"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const (
	// npmSystemPath follows npm's own directory in its PATH (node is
	// usually beside npm; else a system directory has it).
	npmSystemPath = "/usr/local/bin:/usr/bin:/bin"
	// npmPackageJSON is each entry's project: nothing but the spec npm adds.
	npmPackageJSON = `{"name":"op-mirror-prefill","version":"0.0.0","private":true}`
	// The target an absent npm_os / npm_cpu means.
	defaultNPMOS  = "linux"
	defaultNPMCPU = "x64"
)

// maxLockfileBytes bounds the package-lock.json read (64 MiB); a var so a
// test can lower it.
var maxLockfileBytes = 64 << 20

// npmRun is what the npm entries of a run share: the private tree the first
// one prepares and the fetches done so far.
type npmRun struct {
	started bool
	tree    string   // "" until created
	env     []string // npm's whole environment
	src     string   // the npm source the tree's npmrc points at
	// code is what every npm entry of the run fails with ("" = the tree is
	// ready).
	code string
	// tarballs and docs are the codes of the tarball and abbreviated
	// packument fetches of the run so far ("" = fetched), keyed by store
	// key and package name: each is fetched once per run.
	tarballs map[string]string
	docs     map[string]string
}

func newNPMRun() *npmRun {
	return &npmRun{tarballs: map[string]string{}, docs: map[string]string{}}
}

// remove deletes the run's tree.
func (n *npmRun) remove() {
	if n.tree != "" {
		_ = os.RemoveAll(n.tree)
	}
}

// npmEntry resolves one npm entry's lockfile (npm running with the tree as
// working directory) and fetches its tarballs and abbreviated packuments,
// returning its error code ("" = ok). Every fetch is tried; the entry
// fails with the first failure's code.
func (r *Runner) npmEntry(ctx context.Context, env *entryEnv, e transfer.MirrorPrefillEntry) string {
	src, code := r.npmRefusal(env, e)
	if code != "" {
		return code
	}
	n := env.npm
	if !n.started {
		n.started = true
		n.code = r.npmPrepare(env, src)
	}
	if n.code != "" {
		return n.code
	}
	prefix := filepath.Join(n.tree, "e"+strconv.Itoa(e.Index))
	if err := os.Mkdir(prefix, 0o700); err != nil || writePrivate(filepath.Join(prefix, "package.json"), npmPackageJSON) != nil {
		r.log.Warn("mirror: npm prefill could not write the entry's project", "run", env.run.RunID, "entry", e.Index)
		return codeResolveFailed
	}
	mark := len(env.records())
	_, code = r.runTool(ctx, env, "npm", r.opts.NPM, n.tree, npmArgs(prefix, e.Spec), n.env)
	env.addRecords(mark, func(source string) bool { return source == n.src })
	if !env.fileDone() {
		return "" // over the report bound: the run ends
	}
	if code != "" {
		return code
	}
	pkgs, code := r.npmLockfile(env, filepath.Join(prefix, "package-lock.json"))
	if code != "" {
		return code
	}
	return r.npmFetch(ctx, env, pkgs)
}

// npmRefusal returns the npm source of an entry that can run, else the
// code of one that cannot.
func (r *Runner) npmRefusal(env *entryEnv, e transfer.MirrorPrefillEntry) (src, code string) {
	runID := env.run.RunID
	if !npm.ValidSpec(e.Spec) {
		r.log.Warn("mirror: prefill npm spec refused", "run", runID, "entry", e.Index)
		return "", codeSpecInvalid
	}
	if r.opts.NPM == "" {
		r.log.Warn("mirror: prefill needs npm, which is not configured", "run", runID, "entry", e.Index)
		return "", codeToolMissing
	}
	if src = primarySource(env.run.Sources, typeNPM); src == "" {
		return "", codeNoSource
	}
	if env.base == nil {
		r.log.Warn("mirror: npm prefill cannot run: the internal endpoint URL is not usable", "run", runID)
		return "", codeResolveFailed
	}
	return src, ""
}

// npmPrepare writes the run's tree: npmrc (the registry: src on the
// endpoint, the run token included, so the file is 0600 in a 0700 tree)
// and an empty global npmrc. It returns the code every npm entry of the
// run then fails with.
func (r *Runner) npmPrepare(env *entryEnv, src string) string {
	runID := env.run.RunID
	if !clientcfg.ValidSourceName(src) {
		r.log.Warn("mirror: npm prefill cannot run: the npm source name is not valid", "run", runID)
		return codeResolveFailed
	}
	tree, err := newTree(r.opts.TempDir, "op-mirror-npm-")
	if err != nil {
		r.log.Warn("mirror: npm prefill could not create its directory", "run", runID, "error", logErr(err))
		return codeResolveFailed
	}
	n := env.npm
	n.tree, n.src = tree, src
	userConfig, globalConfig := filepath.Join(tree, "npmrc"), filepath.Join(tree, "npmrc-global")
	if writePrivate(userConfig, "registry="+env.base.String()+src+"/\n") != nil || writePrivate(globalConfig, "") != nil {
		r.log.Warn("mirror: npm prefill could not write its configuration", "run", runID)
		return codeResolveFailed
	}
	n.env = []string{
		"PATH=" + filepath.Dir(r.opts.NPM) + ":" + npmSystemPath,
		"HOME=" + tree,
		"LC_ALL=C",
		"npm_config_userconfig=" + userConfig,
		"npm_config_globalconfig=" + globalConfig,
		"npm_config_cache=" + filepath.Join(tree, "cache"),
		"npm_config_update_notifier=false",
	}
	return ""
}

// npmArgs is npm's argv (after the program name): a lockfile-only install
// of spec into the project at prefix, running no scripts and asking no
// audit or funding service.
func npmArgs(prefix, spec string) []string {
	return []string{"install", "--package-lock-only", "--ignore-scripts", "--no-audit", "--no-fund", "--prefix", prefix, spec}
}

// npmPackage is one installable package of a lockfile.
type npmPackage struct {
	tarball string // the tarball's store key below the npm source
	name    string // the package name its packument is under
}

// lockPackage is the part of a package-lock.json "packages" entry prefill
// reads.
type lockPackage struct {
	Name     string     `json:"name"` // set when it differs from the folder (an alias)
	Resolved string     `json:"resolved"`
	Link     bool       `json:"link"`
	InBundle bool       `json:"inBundle"`
	OS       stringList `json:"os"`
	CPU      stringList `json:"cpu"`
}

// stringList is a JSON list of strings or a single string (npm accepts
// both for os and cpu); null is no list.
type stringList []string

func (l *stringList) UnmarshalJSON(raw []byte) error {
	if string(raw) == "null" {
		*l = nil
		return nil
	}
	var one string
	if json.Unmarshal(raw, &one) == nil {
		*l = []string{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err != nil {
		return err
	}
	*l = many
	return nil
}

// errNoPackages: a lockfile without a "packages" section (one npm before 7
// writes).
var errNoPackages = errors.New("prefill: the lockfile has no packages section")

// errLockfileTooLarge: a lockfile over maxLockfileBytes.
var errLockfileTooLarge = errors.New("prefill: the lockfile is too large")

// npmLockfile reads the entry's lockfile and returns its installable
// packages in sorted key order: each "node_modules/" entry with a resolved
// tarball, not a link, not bundled, and installable on the run's target.
// A tarball outside the npm source on the endpoint, or a resolved package
// not below node_modules, fails the entry.
func (r *Runner) npmLockfile(env *entryEnv, path string) ([]npmPackage, string) {
	runID, index := env.run.RunID, env.entry
	packages, err := readLockfile(path)
	if err != nil {
		r.log.Warn("mirror: npm prefill could not read the lockfile", "run", runID, "entry", index, "error", logErr(err))
		return nil, codeResolveFailed
	}
	targetOS, targetCPU := npmTarget(env.run.Target)
	prefixes := [2]string{env.base.String() + env.npm.src + "/", "http://" + npm.FallbackHost + "/" + env.npm.src + "/"}
	var out []npmPackage
	for _, key := range slices.Sorted(maps.Keys(packages)) {
		lp := packages[key]
		if lp.Resolved == "" || lp.Link || lp.InBundle {
			continue
		}
		folder, ok := lockFolder(key)
		if !ok {
			// npm installs every registry package below node_modules: one
			// elsewhere means npm saw the project under another path.
			r.log.Warn("mirror: npm prefill lockfile lists a package outside node_modules", "run", runID, "entry", index, "package", key)
			return nil, codeResolveFailed
		}
		if !npmAllows(lp.OS, targetOS) || !npmAllows(lp.CPU, targetCPU) {
			continue
		}
		p, ok := npmLockPackage(lp, folder, prefixes)
		if !ok {
			// The URL is not logged: a registry URL may carry credentials.
			r.log.Warn("mirror: npm prefill lockfile names a tarball outside the mirror", "run", runID, "entry", index, "package", key)
			return nil, codeResolveFailed
		}
		out = append(out, p)
	}
	return out, ""
}

// readLockfile reads the "packages" section of a lockfile of at most
// maxLockfileBytes.
func readLockfile(path string) (map[string]lockPackage, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, int64(maxLockfileBytes)+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxLockfileBytes {
		return nil, errLockfileTooLarge
	}
	var lock struct {
		Packages map[string]lockPackage `json:"packages"`
	}
	if err := json.Unmarshal(raw, &lock); err != nil {
		return nil, err
	}
	if lock.Packages == nil {
		return nil, errNoPackages
	}
	return lock.Packages, nil
}

// lockFolder is the folder name of a "packages" key below node_modules (the
// part after its last "node_modules/", "@scope/name" kept); false for the
// root project and anything not installed below node_modules.
func lockFolder(key string) (string, bool) {
	if !strings.HasPrefix(key, nodeModulesDir) {
		return "", false
	}
	return key[strings.LastIndex(key, nodeModulesDir)+len(nodeModulesDir):], true
}

// npmLockPackage is the tarball and package name of a lockfile entry
// installed in folder: the tarball's path is its resolved URL minus one of
// prefixes (the source on the endpoint, else the fallback base a packument
// answered without X-OP-Mirror-Base carries), and must be a package's
// tarball; the name is the entry's own (an alias's real package), else the
// folder.
func npmLockPackage(lp lockPackage, folder string, prefixes [2]string) (npmPackage, bool) {
	var rest string
	ok := false
	for _, p := range prefixes {
		if rest, ok = strings.CutPrefix(lp.Resolved, p); ok {
			break
		}
	}
	if !ok || strings.ContainsAny(rest, "?#") {
		return npmPackage{}, false
	}
	key, ok := npmTarballKey(rest)
	name := lp.Name
	if name == "" {
		name = folder
	}
	return npmPackage{tarball: key, name: name}, ok && npm.ValidName(name)
}

// npmTarballKey decodes the escaped path of a tarball below the source to
// its store key (npm.TarballPath); false when it is no tarball path.
func npmTarballKey(escaped string) (string, bool) {
	key, err := url.PathUnescape(escaped)
	if err != nil {
		return "", false
	}
	_, _, ok := npm.SplitTarballPath(key)
	return key, ok
}

// npmTarget is the run's npm os and cpu, with their defaults.
func npmTarget(target map[string]string) (targetOS, targetCPU string) {
	return firstNonEmpty(target[npm.TargetOS], defaultNPMOS), firstNonEmpty(target[npm.TargetCPU], defaultNPMCPU)
}

// npmAllows applies npm's os/cpu rule (npm-install-checks) to v: an empty
// list and the list ["any"] allow every value; otherwise a list naming "!v"
// excludes it, and a list with any plain item must name v.
func npmAllows(list []string, v string) bool {
	if len(list) == 1 && list[0] == "any" {
		return true
	}
	plain, named := false, false
	for _, item := range list {
		if neg, ok := strings.CutPrefix(item, "!"); ok {
			if neg == v {
				return false
			}
			continue
		}
		plain = true
		named = named || item == v
	}
	return named || !plain
}

// npmFetch fetches the packages' tarballs, then the abbreviated packument
// of each package name, through the endpoint, publishing progress after
// each. Each is fetched once per run; a fetch an earlier entry did counts
// with its code. It returns the first failure's code.
func (r *Runner) npmFetch(ctx context.Context, env *entryEnv, pkgs []npmPackage) string {
	first := ""
	var names []string
	seen := map[string]bool{}
	for _, p := range pkgs {
		if !seen[p.name] {
			seen[p.name] = true
			names = append(names, p.name)
		}
	}
	steps := make([]func() string, 0, len(pkgs)+len(names))
	for _, p := range pkgs {
		steps = append(steps, func() string { return r.npmTarball(ctx, env, p.tarball) })
	}
	for _, name := range names {
		steps = append(steps, func() string { return r.npmDoc(ctx, env, name) })
	}
	for _, step := range steps {
		if ctx.Err() != nil {
			return ""
		}
		if code := step(); code != "" && first == "" {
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

// npmTarball fetches the tarball at store key (once per run) and returns
// the fetch's code.
func (r *Runner) npmTarball(ctx context.Context, env *entryEnv, key string) string {
	n := env.npm
	if code, done := n.tarballs[key]; done {
		return code
	}
	holder, code := r.fetchArtifact(ctx, env.run.RunID, env.base.String()+n.src+"/"+key, nil)
	n.tarballs[key] = code
	if code == "" {
		env.arts.add(n.src, holder, key)
	}
	return code
}

// npmDoc fetches the abbreviated packument of name (once per run) and
// returns the fetch's code. It is reported under the key the answer names
// (X-OP-Mirror-Key: the full packument when that was served instead), else
// under its request path.
func (r *Runner) npmDoc(ctx context.Context, env *entryEnv, name string) string {
	n := env.npm
	if code, done := n.docs[name]; done {
		return code
	}
	path := npm.CorgiPrefix + name
	ans, code := r.fetchDoc(ctx, env.run.RunID, env.base.String()+n.src+"/"+path, http.Header{"Accept": {npm.AcceptCorgi}}, 0)
	n.docs[name] = code
	if code == "" {
		env.arts.add(n.src, ans.header.Get(mirror.HeaderHolder), firstNonEmpty(ans.header.Get(mirror.HeaderKey), path))
	}
	return code
}

// nodeModulesDir is the lockfile key prefix of an installed package.
const nodeModulesDir = "node_modules/"
