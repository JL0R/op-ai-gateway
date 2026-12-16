// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path"
	"path/filepath"
	"sort"
	"sync/atomic"
	"time"
)

// Verify error codes.
const (
	// CodeVerifyMismatch: a file of the installed package differs from its
	// install ledger (missing, another type, size, content or, for a
	// snapshot package, permission bits or link target). The report's
	// message is the first such path, slash-separated and relative to the
	// package root (empty for a package in a WSL distro, whose helper names
	// no path); never an absolute path.
	CodeVerifyMismatch = "install.verify_mismatch"
	// CodePackageNotInstalled: the ledger records no package for the
	// verify's install job id (never installed here, deleted, or being
	// deleted).
	CodePackageNotInstalled = "install.package_not_installed"
)

// ContentVerdict is the outcome of Ledger.VerifyContent.
type ContentVerdict struct {
	// Installed is false when the job has no committed record, or a delete
	// marked or removed it before the check ended.
	Installed bool
	// Mismatch reports a package that differs from its record: RelPath is
	// the first differing path in path order (slash-separated, relative to
	// the package root; "" when the check cannot name one, a package in a
	// WSL distro), Class its failure class (verificationClass).
	Mismatch bool
	RelPath  string
	Class    string
}

// VerifyContent re-hashes every file of jobID's committed package against
// its record, whatever the cache says: an archive package's listed files
// (models included, hard-linked or plain alike: a linked file is checked by
// the bytes at its recorded path), a snapshot package's every entry (files
// by size, mode and SHA-256, links by target, directories by mode). Every
// directory from the install dir down to each entry must be a real
// directory; a missing entry is a mismatch like a changed one. It is a
// content check: unlisted entries and link counts stay the start check's
// (VerifyInstalledBinary).
//
// Every hash it computes is stored in the ledger's caches, so a start
// check after a mismatch sees the hash on disk rather than a stale cached
// one; a mismatch also drops the package's fresh results, and for a
// snapshot record stores the verification state (ok or failed with its
// class). progress (may be nil) is called with the size of each entry
// checked. It reads whole packages, so it never runs on the runtime's event
// loop. A package in a WSL distro is checked through its helper with an
// empty hash cache (every file hashed there), whose verdict names a class
// but no path. ctx cancels it between entries (its error is returned).
func (l *Ledger) VerifyContent(ctx context.Context, jobID string, progress func(int64)) (ContentVerdict, error) {
	rec, ok := l.Committed(jobID)
	if !ok || l.isDeleting(jobID) {
		return ContentVerdict{}, nil
	}
	if progress == nil {
		progress = func(int64) {}
	}
	var v ContentVerdict
	var err error
	if rec.Target != "" {
		v, err = l.verifyContentWSL(ctx, rec)
	} else {
		v, err = l.verifyContentNative(ctx, rec, progress)
	}
	if err != nil {
		return ContentVerdict{}, err
	}
	if _, still := l.Committed(jobID); !still || l.isDeleting(jobID) {
		return ContentVerdict{}, nil
	}
	return v, nil
}

// verifyContentNative is VerifyContent for a native record.
func (l *Ledger) verifyContentNative(ctx context.Context, rec Record, progress func(int64)) (ContentVerdict, error) {
	at := time.Now()
	var rel string
	var err error
	if rec.SnapshotDigest != "" {
		rel, err = l.firstSnapshotMismatch(ctx, rec, progress)
	} else {
		rel, err = l.firstFileMismatch(ctx, rec, progress)
	}
	if cerr := ctx.Err(); cerr != nil {
		return ContentVerdict{}, cerr
	}
	v := ContentVerdict{Installed: true}
	if err != nil {
		v.Mismatch, v.RelPath, v.Class = true, rel, verificationClass(err)
		l.dropFresh(rec.JobID)
	}
	if rec.SnapshotDigest != "" {
		// A failure keeps the stored digest: the walk stopped at the
		// first difference and recomputed none.
		l.storeVerification(rec, at, err, rec.SnapshotDigest, err == nil)
	}
	return v, nil
}

// verifyContentWSL is VerifyContent for a record in a WSL distro: the
// helper's verify with no hash cache handed in. A check without a verdict
// returns its error.
func (l *Ledger) verifyContentWSL(ctx context.Context, rec Record) (ContentVerdict, error) {
	err := l.verifyWSLRecordWith(ctx, rec, false, true)
	if cerr := ctx.Err(); cerr != nil {
		return ContentVerdict{}, cerr
	}
	if errors.Is(err, errWSLCheckUnavailable) {
		return ContentVerdict{}, err
	}
	v := ContentVerdict{Installed: true}
	if err != nil {
		v.Mismatch, v.Class = true, verificationClass(err)
	}
	return v, nil
}

// firstFileMismatch checks every listed file of an archive record in path
// order and returns the first that differs with its failure. A package
// path that is not a real directory fails at the first file.
func (l *Ledger) firstFileMismatch(ctx context.Context, rec Record, progress func(int64)) (string, error) {
	files := append([]RecordFile(nil), rec.Files...)
	sort.Slice(files, func(i, j int) bool { return files[i].RelPath < files[j].RelPath })
	if len(files) == 0 {
		return "", nil
	}
	if err := l.checkPackageDirs(rec); err != nil {
		return files[0].RelPath, err
	}
	cache := refreshCache{ledgerFileCache{l}}
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		abs, err := realEntryPath(rec.Path, f.RelPath)
		if err == nil {
			_, _, _, err = checkListedFile(abs, f, checkCached, cache, l.hashFn)
		}
		if err != nil {
			return f.RelPath, err
		}
		progress(f.Size)
	}
	return "", nil
}

// firstSnapshotMismatch checks every entry of a snapshot record's snapshot
// in path order and returns the first that differs with its failure.
func (l *Ledger) firstSnapshotMismatch(ctx context.Context, rec Record, progress func(int64)) (string, error) {
	prep, ok := l.preparedSnapshotFor(rec.JobID)
	if !ok {
		return "", ErrInstalledFileMissing // removed since the lookup
	}
	if len(prep.sorted) == 0 {
		return "", nil
	}
	if err := l.checkPackageDirs(rec); err != nil {
		return prep.sorted[0].Path, err
	}
	cache := refreshCache{l.snapCache}
	for _, e := range prep.sorted {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		p, err := realEntryPath(rec.Path, e.Path)
		if err == nil {
			err = verifySnapshotNode(p, e, cache)
		}
		if err != nil {
			return e.Path, err
		}
		progress(e.Size)
	}
	return "", nil
}

// verifySnapshotNode checks the node at p against its snapshot entry e,
// hashing a file (verifyEntry with cache). A node that is gone is
// ErrInstalledLinkChanged for a recorded link, ErrInstalledFileMissing
// otherwise.
func verifySnapshotNode(p string, e SnapshotEntry, cache fileHashCache) error {
	fi, err := os.Lstat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist) && e.Type == EntrySymlink:
		return ErrInstalledLinkChanged
	case errors.Is(err, fs.ErrNotExist):
		return ErrInstalledFileMissing
	case err != nil:
		return ErrInstalledFileChanged
	}
	return verifyEntry(p, e, fi, cache, true)
}

// realEntryPath is the absolute path of the package entry rel
// (slash-separated) below pkg, once every directory between them is a
// real directory (checkRealDirs: a missing one is ErrInstalledFileMissing,
// a link or a non-directory ErrInstalledUnexpectedFile).
func realEntryPath(pkg, rel string) (string, error) {
	if dir := path.Dir(rel); dir != "." {
		if err := checkRealDirs(pkg, filepath.FromSlash(dir)); err != nil {
			return "", err
		}
	}
	return filepath.Join(pkg, filepath.FromSlash(rel)), nil
}

// refreshCache is a fileHashCache that never hits and passes every store
// on to inner: an on-demand verify hashes every file and leaves the hash it
// observed for the start checks.
type refreshCache struct{ inner fileHashCache }

func (refreshCache) lookup(string, os.FileInfo) (string, bool) { return "", false }

func (c refreshCache) store(k string, fi os.FileInfo, sum string) { c.inner.store(k, fi, sum) }

// verifyState is one verify entry of the current document. Its fields are
// guarded by Installer.mu unless noted.
type verifyState struct {
	// Immutable after creation.
	id           string
	installJobID string
	cancel       context.CancelFunc
	// done and total are the bytes checked so far and the package's bytes
	// (atomic: the worker writes them without mu).
	done  atomic.Int64
	total atomic.Int64

	terminal *transfer.JobReport
}

// applyVerifiesLocked adopts the document's verify entries like
// applyDeletesLocked: an entry that left it is cancelled and forgotten, a
// new one starts at once (outside the copy concurrency: the gateway runs
// one per package). An id that taken reports (a copy or a delete of the
// document) is ignored. Caller holds mu and applyMu.
func (in *Installer) applyVerifiesLocked(verifies []transfer.InstalledVerify, taken func(string) bool) {
	want := make(map[string]transfer.InstalledVerify, len(verifies))
	order := make([]string, 0, len(verifies))
	for _, v := range verifies {
		if _, dup := want[v.JobID]; dup || taken(v.JobID) {
			continue
		}
		want[v.JobID] = v
		order = append(order, v.JobID)
	}
	for id, st := range in.verifies {
		if _, ok := want[id]; !ok {
			st.cancel()
			delete(in.verifies, id)
		}
	}
	for _, id := range order {
		if _, ok := in.verifies[id]; ok {
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		st := &verifyState{id: id, installJobID: want[id].InstallJobID, cancel: cancel}
		in.verifies[id] = st
		in.wg.Add(1)
		go in.verifyWorker(ctx, st)
	}
}

// verifyWorker runs one verify and records its outcome while the entry is
// still the document's. A cancelled verify reports nothing.
func (in *Installer) verifyWorker(ctx context.Context, st *verifyState) {
	defer in.wg.Done()
	rep, ok := in.runVerify(ctx, st)
	in.mu.Lock()
	defer in.mu.Unlock()
	st.cancel()
	if ok && in.verifies[st.id] == st {
		st.terminal = &rep
	}
}

// runVerify checks the installed package the ledger records under the
// entry's install job id (Ledger.VerifyContent) and maps the verdict to the
// job's outcome: done, failed install.verify_mismatch with the relative
// path as the message, install.package_not_installed, or the code of a
// check that got no verdict. ok=false means cancelled.
func (in *Installer) runVerify(ctx context.Context, st *verifyState) (transfer.JobReport, bool) {
	led := in.opts.Ledger
	if led == nil {
		return failedReport(st.id, &Error{Code: CodeLedgerUnavailable}), true
	}
	if st.id == "" || st.installJobID == "" {
		return failedReport(st.id, &Error{Code: CodeInvalidJob, Err: errors.New("verify without a job id")}), true
	}
	if rec, ok := led.Committed(st.installJobID); ok {
		st.total.Store(verifyTotal(led, rec))
	}
	v, err := led.VerifyContent(ctx, st.installJobID, func(n int64) { st.done.Add(n) })
	if ctx.Err() != nil {
		return transfer.JobReport{}, false
	}
	switch {
	case err != nil:
		return failedReport(st.id, verifyCheckErr(err)), true
	case !v.Installed:
		return failedReport(st.id, &Error{Code: CodePackageNotInstalled}), true
	case v.Mismatch:
		slog.Warn("install: an installed package does not match its install ledger",
			"job_id", st.id, "install_job_id", st.installJobID, "rel_path", v.RelPath, "class", v.Class)
		return transfer.JobReport{JobID: st.id, Phase: transfer.PhaseFailed, ErrorCode: CodeVerifyMismatch, ErrorMessage: v.RelPath}, true
	}
	return transfer.JobReport{JobID: st.id, Phase: transfer.PhaseDone}, true
}

// verifyCheckErr is the error of a check without a verdict as a coded
// error: its own code when it carries one (an unknown WSL target), else
// install.wsl_helper_unavailable (only a WSL check can lack a verdict).
func verifyCheckErr(err error) error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return &Error{Code: CodeWSLHelperUnavailable}
}

// verifyTotal is the byte count a verify of rec checks: its snapshot's
// sizes for a snapshot record, its files' sizes otherwise.
func verifyTotal(led PackageLedger, rec Record) int64 {
	var n int64
	if rec.SnapshotDigest != "" {
		snap, _ := led.Snapshot(rec.JobID)
		for _, e := range snap {
			n += e.Size
		}
		return n
	}
	for _, f := range rec.Files {
		n += f.Size
	}
	return n
}

// verifyReports appends the report entries of the current verifies: the
// outcome once finished, else verifying with the bytes checked so far.
// Caller holds mu.
func (in *Installer) verifyReportsLocked(jobs []transfer.JobReport) []transfer.JobReport {
	for _, v := range in.verifies {
		if v.terminal != nil {
			jobs = append(jobs, *v.terminal)
			continue
		}
		jobs = append(jobs, transfer.JobReport{JobID: v.id, Phase: transfer.PhaseVerifying, BytesDone: v.done.Load(), BytesTotal: v.total.Load()})
	}
	return jobs
}
