// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package runtime

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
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
// of this host's list separator, which would split it into two entries. A
// failure is a dependency mismatch of class "unexpected file".
func checkLibraryDirs(dirs []string) error {
	for _, d := range dirs {
		if d == "" || !filepath.IsAbs(d) || filepath.Clean(d) != d || strings.ContainsRune(d, os.PathListSeparator) {
			return dependencyClass("unexpected file")
		}
	}
	return nil
}

// dependencyClass is a dependency mismatch the runtime finds itself: a bare
// failure class carrying codeDependencyMismatch.
type dependencyClass string

func (c dependencyClass) Error() string       { return string(c) }
func (c dependencyClass) ReasonClass() string { return string(c) }
func (dependencyClass) ErrorCode() string     { return codeDependencyMismatch }

// isDependencyMismatch reports whether a resolver failure is about a shared
// package (an error whose ErrorCode() is codeDependencyMismatch, as the
// install ledger's is) rather than the started binary's own package.
func isDependencyMismatch(err error) bool {
	var c interface{ ErrorCode() string }
	return errors.As(err, &c) && c.ErrorCode() == codeDependencyMismatch
}

// dependencyRefusal is the not_permitted verdict of a failed resolve, never
// naming a path or the resolver's own wording: a shared package's failure is
// codeDependencyMismatch with the class (dependencyMismatchRefusalOf); the
// started binary's own package failing is exactly the opt-in path's refusal
// (installedVerifyFailure), without a code.
func dependencyRefusal(err error) (msg, code string) {
	if isDependencyMismatch(err) {
		return dependencyMismatchRefusalOf(err), codeDependencyMismatch
	}
	return installedVerifyFailure(err).Error(), ""
}

// dependencyMismatchRefusalOf is the not_permitted message of a start whose
// shared packages failed: the code and the failure class (installedReason's
// allowlist), never a path or the resolver's own wording.
func dependencyMismatchRefusalOf(err error) string {
	return fmt.Sprintf("runtime: a shared package the binary depends on failed verification (%s): %s", codeDependencyMismatch, installedReason(err))
}

// resolvesDependencies reports whether a start of spec asks the resolver at
// all: only a native spec, only under a configured resolver. A WSL spec never
// does (WSL targets get no shared packages).
func (p LocalPolicy) resolvesDependencies(spec Spec) bool {
	return p.Dependencies != nil && !spec.IsWSL()
}

// cmdDependenciesResolved carries one off-owner resolve (requestDependencies)
// back to the owner: the binary it was for, the library dirs (nil: none) and
// the failure.
type cmdDependenciesResolved struct {
	key  string
	dirs []string
	err  error
}

func (cmdDependenciesResolved) isCommand() {}

// dependencyResult is a successful resolve handed to the instances that
// waited for it (specState.depsReady), for the one admission its answer
// wakes.
type dependencyResult struct {
	dirs []string
}

// heldForDependencies is admitAndStart's step, after Permit let the start
// through, and reports whether it held st back. It sets st.libDirs to the
// dirs startProcess injects (nil for none).
//
// Every start of a ledger file is verified on its own (spec C5, ruling R18):
// the resolver's cheap, in-memory InstalledFile decides on the owner whether
// the binary is a file of an installed package at all -- a binary that is
// not starts at once, unresolved, its environment untouched. A ledger file
// waits for a resolve (requestDependencies), which re-verifies the binary's
// whole package and every shared package it depends on through the ledger's
// hash cache (keyed by file identity, size, mtime and ctime) and may hash
// them on a cold cache, so it runs off the owner like an installed binary's
// verification: the instance waits before admission, queued, state
// untouched, nothing evicted, and the answer re-asks it with the result
// (st.depsReady), which this very admission consumes. No result outlives the
// wake it was handed to, so no start reuses another start's verification. A
// burst instance waits for its own resolve too: there is no result it could
// be refused in favour of.
func (o *owner) heldForDependencies(st *specState, specID string) bool {
	st.libDirs = nil
	ready := st.depsReady
	st.depsReady = nil
	if !o.policy.resolvesDependencies(st.spec) {
		return false
	}
	if ready != nil {
		st.libDirs = ready.dirs
		return false
	}
	if !o.policy.Dependencies.InstalledFile(st.spec.Binary) {
		return false
	}
	o.requestDependencies(st.spec.Binary)
	st.waitingOnDeps = true
	st.decidedTurn = 0
	slog.Debug("runtime: instance waits for the verification of its installed package and shared libraries", "spec", specID)
	return true
}

// requestDependencies starts the resolve of binary key off the owner, unless
// one is already running for it: instances that wait for one binary at the
// same time share it. Like requestInstalledVerify's check the goroutine is
// not tracked in the manager's WaitGroup (a cold resolve reads whole
// packages and cannot be cancelled; Close must not wait for it); it touches
// only the resolver, which is safe for concurrent use, and postCmd.
func (o *owner) requestDependencies(key string) {
	r := o.policy.Dependencies
	if o.closing || r == nil || o.depsInFlight[key] {
		return
	}
	if o.depsInFlight == nil {
		o.depsInFlight = make(map[string]bool)
	}
	o.depsInFlight[key] = true
	m := o.m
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
		m.postCmd(cmdDependenciesResolved{key: key, dirs: dirs, err: err})
	}()
}

// handleDependenciesResolved takes a resolve's answer on the owner. A
// failure refuses every instance waiting for that binary not_permitted
// (dependencyRefusal). Success hands the result to each waiter and re-asks
// them through the ordinary admission wake, whose Permit runs again in the
// turn that starts the process; a result not consumed by that wake is
// dropped.
func (o *owner) handleDependenciesResolved(c cmdDependenciesResolved) {
	delete(o.depsInFlight, c.key)
	if o.closing {
		return
	}
	waits := func(st *specState) bool {
		return st.waitingOnDeps && st.proc == nil && o.policy.resolvesDependencies(st.spec) && st.spec.Binary == c.key
	}
	if c.err != nil {
		o.refuseDependencyWaiters(waits, c.err)
		return
	}
	// A waiter no longer wanted is not re-asked: its wait is over. Collected
	// before the wake, which may hold a re-asked one back again.
	var over []*specState
	for _, st := range o.specs {
		if !waits(st) {
			continue
		}
		st.depsReady = &dependencyResult{dirs: c.dirs}
		if !wantsWake(st) {
			over = append(over, st)
		}
	}
	o.wakeAdmission(func(st *specState) bool { return waits(st) && wantsWake(st) })
	for _, st := range o.specs {
		st.depsReady = nil // only the wake it was handed to may use it
	}
	for _, st := range over {
		st.waitingOnDeps = false
	}
}

// refuseDependencyWaiters is handleDependenciesResolved's failure path:
// every instance waits selects stops waiting, and each one still wanted up
// is refused with dependencyRefusal's verdict.
func (o *owner) refuseDependencyWaiters(waits func(*specState) bool, err error) {
	msg, code := dependencyRefusal(err)
	slog.Warn("runtime: an installed package or a shared package it depends on failed verification; refusing its start",
		"code", code, "class", installedReason(err))
	for _, st := range o.specs {
		if !waits(st) {
			continue
		}
		st.waitingOnDeps = false
		if o.wantsUp(st) {
			o.setNotPermittedCode(st, msg, code)
		}
	}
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
