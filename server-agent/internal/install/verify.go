// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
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
	// CodeVerifyMismatch: the installed package differs from its install
	// ledger: a recorded file is missing, of another type, size or content
	// (for a snapshot package also permission bits or link target), the
	// package holds a file the ledger does not list, or a file has a hard
	// link the agent did not make. The report's message is the recorded
	// path concerned, slash-separated and relative to the package root, or
	// empty when the check names none (an unlisted file, a package
	// directory that is not a real directory, a package in a WSL distro);
	// never an absolute path.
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
	// the first differing recorded path in path order (slash-separated,
	// relative to the package root; "" when the check names none: an
	// unlisted file, a package directory that is not a real directory, a
	// package in a WSL distro), Class its failure class (verdictClass).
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
// directory; a missing entry is a mismatch like a changed one.
//
// A clean content walk is followed by the start check's tree check, whose
// hashes the walk just refreshed: an archive package may hold no unlisted
// file, symlink or special file (checkTree) and each listed file must pass
// the link rule (checkLinks); a snapshot package's tree must be exactly its
// snapshot (verifySnapshotRecord). A clean verify therefore means what a
// start would accept, plus every model hashed.
//
// Every hash it computes is stored in the ledger's caches, so a start
// check after a mismatch sees the hash on disk rather than a stale cached
// one; a mismatch also drops the package's fresh results. A snapshot
// record's result is stored like Reverify's (storeTreeResult): ok with the
// record's digest, or failed with its class and the digest recomputed from
// the disk. progress (may be nil) is called with the bytes of each read as
// files are hashed (verifyReader). It reads whole packages, so it never
// runs on the runtime's event loop. A package in a WSL distro is checked
// through its helper with an empty hash cache (every file hashed there, the
// tree check included), whose verdict names a class but no path. ctx
// cancels it between entries and inside a file's hash, within one read of
// at most verifyReadChunk bytes (its error is returned).
func (l *Ledger) VerifyContent(ctx context.Context, jobID string, progress func(int64)) (ContentVerdict, error) {
	rec, ok := l.Committed(jobID)
	if !ok || l.isDeleting(jobID) {
		return ContentVerdict{}, nil
	}
	if progress == nil {
		progress = func(int64) {
			// No caller listens: progress reports are dropped.
		}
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
	if rec.SnapshotDigest != "" {
		return l.verifyContentSnapshot(ctx, rec, progress)
	}
	rel, err := l.firstFileMismatch(ctx, rec, progress)
	if err == nil && ctx.Err() == nil {
		rel, err = l.archiveTreeMismatch(rec)
	}
	if cerr := ctx.Err(); cerr != nil {
		return ContentVerdict{}, cerr
	}
	if err != nil {
		l.dropFresh(rec.JobID)
	}
	return contentVerdict(rel, err), nil
}

// verifyContentSnapshot is VerifyContent for a native snapshot record: the
// content walk, then the full tree check through the cache it warmed, the
// result stored like Reverify's.
func (l *Ledger) verifyContentSnapshot(ctx context.Context, rec Record, progress func(int64)) (ContentVerdict, error) {
	c := treeCheck{gen: l.freshGenOf(rec.JobID), seen: l.entrypointStats(rec), at: time.Now()}
	rel, err := l.firstSnapshotMismatch(ctx, rec, progress)
	if err == nil && ctx.Err() == nil {
		// Only the unlisted entries are new here: every listed one was
		// just hashed, so the cache covers it, unless it changed since
		// (treeCheckHash).
		err = l.verifySnapshotRecordWith(ctx, rec, l.treeCheckHash(ctx))
	}
	if cerr := ctx.Err(); cerr != nil {
		return ContentVerdict{}, cerr
	}
	if !l.storeTreeResult(ctx, rec, c, err) {
		return ContentVerdict{}, ctx.Err()
	}
	return contentVerdict(rel, err), nil
}

// treeCheckHash is the hash function of an on-demand verify's tree check
// (verifyContentSnapshot's second pass), which hashes only a file that
// changed after the content walk read it (a new hard link bumps its change
// time, say): verifyHashPath, so a cancel stops within one read there too,
// without progress (the content walk counted the package's bytes once).
func (l *Ledger) treeCheckHash(ctx context.Context) func(string) (string, int64, error) {
	hashPath := verifyHashPath(ctx, func(int64) {
		// The content walk counted the package's bytes already.
	})
	return func(p string) (string, int64, error) {
		if h := l.beforeTreeHash; h != nil {
			h(p)
		}
		return hashPath(p)
	}
}

// archiveTreeMismatch is the start check's tree part for a native archive
// record whose listed files just verified: no unlisted file, symlink or
// special file in the package (checkTree, naming no path), then the link
// rule for each listed file in path order (checkLinks, naming the file).
func (l *Ledger) archiveTreeMismatch(rec Record) (string, error) {
	if err := l.checkTree(rec); err != nil {
		return "", err
	}
	for _, f := range sortedFiles(rec.Files) {
		abs := filepath.Join(rec.Path, filepath.FromSlash(f.RelPath))
		if err := l.checkLinks(rec, abs, f); err != nil {
			return f.RelPath, err
		}
	}
	return "", nil
}

// contentVerdict is the verdict of a native package's check: installed,
// and a mismatch at rel when err is set.
func contentVerdict(rel string, err error) ContentVerdict {
	v := ContentVerdict{Installed: true}
	if err != nil {
		v.Mismatch, v.RelPath, v.Class = true, rel, verdictClass(err)
	}
	return v
}

// verdictClass is the failure class of a verify's verdict: the verifier's
// own class (a fixed, path-free word such as "unexpected file" or "extra
// link"; the verdict is logged, not stored, so it is not bound to
// verificationClasses), else "verification error".
func verdictClass(err error) string {
	var rc interface{ ReasonClass() string }
	if errors.As(err, &rc) {
		return rc.ReasonClass()
	}
	return verificationClassOther
}

// sortedFiles is a copy of files in path order.
func sortedFiles(files []RecordFile) []RecordFile {
	out := append([]RecordFile(nil), files...)
	sort.Slice(out, func(i, j int) bool { return out[i].RelPath < out[j].RelPath })
	return out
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
		v.Mismatch, v.Class = true, verdictClass(err)
	}
	return v, nil
}

// firstFileMismatch checks every listed file of an archive record in path
// order and returns the first that differs with its failure. A package
// path that is not a real directory fails naming no file.
func (l *Ledger) firstFileMismatch(ctx context.Context, rec Record, progress func(int64)) (string, error) {
	files := sortedFiles(rec.Files)
	if len(files) == 0 {
		return "", nil
	}
	if err := l.checkPackageDirs(rec); err != nil {
		return "", err
	}
	cache := refreshCache{ledgerFileCache{l}}
	hashFn := verifyHashFn(ctx, progress)
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		abs, err := realEntryPath(rec.Path, f.RelPath)
		if err == nil {
			_, _, _, err = checkListedFile(abs, f, checkCached, cache, hashFn)
		}
		if err != nil {
			return f.RelPath, err
		}
	}
	return "", nil
}

// firstSnapshotMismatch checks every entry of a snapshot record's snapshot
// in path order and returns the first that differs with its failure. A
// package path that is not a real directory fails naming no entry.
func (l *Ledger) firstSnapshotMismatch(ctx context.Context, rec Record, progress func(int64)) (string, error) {
	prep, ok := l.preparedSnapshotFor(rec.JobID)
	if !ok {
		return "", ErrInstalledFileMissing // removed since the lookup
	}
	if len(prep.sorted) == 0 {
		return "", nil
	}
	if err := l.checkPackageDirs(rec); err != nil {
		return "", err
	}
	cache := refreshCache{l.snapCache}
	hashPath := verifyHashPath(ctx, progress)
	for _, e := range prep.sorted {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		p, err := realEntryPath(rec.Path, e.Path)
		if err == nil {
			err = verifySnapshotNode(p, e, cache, hashPath)
		}
		if err != nil {
			return e.Path, err
		}
	}
	return "", nil
}

// verifySnapshotNode checks the node at p against its snapshot entry e,
// hashing a regular file with hashPath (verifyFileEntryWith; anything else
// with verifyEntry, which hashes nothing). A node that is gone is
// ErrInstalledLinkChanged for a recorded link, ErrInstalledFileMissing
// otherwise.
func verifySnapshotNode(p string, e SnapshotEntry, cache fileHashCache, hashPath func(string) (string, int64, error)) error {
	fi, err := os.Lstat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist) && e.Type == EntrySymlink:
		return ErrInstalledLinkChanged
	case errors.Is(err, fs.ErrNotExist):
		return ErrInstalledFileMissing
	case err != nil:
		return ErrInstalledFileChanged
	}
	if e.Type == EntryFile && fi.Mode().IsRegular() {
		return verifyFileEntryWith(p, e, fi, cache, hashPath)
	}
	return verifyEntry(p, e, fi, cache, nil)
}

// verifyReader is the reader an on-demand verify hashes a file through: it
// fails with ctx's error once ctx is done (checked before every read), reads
// at most verifyReadChunk bytes at once and reports each read's size to
// progress.
type verifyReader struct {
	ctx      context.Context
	r        io.Reader
	progress func(int64)
}

func (v *verifyReader) Read(p []byte) (int, error) {
	if err := v.ctx.Err(); err != nil {
		return 0, err
	}
	if len(p) > verifyReadChunk {
		p = p[:verifyReadChunk]
	}
	n, err := v.r.Read(p)
	if n > 0 {
		v.progress(int64(n))
	}
	return n, err
}

// verifyHash is the SHA-256 (lowercase hex) of r read through a
// verifyReader, and the bytes read.
func verifyHash(ctx context.Context, r io.Reader, progress func(int64)) (string, int64, error) {
	h := sha256.New()
	n, err := io.CopyBuffer(h, &verifyReader{ctx: ctx, r: r, progress: progress}, make([]byte, verifyReadChunk))
	if err != nil {
		return "", n, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// verifyHashFn is the archive check's hash function (checkListedFile's
// hashFn) for an on-demand verify: verifyHash of the opened file.
func verifyHashFn(ctx context.Context, progress func(int64)) func(*os.File) (string, error) {
	return func(fh *os.File) (string, error) {
		sum, _, err := verifyHash(ctx, fh, progress)
		return sum, err
	}
}

// verifyHashPath is the snapshot check's hash function (hashFile's shape)
// for an on-demand verify: verifyHash of the file at p.
func verifyHashPath(ctx context.Context, progress func(int64)) func(string) (string, int64, error) {
	return func(p string) (string, int64, error) {
		fh, err := os.Open(p)
		if err != nil {
			return "", 0, err
		}
		defer fh.Close()
		return verifyHash(ctx, fh, progress)
	}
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

// verifyReadChunk is the most an on-demand verify reads of a file at once:
// a cancel stops its hash within one read, and progress moves per read.
const verifyReadChunk = 1 << 20

// maxConcurrentVerifies is how many verifies read packages at once; a
// further one waits for a slot (reported queued), so verifies of several
// large models do not all compete with model loads for the disk.
const maxConcurrentVerifies = 2

// verifyState is one verify entry of the current document. Its fields are
// guarded by Installer.mu unless noted.
type verifyState struct {
	// Immutable after creation.
	id           string
	installJobID string
	cancel       context.CancelFunc
	// after holds the stopped channels of the deletes of the same package
	// that ran when the verify was adopted: it starts once they ended.
	after []<-chan struct{}
	// stopped is closed when the worker ended (a delete of the same
	// package waits for it).
	stopped chan struct{}
	// done and total are the bytes checked so far and the package's bytes,
	// queued is set until the verify holds a verify slot (atomic: the
	// worker writes them without mu).
	done   atomic.Int64
	total  atomic.Int64
	queued atomic.Bool

	terminal *transfer.JobReport
}

// applyVerifiesLocked adopts the document's verify entries like
// applyDeletesLocked: an entry that left it is cancelled and no longer
// reported, its worker kept in the stopping set until it ended; a new one
// starts at once (outside the copy concurrency; the gateway runs
// one per package, and at most maxConcurrentVerifies read at once). A new
// verify of a package a running delete removes waits for that delete to
// end. An id that taken reports (a copy or a delete of the document) is
// ignored. Caller holds mu and applyMu, after applyDeletesLocked.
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
			in.stopping[st] = struct{}{}
		}
	}
	for _, id := range order {
		if _, ok := in.verifies[id]; ok {
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		job := want[id].InstallJobID
		st := &verifyState{id: id, installJobID: job, cancel: cancel, after: in.deleteStopsLocked(job), stopped: make(chan struct{})}
		st.queued.Store(true)
		in.verifies[id] = st
		in.wg.Add(1)
		go in.verifyWorker(ctx, st)
	}
}

// verifyWorker runs one verify, once the deletes it waits for ended, and
// records its outcome while the entry is still the document's. A cancelled
// verify reports nothing; it leaves the stopping set once it ended.
func (in *Installer) verifyWorker(ctx context.Context, st *verifyState) {
	defer in.wg.Done()
	defer close(st.stopped)
	rep, ok := transfer.JobReport{}, false
	if waitStopped(ctx, st.after) {
		rep, ok = in.runVerify(ctx, st)
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	st.cancel()
	delete(in.stopping, st)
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
	if !in.takeVerifySlot(ctx, st) {
		return transfer.JobReport{}, false
	}
	defer func() { <-in.verifySlots }()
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

// takeVerifySlot waits for one of the maxConcurrentVerifies slots (the
// verify stays queued meanwhile) and reports false when ctx ended first.
// The caller gives the slot back.
func (in *Installer) takeVerifySlot(ctx context.Context, st *verifyState) bool {
	select {
	case in.verifySlots <- struct{}{}:
		st.queued.Store(false)
		return true
	case <-ctx.Done():
		return false
	}
}

// waitStopped waits until every channel in chans is closed and reports
// false when ctx ended first.
func waitStopped(ctx context.Context, chans []<-chan struct{}) bool {
	for _, c := range chans {
		select {
		case <-c:
		case <-ctx.Done():
			return false
		}
	}
	return true
}

// verifyStopsLocked returns the stopped channels of the verifies of
// installJobID, current or cancelled and not yet stopped (stopping): a
// delete of that package waits for them, so it never removes files a verify
// still holds open (on Windows the removal of an open file fails). A
// cancelled verify stops within one read of the file it is hashing
// (verifyReader). Caller holds mu.
func (in *Installer) verifyStopsLocked(installJobID string) []<-chan struct{} {
	var out []<-chan struct{}
	for _, v := range in.verifies {
		if v.installJobID == installJobID {
			out = append(out, v.stopped)
		}
	}
	for v := range in.stopping {
		if v.installJobID == installJobID {
			out = append(out, v.stopped)
		}
	}
	return out
}

// deleteStopsLocked returns the stopped channels of the current deletes of
// installJobID that are still running: a verify of that package waits for
// them and then finds it removed (install.package_not_installed) or, after
// a refused delete, checks it. Caller holds mu.
func (in *Installer) deleteStopsLocked(installJobID string) []<-chan struct{} {
	var out []<-chan struct{}
	for _, d := range in.deletes {
		if d.installJobID == installJobID && d.terminal == nil {
			out = append(out, d.stopped)
		}
	}
	return out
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

// verifyReportsLocked appends the report entries of the current verifies:
// the outcome once finished, queued while waiting for a delete or a verify
// slot, else verifying with the bytes checked so far. Caller holds mu.
func (in *Installer) verifyReportsLocked(jobs []transfer.JobReport) []transfer.JobReport {
	for _, v := range in.verifies {
		if v.terminal != nil {
			jobs = append(jobs, *v.terminal)
			continue
		}
		phase := transfer.PhaseVerifying
		if v.queued.Load() {
			phase = transfer.PhaseQueued
		}
		jobs = append(jobs, transfer.JobReport{JobID: v.id, Phase: phase, BytesDone: v.done.Load(), BytesTotal: v.total.Load()})
	}
	return jobs
}
