// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package runtime

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"time"
)

// Shared libraries of a started binary (storage-servers section 18): a
// binary whose package depends on shared packages (the install ledger's
// dependencies, ADR-153) starts with their library directories prepended to
// the platform's library search path. The directories come from the
// operator-side DependencyResolver (the install ledger, which re-verifies
// each shared package for the start); the gateway can name none of them.

// codeDependencyMismatch is the stable code of a start refused because a
// shared package the binary depends on is missing or changed (the install
// ledger's CodeDependencyMismatch, which this package cannot import).
const codeDependencyMismatch = "runtime.dependency_mismatch"

// libraryPathVar names goos's library search path variable and its list
// separator: PATH with ";" on windows (the DLL search order reads it after
// the application and system directories), DYLD_LIBRARY_PATH on darwin,
// LD_LIBRARY_PATH on linux and every other Unix, each with ":".
func libraryPathVar(goos string) (name, sep string) {
	switch goos {
	case "windows":
		return "PATH", ";"
	case "darwin":
		return "DYLD_LIBRARY_PATH", ":"
	}
	return "LD_LIBRARY_PATH", ":"
}

// injectLibraryDirs returns env with dirs prepended to goos's library path
// variable (libraryPathVar), the existing value kept after them. On windows
// the key is matched case-insensitively and its spelling kept; elsewhere
// exactly. The last matching entry is the one edited (os/exec keeps the
// last of duplicate keys). A dir already in the value (on windows compared
// case-insensitively), listed twice or empty is added once or not at all;
// an empty existing value gives no trailing separator; no variable yet
// appends one. With nothing to add env is returned as it is. env itself is
// never written.
func injectLibraryDirs(env []string, goos string, dirs []string) []string {
	idx, entry, _, ok := libraryPathEdit(env, goos, dirs)
	if !ok {
		return env
	}
	out := slices.Clone(env)
	if idx < 0 {
		return append(out, entry)
	}
	out[idx] = entry
	return out
}

// libraryPathEdit computes injectLibraryDirs' change: the index of the entry
// to replace (-1: append), the new entry, and how many bytes were inserted
// in front of the old value (to shift that entry's secret spans). ok is
// false when there is nothing to add.
func libraryPathEdit(env []string, goos string, dirs []string) (idx int, entry string, shift int, ok bool) {
	name, sep := libraryPathVar(goos)
	fold := goos == "windows"
	idx, key, old := -1, name, ""
	for i, kv := range env {
		k, v, found := strings.Cut(kv, "=")
		if found && (k == name || (fold && strings.EqualFold(k, name))) {
			idx, key, old = i, k, v
		}
	}
	var add []string
	present := strings.Split(old, sep)
	for _, d := range dirs {
		if d == "" || listHasDir(present, d, fold) || listHasDir(add, d, fold) {
			continue
		}
		add = append(add, d)
	}
	if len(add) == 0 {
		return 0, "", 0, false
	}
	prefix := strings.Join(add, sep)
	if old != "" {
		prefix += sep
	}
	return idx, key + "=" + prefix + old, len(prefix), true
}

// listHasDir reports whether list holds d (ASCII case-insensitively when
// fold).
func listHasDir(list []string, d string, fold bool) bool {
	return slices.ContainsFunc(list, func(e string) bool { return e == d || (fold && strings.EqualFold(e, d)) })
}

// withLibraryDirs is injectLibraryDirs applied to an expansion, keeping its
// index-aligned bookkeeping right: an edited entry keeps its provenance
// (envFromSpec) and its secret spans move with its value; an appended entry
// is agent-provided and carries none. So the reported command and the log
// masker see exactly the environment that is exec'd. ex itself is not
// written.
func (ex expandedSpec) withLibraryDirs(goos string, dirs []string) expandedSpec {
	idx, entry, shift, ok := libraryPathEdit(ex.env, goos, dirs)
	if !ok {
		return ex
	}
	env, spans, fromSpec := slices.Clone(ex.env), slices.Clone(ex.envSpans), slices.Clone(ex.envFromSpec)
	if idx < 0 {
		env = append(env, entry)
		spans = append(spans, nil)
		fromSpec = append(fromSpec, false)
		ex.env, ex.envSpans, ex.envFromSpec = env, spans, fromSpec
		return ex
	}
	env[idx] = entry
	if idx < len(spans) && len(spans[idx]) > 0 {
		moved := make([]secretSpan, len(spans[idx]))
		for i, sp := range spans[idx] {
			sp.start += shift
			sp.end += shift
			moved[i] = sp
		}
		spans[idx] = moved
	}
	ex.env, ex.envSpans, ex.envFromSpec = env, spans, fromSpec
	return ex
}

// checkLibraryDirs is the runtime's own check of a resolver's answer, on top
// of the ledger's (which keeps every directory below its install
// directories' .shared tree): each dir is absolute, already clean and free
// of this host's list separator, which would split it into two entries.
func checkLibraryDirs(dirs []string) error {
	for _, d := range dirs {
		if d == "" || !filepath.IsAbs(d) || filepath.Clean(d) != d || strings.ContainsRune(d, os.PathListSeparator) {
			return installedClass("unexpected file")
		}
	}
	return nil
}

// dependencyMismatchRefusalOf is the not_permitted message of a start whose
// shared packages failed: the code and the failure class (installedReason's
// allowlist), never a path or the resolver's own wording.
func dependencyMismatchRefusalOf(err error) string {
	return fmt.Sprintf("runtime: a shared package the binary depends on failed verification (%s): %s", codeDependencyMismatch, installedReason(err))
}

// resolvesDependencies reports whether a start of spec resolves its
// binary's shared libraries first: only a native spec, only under a
// configured resolver. A WSL spec never does (WSL targets get no shared
// packages).
func (p LocalPolicy) resolvesDependencies(spec Spec) bool {
	return p.Dependencies != nil && !spec.IsWSL()
}

// clockNow is p's clock (p.now, time.Now when unset), the one fresh() reads.
func (p LocalPolicy) clockNow() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// cmdDependenciesResolved carries one off-owner dependency resolve
// (requestDependencies) back to the owner: the binary it was for, the
// library dirs (nil: none), the failure, and when the resolve ended.
type cmdDependenciesResolved struct {
	key  string
	dirs []string
	err  error
	end  time.Time
}

func (cmdDependenciesResolved) isCommand() {}

// dependencyResult is a successful resolve kept on the owner
// (owner.depsResolved): the dirs and when the resolve ended.
type dependencyResult struct {
	dirs []string
	end  time.Time
}

// heldForDependencies is admitAndStart's step, after Permit let the start
// through, for an instance whose binary's shared libraries must be resolved
// (LocalPolicy.resolvesDependencies), and reports whether it held st back.
// It sets st.libDirs to the dirs startProcess injects (nil for none).
//
// The resolve re-verifies every shared package the binary depends on and
// may hash all of them on a cold cache, so it runs off the owner
// (requestDependencies), exactly like an installed binary's verification
// (heldForInstalledVerify): the instance waits for its answer here, before
// admission -- queued, state untouched, nothing evicted -- and the answer
// re-asks it (handleDependenciesResolved). A successful result lets starts
// of that binary go for installedVerifyFreshness after it ended, the same
// window as the binary's own verification. A BURST instance does not wait: it
// is refused at once with ErrInstanceNoCapacity and the resolve is started
// all the same.
func (o *owner) heldForDependencies(st *specState, specID string) bool {
	st.libDirs = nil
	if !o.policy.resolvesDependencies(st.spec) {
		return false
	}
	key := st.spec.Binary
	if res, ok := o.depsResolved[key]; ok && o.policy.fresh(res.end, installedVerifyFreshness) {
		st.libDirs = res.dirs
		return false
	}
	o.requestDependencies(key)
	if st.burst() {
		slog.Debug("runtime: burst instance refused: its shared libraries need verification", "spec", specID)
		o.failPending(st, ErrInstanceNoCapacity)
		return true
	}
	st.waitingOnDeps = true
	st.decidedTurn = 0
	slog.Debug("runtime: instance waits for the verification of its shared libraries", "spec", specID)
	return true
}

// requestDependencies starts the resolve of binary key off the owner, unless
// one is already running for it: however many instances wait for one
// binary, it is resolved once. Like requestInstalledVerify's check the
// goroutine is not tracked in the manager's WaitGroup (a cold resolve reads
// whole packages and cannot be cancelled; Close must not wait for it); it
// touches only the resolver, which is safe for concurrent use, and postCmd.
func (o *owner) requestDependencies(key string) {
	r := o.policy.Dependencies
	if o.closing || r == nil || o.depsInFlight[key] {
		return
	}
	if o.depsInFlight == nil {
		o.depsInFlight = make(map[string]bool)
	}
	o.depsInFlight[key] = true
	m, p := o.m, o.policy
	go func() {
		if m.closing.Load() {
			return // nothing will start any more
		}
		dirs, err := r.LibraryDirs(key)
		if err == nil {
			err = checkLibraryDirs(dirs)
		}
		if err != nil {
			dirs = nil
		}
		m.postCmd(cmdDependenciesResolved{key: key, dirs: dirs, err: err, end: p.clockNow()})
	}()
}

// handleDependenciesResolved takes a resolve's answer on the owner. A
// failure refuses every instance waiting for that binary, not_permitted
// with codeDependencyMismatch and the failure class (never a path), and
// forgets any earlier result. Success keeps the result (pruning those that
// aged out) and re-asks the waiters through the ordinary admission wake,
// whose Permit runs again in the turn that starts the process.
func (o *owner) handleDependenciesResolved(c cmdDependenciesResolved) {
	delete(o.depsInFlight, c.key)
	if o.closing {
		return
	}
	waits := func(st *specState) bool {
		return st.waitingOnDeps && st.proc == nil && o.policy.resolvesDependencies(st.spec) && st.spec.Binary == c.key
	}
	if c.err != nil {
		delete(o.depsResolved, c.key)
		o.refuseDependencyWaiters(waits, c.err)
		return
	}
	o.keepDependencyResult(c)
	// A waiter no longer wanted is not re-asked: its wait is over. Collected
	// before the wake, which may hold a re-asked one back again.
	var over []*specState
	for _, st := range o.specs {
		if waits(st) && !wantsWake(st) {
			over = append(over, st)
		}
	}
	o.wakeAdmission(func(st *specState) bool { return waits(st) && wantsWake(st) })
	for _, st := range over {
		st.waitingOnDeps = false
	}
}

// refuseDependencyWaiters is handleDependenciesResolved's failure path:
// every instance waits selects stops waiting, and each one still wanted up
// is refused not_permitted with codeDependencyMismatch.
func (o *owner) refuseDependencyWaiters(waits func(*specState) bool, err error) {
	msg := dependencyMismatchRefusalOf(err)
	slog.Warn("runtime: a shared package a binary depends on failed verification; refusing its start",
		"code", codeDependencyMismatch, "class", installedReason(err))
	for _, st := range o.specs {
		if !waits(st) {
			continue
		}
		st.waitingOnDeps = false
		if o.wantsUp(st) {
			o.setNotPermittedCode(st, msg, codeDependencyMismatch)
		}
	}
}

// keepDependencyResult stores a successful resolve, dropping the results
// that aged out of installedVerifyFreshness (bounded to the binaries started
// within the window).
func (o *owner) keepDependencyResult(c cmdDependenciesResolved) {
	if o.depsResolved == nil {
		o.depsResolved = make(map[string]dependencyResult)
	}
	for k, res := range o.depsResolved {
		if !o.policy.fresh(res.end, installedVerifyFreshness) {
			delete(o.depsResolved, k)
		}
	}
	o.depsResolved[c.key] = dependencyResult{dirs: c.dirs, end: c.end}
}

// injectStartLibraryDirs applies st.libDirs (heldForDependencies) to the
// expansion of a native start on this host, logging the directories
// injected (never the variable's value: the rest of it is the agent's or
// the spec's).
func injectStartLibraryDirs(ex expandedSpec, spec Spec, dirs []string) expandedSpec {
	if len(dirs) == 0 || spec.IsWSL() {
		return ex
	}
	name, _ := libraryPathVar(goruntime.GOOS)
	slog.Info("runtime: starting with shared library directories", "spec", spec.ID, "variable", name, "dirs", dirs)
	return ex.withLibraryDirs(goruntime.GOOS, dirs)
}
