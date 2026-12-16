// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"errors"
	"log/slog"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/transfer"
	"slices"
)

// Shared packages: a shared package (the entry's package.shared) installs once,
// natively, below <install dir>/.shared/ of its kind; a package that depends
// on shared packages (the entry's dependencies, by key and digest) is started
// only once each of them is installed, and records them. A shared record that
// a committed or pending record depends on is never deleted
// (install.package_in_use), nor one a live dependant copy (admitted, not yet
// recorded) needs; one installed only because a dependant needed it
// (AsDependency) is removed with its last dependant.

// sharedDir is the directory below each install dir that holds the shared
// packages. pkgfmt.ValidSegment refuses a leading dot, so no package segment
// can name it.
const sharedDir = ".shared"

// MaxDependencies caps the dependencies of one package (the gateway's cap).
const MaxDependencies = 32

// checkSharedSpec checks the shared fields of a copy entry before anything
// else is admitted: a WSL target takes neither a shared package nor a
// dependant (install.dependencies_unsupported; the gateway refuses both with
// copy.dependencies_unsupported), both need a ledger
// (install.ledger_unavailable: nothing could track them), and the fields must
// fit together (copy.invalid_job): as_dependency only on a shared package, no
// dependencies on a shared package, at most MaxDependencies well-formed,
// distinct references.
func (in *Installer) checkSharedSpec(spec transfer.CopyJob, wsl bool) error {
	shared := spec.Package.Shared || spec.AsDependency || len(spec.Dependencies) > 0
	switch {
	case !shared:
		return nil
	case wsl:
		return &Error{Code: CodeDependenciesUnsupported, Err: errors.New("a WSL target takes no shared package or dependant")}
	case in.opts.Ledger == nil:
		return &Error{Code: CodeLedgerUnavailable}
	case spec.AsDependency && !spec.Package.Shared, spec.Package.Shared && len(spec.Dependencies) > 0:
		return &Error{Code: CodeInvalidJob, Err: errors.New("inconsistent shared package fields")}
	case !validDependencyRefs(dependencyRefs(spec.Dependencies)):
		return &Error{Code: CodeInvalidJob, Err: errors.New("invalid dependency references")}
	}
	return nil
}

// dependencyRefs converts the entry's references to the ledger's form (nil
// for none).
func dependencyRefs(in []transfer.DependencyRef) []DependencyRef {
	if len(in) == 0 {
		return nil
	}
	out := make([]DependencyRef, len(in))
	for i, d := range in {
		out[i] = DependencyRef{Kind: d.Kind, Category: d.Category, Name: d.Name, Version: d.Version, Variant: d.Variant, Digest: d.Digest}
	}
	return out
}

// validDependencyRefs reports whether refs are at most MaxDependencies
// distinct, well-formed references (validDependencyRef).
func validDependencyRefs(refs []DependencyRef) bool {
	if len(refs) > MaxDependencies {
		return false
	}
	seen := make(map[DependencyRef]struct{}, len(refs))
	for _, d := range refs {
		if _, dup := seen[d]; dup || !validDependencyRef(d) {
			return false
		}
		seen[d] = struct{}{}
	}
	return true
}

// validDependencyRef reports whether d names a package this agent could have
// installed: a lowercase hex SHA-256 digest and the segments finalPath
// accepts for its kind (a binary has no category, a model variant requires a
// version).
func validDependencyRef(d DependencyRef) bool {
	if !pkgfmt.ValidSHA256(d.Digest) || !pkgfmt.ValidSegment(d.Name) || (d.Variant != "" && !pkgfmt.ValidVariant(d.Variant)) {
		return false
	}
	switch d.Kind {
	case pkgfmt.KindBinary:
		return d.Category == "" && pkgfmt.ValidSegment(d.Version)
	case pkgfmt.KindModel:
		if d.Version == "" {
			return d.Variant == "" && pkgfmt.ValidCategory(d.Category)
		}
		return pkgfmt.ValidSegment(d.Version) && pkgfmt.ValidCategory(d.Category)
	}
	return false
}

// packageRef is the reference that names the package of spec: its key and
// its package digest over the manifest files (the digest its record gets).
func packageRef(p transfer.PackageSpec) DependencyRef {
	return DependencyRef{Kind: p.Kind, Category: p.Category, Name: p.Name, Version: p.Version, Variant: p.Variant, Digest: manifestDigest(p.Files)}
}

// manifestDigest is pkgfmt.PackageDigest over manifest files.
func manifestDigest(files []transfer.FileSpec) string {
	d := make([]pkgfmt.FileDigest, len(files))
	for i, f := range files {
		d[i] = pkgfmt.FileDigest{RelPath: f.RelPath, SHA256: f.SHA256}
	}
	return pkgfmt.PackageDigest(d)
}

// depsReady reports whether every dependency of st is installed, asking the
// ledger (always true for a job without dependencies; dependencies need a
// ledger, which admission checked). Never under mu: the scheduler and Report
// read the cached jobState.depsOK instead (refreshDeps).
func (in *Installer) depsReady(st *jobState) bool {
	return len(st.deps) == 0 || in.opts.Ledger.DependenciesInstalled(st.deps)
}

// refreshDeps recomputes the cached readiness (jobState.depsOK) of every
// dependant of the current document that has not started, asking the ledger
// outside mu, and then starts what became startable. A waiting dependant
// whose dependency is gone with nothing to install it (missingDependency:
// a delete that passed its in-use check before the copy counted) fails
// install.dependency_missing (failWaiting). depsMu serialises the
// refreshes, so a later one (which read a later ledger state) always writes
// last. Run by watchDeps on every ledger change and after every publish.
func (in *Installer) refreshDeps() {
	in.depsMu.Lock()
	defer in.depsMu.Unlock()
	waiting := in.waitingDependants()
	if len(waiting) == 0 {
		return
	}
	ready := make([]bool, len(waiting))
	missing := make([]bool, len(waiting))
	for i, st := range waiting {
		ready[i] = in.depsReady(st) // st.deps is immutable after admission
		missing[i] = !ready[i] && in.missingDependency(st.deps)
	}
	in.mu.Lock()
	var failed []*jobState
	for i, st := range waiting {
		st.depsOK = ready[i]
		if missing[i] && in.failWaitingLocked(st) {
			failed = append(failed, st)
		}
	}
	in.scheduleLocked()
	in.mu.Unlock()
	for _, st := range failed {
		in.dropLive(st)
		in.release(st)
	}
}

// waitingDependants lists the dependants of the current document that have
// neither started nor finished.
func (in *Installer) waitingDependants() []*jobState {
	in.mu.Lock()
	defer in.mu.Unlock()
	var waiting []*jobState
	for _, st := range in.jobs {
		if len(st.deps) > 0 && st.done == nil && st.terminal == nil {
			waiting = append(waiting, st)
		}
	}
	return waiting
}

// failWaitingLocked fails the waiting dependant st install.dependency_missing
// when it still waits (not started, not finished, still the document's job)
// and no copy of the current document installs a dependency of it
// (provides may have grown since the ledger was read). The caller drops its
// reservation and live registration outside mu; its staging (bytes a
// resumed job kept) goes when the job leaves the document (removeLocked).
// Caller holds mu.
func (in *Installer) failWaitingLocked(st *jobState) bool {
	if st.done != nil || st.terminal != nil || in.jobs[st.id] != st || in.providesAnyLocked(st.deps) {
		return false
	}
	r := failedReport(st.id, &Error{Code: CodeDependencyMissing})
	st.terminal = &r
	return true
}

// providesAnyLocked reports whether a copy of the current document installs
// one of deps. Caller holds mu.
func (in *Installer) providesAnyLocked(deps []DependencyRef) bool {
	for _, d := range deps {
		if _, ok := in.provides[d]; ok {
			return true
		}
	}
	return false
}

// missingDependency reports whether a dependency in deps is neither recorded
// (a committed record satisfies it, one being deleted included: its delete
// may still be refused) nor installed by a copy of the current document
// (provides): nothing will install it, so a dependant waiting for it would
// wait forever. The gateway releases a dependant only once its dependency
// jobs are done, so a dependency it believed installed can only be missing
// when the package was removed after the gateway last saw it. Never under
// mu (it asks the ledger).
func (in *Installer) missingDependency(deps []DependencyRef) bool {
	if len(deps) == 0 || in.opts.Ledger == nil {
		return false
	}
	in.mu.Lock()
	provides := in.provides
	in.mu.Unlock()
	recs := in.opts.Ledger.Records()
	for _, d := range deps {
		if _, ok := provides[d]; ok {
			continue
		}
		if !slices.ContainsFunc(recs, func(r Record) bool { return r.satisfies(d) }) {
			return true
		}
	}
	return false
}

// sharedRefs is the package references (packageRef) of the shared package
// copies among copies.
func sharedRefs(copies map[string]transfer.CopyJob) map[DependencyRef]struct{} {
	out := map[DependencyRef]struct{}{}
	for _, c := range copies {
		if c.Package.Shared {
			out[packageRef(c.Package)] = struct{}{}
		}
	}
	return out
}

// setFreshDeps registers the dependencies of the document's new copies
// (nil: none) as needed, until their admission (hasDependants). Takes only
// liveMu.
func (in *Installer) setFreshDeps(fresh []transfer.CopyJob) {
	var refs []DependencyRef
	for _, c := range fresh {
		refs = append(refs, dependencyRefs(c.Dependencies)...)
	}
	in.liveMu.Lock()
	in.freshDeps = refs
	in.liveMu.Unlock()
}

// setDocShared registers the package references of the current
// document's shared package copies (sharedRefs) as needed (hasDependants).
// Takes only liveMu.
func (in *Installer) setDocShared(refs map[DependencyRef]struct{}) {
	in.liveMu.Lock()
	in.docShared = refs
	in.liveMu.Unlock()
}

// watchDeps refreshes the dependants' readiness whenever the ledger's
// committed set or a deleting mark changes (sub) and when Apply published
// new jobs (depsKick), until Close.
func (in *Installer) watchDeps(sub <-chan struct{}) {
	defer in.wg.Done()
	for {
		select {
		case <-in.stop:
			return
		case <-sub:
		case <-in.depsKick:
		}
		in.refreshDeps()
	}
}

// kickDeps asks watchDeps for a refresh (latest wins; never blocks, so it is
// safe under mu).
func (in *Installer) kickDeps() {
	select {
	case in.depsKick <- struct{}{}:
	default:
	}
}

// addLive and dropLive keep the live-dependant registry (liveDeps): an
// admitted dependant copy that has not finished needs its shared packages
// although no record of it exists yet. Both take only liveMu, a leaf.
func (in *Installer) addLive(st *jobState) {
	if len(st.deps) == 0 {
		return
	}
	in.liveMu.Lock()
	in.liveDeps[st] = st.deps
	in.liveMu.Unlock()
}

func (in *Installer) dropLive(st *jobState) {
	in.liveMu.Lock()
	delete(in.liveDeps, st)
	in.liveMu.Unlock()
}

// hasDependants reports whether the shared record rec is needed: another
// record (committed, pending or dormant) lists it as a dependency, a live
// dependant copy does (admitted, queued or running, not yet recorded), a
// new copy of the document being applied does (freshDeps, not admitted
// yet), or the current document carries a copy of the package itself
// (docShared: the gateway's dependency job for a dependant it releases
// next, answered with this record). Called under installMu; takes the
// ledger's lock and liveMu, both leaves.
func (in *Installer) hasDependants(rec Record) bool {
	if in.opts.Ledger.HasDependants(rec.JobID) {
		return true
	}
	in.liveMu.Lock()
	defer in.liveMu.Unlock()
	if slices.ContainsFunc(in.freshDeps, rec.satisfies) {
		return true
	}
	for ref := range in.docShared {
		if rec.satisfies(ref) {
			return true
		}
	}
	for _, deps := range in.liveDeps {
		if slices.ContainsFunc(deps, rec.satisfies) {
			return true
		}
	}
	return false
}

// adoptShared handles a shared package whose final path abs already exists:
// when it holds a committed native shared record with the package's key and
// digest (the package was installed once, by an earlier job), the job
// reports done with that record instead of install.target_exists. An
// explicit copy (not as_dependency) of a package installed as a dependency
// clears the record's AsDependency, so it is no longer removed with its last
// dependant. Under installMu, like every delete: the record cannot be
// removed between the lookup and the mark.
func (in *Installer) adoptShared(spec transfer.CopyJob, abs string) (transfer.JobReport, bool) {
	led := in.opts.Ledger
	if led == nil || !spec.Package.Shared {
		return transfer.JobReport{}, false
	}
	ref := packageRef(spec.Package)
	in.installMu.Lock()
	defer in.installMu.Unlock()
	for _, rec := range led.Records() {
		if rec.Path != abs || !rec.satisfies(ref) {
			continue
		}
		if !spec.AsDependency && rec.AsDependency {
			if err := led.ClearAsDependency(rec.JobID); err != nil {
				return failedReport(spec.JobID, &Error{Code: CodeRecordFailed, Err: errors.New("the installation could not be recorded")}), true
			}
		}
		return recordDone(spec, rec), true
	}
	return transfer.JobReport{}, false
}

// removeUnneededShared removes, after the dependant dep was deleted, every
// committed shared record dep depended on that was installed only as a
// dependency (AsDependency) and has no dependant left (hasDependants: no
// record and no live copy needs it).
// Called under installMu, which every install takes to re-check its
// dependencies before its Begin: no dependant can be admitted between the
// check and the removal. Each removal is a full delete (mark, in-use check,
// files, parents, record); a failure is logged and leaves that record (an
// operator deletes it later) and never fails dep's delete.
func (in *Installer) removeUnneededShared(dep Record) {
	if len(dep.Dependencies) == 0 {
		return
	}
	led := in.opts.Ledger
	for _, rec := range led.Records() {
		if !rec.AsDependency || rec.Target != "" || !dependsOn(dep, rec) || in.hasDependants(rec) {
			continue
		}
		if err := in.deleteLocked(rec); err != nil {
			// The job id, never a path: log lines may leave the host.
			slog.Warn("install: an unneeded shared package could not be removed; it stays installed",
				"install_job_id", rec.JobID, "code", errorCode(err))
		}
	}
}

// dependsOn reports whether dep lists a dependency rec satisfies.
func dependsOn(dep, rec Record) bool {
	for _, d := range dep.Dependencies {
		if rec.satisfies(d) {
			return true
		}
	}
	return false
}

// errorCode is the code failedReport would report for err.
func errorCode(err error) string { return failedReport("", err).ErrorCode }
