// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"errors"
	"log/slog"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/transfer"
)

// Shared packages: a shared package (the entry's package.shared) installs once,
// natively, below <install dir>/.shared/ of its kind; a package that depends
// on shared packages (the entry's dependencies, by key and digest) is started
// only once each of them is installed, and records them. A shared record that
// a committed or pending record depends on is never deleted
// (install.package_in_use); one installed only because a dependant needed it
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
// accepts for its kind (a model variant requires a version).
func validDependencyRef(d DependencyRef) bool {
	if !pkgfmt.ValidSHA256(d.Digest) || !pkgfmt.ValidSegment(d.Name) || (d.Variant != "" && !pkgfmt.ValidVariant(d.Variant)) {
		return false
	}
	switch d.Kind {
	case pkgfmt.KindBinary:
		return pkgfmt.ValidSegment(d.Version)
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

// depsReady reports whether every dependency of st is installed (always
// true for a job without dependencies; dependencies need a ledger, which
// admission checked).
func (in *Installer) depsReady(st *jobState) bool {
	return len(st.deps) == 0 || in.opts.Ledger.DependenciesInstalled(st.deps)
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
// dependency (AsDependency) and has no dependant left, committed or pending.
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
		if !rec.AsDependency || rec.Target != "" || !dependsOn(dep, rec) || led.HasDependants(rec.JobID) {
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
