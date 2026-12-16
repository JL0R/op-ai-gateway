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
	"time"
)

// Shared libraries of a started binary (storage-servers section 18): a
// binary whose package depends on shared packages (the install ledger's
// dependencies, ADR-154) starts with their library directories prepended to
// the platform's library search path. The directories come from the
// operator-side DependencyResolver (the install ledger, which re-verifies
// each shared package for the start); the gateway can name none of them.

// codeDependencyMismatch is the stable code of a start refused because a
// shared package the binary depends on is missing or changed (the install
// ledger's CodeDependencyMismatch, which this package cannot import).
const codeDependencyMismatch = "runtime.dependency_mismatch"

// libraryPathVar names goos's library search path variable and its list
// separator: PATH with ";" on windows, DYLD_LIBRARY_PATH on darwin,
// LD_LIBRARY_PATH on linux and every other Unix, each with ":".
//
// Limits of the variable, which the runtime cannot lift: on windows the DLL
// search order reads PATH after the application directory, the system
// directories and, under SafeDllSearchMode, the current directory (the
// spec's work_dir); a process that calls SetDefaultDllDirectories or loads
// with LOAD_LIBRARY_SEARCH_* flags never consults PATH at all. On darwin a
// hardened-runtime binary without the allow-dyld-environment-variables
// entitlement, and a script run through a protected system interpreter,
// ignore DYLD_LIBRARY_PATH.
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
// started binary's own package failing is ownPackageRefusalOf, without a
// code.
func dependencyRefusal(err error) (msg, code string) {
	if isDependencyMismatch(err) {
		return dependencyMismatchRefusalOf(err), codeDependencyMismatch
	}
	return ownPackageRefusalOf(err), ""
}

// ownPackageRefusalOf is the not_permitted message of a ledger-file start
// whose own package failed the resolve's re-verification: the failure class
// (installedReason's allowlist), never a path. It names no setting: the
// resolve runs whatever permitted the start, the opt-in or an exact
// runtime_allowed_binaries entry.
func ownPackageRefusalOf(err error) string {
	return "runtime: installed package failed verification at start: " + installedReason(err)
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
// back to the owner: the binary it was for, its generation, the library dirs
// (nil: none) and the failure.
type cmdDependenciesResolved struct {
	key  string
	gen  uint64
	dirs []string
	err  error
}

func (cmdDependenciesResolved) isCommand() {
	// Marker method: it only makes the type a command.
}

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
// wake it was handed to, so no start reuses another start's verification.
// An instance that begins waiting while a resolve of its binary is already
// running does not take that resolve's answer: it began reading the files
// before the wait began and may have read them before a change. The
// instance is tagged with the next generation (st.depsGen) and the answer
// of the running resolve starts a fresh one for it (answerDependencyWaiters).
// The tag is set when the wait begins and kept while it goes on: wasWaiting
// (st.waitingOnDeps before admitAndStart cleared it) marks a re-ask of an
// instance still waiting -- a new request for it, a release or exit
// elsewhere, an Apply -- which keeps its earlier tag, so routine re-asks
// cannot push its answer back for ever. A request that joins an instance
// already waiting joins that wait. The wait ends, and the tag with it, when
// the answer is taken or refuses the instance, or when nothing wants the
// instance up any more: on the request paths through noteWaitEnded, for a
// request that finds an instance nothing wanted up in handleEnsure, and
// structurally in the sweep endUnwantedDependencyWaits after every event
// and in applyConfig; the next wait is tagged afresh. A first claim
// (st.firstClaimUntil, heldForFirstClaim) is the wait's too: it is kept
// across a continuing wait exactly like the tag and dropped with it.
// A burst instance waits for its own resolve too: there is no result it
// could be refused in favour of.
func (o *owner) heldForDependencies(st *specState, specID string, wasWaiting bool) bool {
	st.libDirs = nil
	ready := st.depsReady
	st.depsReady = nil
	tag, claim := st.depsGen, st.firstClaimUntil
	st.depsGen, st.firstClaimUntil = 0, time.Time{}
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
	// Called either way: a continuing wait whose resolve answered without
	// it (it was a later generation) needs the next one to be running.
	gen := o.requestDependencies(st.spec.Binary)
	if !wasWaiting || tag == 0 {
		tag, claim = gen, time.Time{}
	}
	st.depsGen, st.firstClaimUntil = tag, claim
	st.waitingOnDeps = true
	st.decidedTurn = 0
	slog.Debug("runtime: instance waits for the verification of its installed package and shared libraries", "spec", specID)
	return true
}

// requestDependencies starts the resolve of binary key off the owner unless
// one is already running for it, and returns the lowest generation whose
// answer a start that waits from now on may take: the new resolve's, or the
// generation after the running one's (that answer starts the next resolve,
// answerDependencyWaiters). Like requestInstalledVerify's check the goroutine
// is not tracked in the manager's WaitGroup (a cold resolve reads whole
// packages and cannot be cancelled; Close must not wait for it); it touches
// only the resolver, which is safe for concurrent use, and postCmd.
func (o *owner) requestDependencies(key string) uint64 {
	if g, running := o.depsInFlight[key]; running {
		return g + 1
	}
	r := o.policy.Dependencies
	if o.closing || r == nil {
		return o.depsGen + 1
	}
	if o.depsInFlight == nil {
		o.depsInFlight = make(map[string]uint64)
	}
	o.depsGen++
	gen := o.depsGen
	o.depsInFlight[key] = gen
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
		m.postCmd(cmdDependenciesResolved{key: key, gen: gen, dirs: dirs, err: err})
	}()
	return gen
}

// handleDependenciesResolved takes a resolve's answer on the owner. Only the
// instances waiting for that binary whose wait began no later than the
// resolve did (st.depsGen up to the answer's generation) take it
// (answerDependencyWaiters); for a later waiter it starts the next resolve.
func (o *owner) handleDependenciesResolved(c cmdDependenciesResolved) {
	if o.depsInFlight[c.key] == c.gen {
		delete(o.depsInFlight, c.key)
	}
	if o.closing {
		return
	}
	waiting := func(st *specState) bool {
		return st.waitingOnDeps && st.proc == nil && o.policy.resolvesDependencies(st.spec) && st.spec.Binary == c.key
	}
	o.answerDependencyWaiters(func(st *specState) bool { return waiting(st) && st.depsGen <= c.gen }, c)
	for _, st := range o.specs {
		if waiting(st) && st.depsGen > c.gen {
			o.requestDependencies(c.key) // started now, after the late wait began
			return
		}
	}
}

// answerDependencyWaiters hands one resolve's answer to the instances waits
// selects. A failure refuses them not_permitted (dependencyRefusal). Success
// hands the result to each and re-asks them through the ordinary admission
// wake, whose Permit runs again in the turn that starts the process; a
// result not consumed by that wake is dropped.
func (o *owner) answerDependencyWaiters(waits func(*specState) bool, c cmdDependenciesResolved) {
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
		endDependencyWait(st)
	}
}

// endDependencyWait ends st's dependency wait: no longer selected by a
// resolve's answer, its generation tag dropped so a later wait cannot
// inherit it, and its first claim (heldForFirstClaim) with it.
func endDependencyWait(st *specState) {
	st.waitingOnDeps = false
	st.depsGen = 0
	st.firstClaimUntil = time.Time{}
}

// endUnwantedDependencyWaits is the structural end of a dependency wait: it
// ends the wait of every instance nothing wants up any more (wantsUp: no
// queued request, no pin, force_running or min_instances floor; for a
// cluster head, no queued cluster start). The owner calls it
// after every event it handles and applyConfig before its start loop, so no
// path that drops an instance's wantedness without asking it again -- an
// Apply withdrawing a floor among them -- can leave an old tag for a later
// wait to inherit.
func (o *owner) endUnwantedDependencyWaits() {
	for _, st := range o.specs {
		if (st.waitingOnDeps || st.depsGen != 0) && !o.wantsUp(st) {
			endDependencyWait(st)
		}
	}
}

// heldForFirstClaim is admitAndStart's step after heldForDependencies and
// reports whether it held st back. The beneficiary of an eviction whose
// victim has exited holds first refusal on the freed capacity while the one
// dependency wait that began at the victim's exit goes on: its first claim
// (specState.firstClaimUntil, granted by onProcExited through
// grantFirstClaim). While any claim stands (firstClaimsStanding), every
// other start waits, the victim's own included, queued, state untouched,
// nothing evicted -- the first refusal drainedFor gives a beneficiary that
// starts at once, extended over its resolve. A start that itself holds, or
// in this very admission consumed, a claim (wasClaiming) is never held by
// one: two beneficiaries of one victim compete for the slot as before. Once
// the last claim is gone, however it ended, the owner wakes the held starts
// (wakeFirstClaimHeld).
func (o *owner) heldForFirstClaim(st *specState, specID string, wasClaiming bool) bool {
	if wasClaiming || !o.firstClaimsStanding() {
		return false
	}
	o.firstClaimHeld = true
	st.decidedTurn = 0
	slog.Debug("runtime: instance waits while an eviction's beneficiary verifies its installed package", "spec", specID)
	return true
}

// grantFirstClaim gives st, a beneficiary onProcExited has just asked and
// left waiting for its fresh resolve, the first claim on the capacity its
// eviction freed, until firstClaimBound from now, and arms the timer that
// ends an unanswered claim (armFirstClaimTimer). The claim is the wait's:
// heldForDependencies keeps it across a continuing wait and drops it for a
// new one, endDependencyWait ends it with the wait, and firstClaimsStanding
// ends it at its bound. It is never granted to an instance that is not
// waiting, so no claim can be recorded for a wait that already ended.
func (o *owner) grantFirstClaim(st *specState) {
	if !st.waitingOnDeps || st.proc != nil {
		return
	}
	st.firstClaimUntil = time.Now().Add(firstClaimBound)
	o.armFirstClaimTimer()
}

// firstClaimsStanding reports whether any beneficiary still holds a first
// claim: it is waiting for its dependency resolve and its claim's bound has
// not passed. A claim whose bound passed is ended here, with a warning: the
// resolve it waited for has not answered within firstClaimBound.
func (o *owner) firstClaimsStanding() bool {
	now := time.Now()
	standing := false
	for id, st := range o.specs {
		if st.firstClaimUntil.IsZero() {
			continue
		}
		if !st.waitingOnDeps || st.proc != nil {
			st.firstClaimUntil = time.Time{} // the wait ended without endDependencyWait: no claim without a wait
			continue
		}
		if !now.Before(st.firstClaimUntil) {
			st.firstClaimUntil = time.Time{}
			slog.Warn("runtime: an eviction beneficiary's package verification has not answered within the first-claim bound; other starts go on", "spec", id, "bound", firstClaimBound)
			continue
		}
		standing = true
	}
	return standing
}

// armFirstClaimTimer arms the owner's single first-claim timer for the
// earliest standing claim's bound, unless one is armed already: when it
// fires (cmdFirstClaimBound) the owner's per-event wakeFirstClaimHeld ends
// the expired claims and wakes the held starts, and the handler re-arms it
// for the claims granted meanwhile. Registered in m.wg like the grace timer,
// so handleClose cancels it.
func (o *owner) armFirstClaimTimer() {
	if o.firstClaimTimer != nil || o.closing {
		return
	}
	var earliest time.Time
	for _, st := range o.specs {
		if !st.firstClaimUntil.IsZero() && (earliest.IsZero() || st.firstClaimUntil.Before(earliest)) {
			earliest = st.firstClaimUntil
		}
	}
	if earliest.IsZero() {
		return
	}
	o.firstClaimTimer = o.m.scheduleAfter(time.Until(earliest)+firstClaimSlack, func() {
		o.m.postCmd(cmdFirstClaimBound{})
	})
}

// handleFirstClaimBound is the first-claim timer's command: the timer has
// fired, so the claims whose bound passed are ended and it is re-armed for
// whatever claims are left (never for an ended one, so it cannot spin); the
// run loop's wakeFirstClaimHeld that follows every command does the rest.
func (o *owner) handleFirstClaimBound() {
	o.firstClaimTimer = nil
	o.firstClaimsStanding()
	o.armFirstClaimTimer()
}

// wakeFirstClaimHeld re-asks, through the ordinary admission wake, the
// starts a first claim held back, once no claim is left. The owner calls it
// after every event it handles; a no-op unless heldForFirstClaim held one.
func (o *owner) wakeFirstClaimHeld() {
	if !o.firstClaimHeld || o.closing || o.firstClaimsStanding() {
		return
	}
	o.firstClaimHeld = false
	o.wakeAdmissionCandidates()
}

// firstClaimSlack is added to the first-claim timer so that it fires once
// the bound has passed by the owner's clock, like graceWakeSlack.
const firstClaimSlack = 5 * time.Millisecond

// cmdFirstClaimBound is the first-claim timer's wake (armFirstClaimTimer).
type cmdFirstClaimBound struct{}

func (cmdFirstClaimBound) isCommand() {
	// Marker method: it only makes the type a command.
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
		endDependencyWait(st)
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
