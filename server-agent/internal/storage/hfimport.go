// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"context"
	"crypto/sha1" //nolint:gosec // git blob ids are SHA-1; this verifies them, it does not rely on SHA-1 for trust
	"errors"
	"log/slog"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/resumable"
	"op-ai-server-agent/internal/transfer"
	"os"
	"sort"
	"strconv"
	"sync"
	"time"
)

// Import limits and retry policy.
const (
	hfMaxImportFiles   = hfMaxListFiles
	hfMaxAttempts      = 8 // consecutive download attempts of one file without progress
	hfBackoffBase      = time.Second
	hfBackoffMax       = time.Minute
	hfRetryAfterMax    = 2 * time.Minute
	hfMaxListsInFlight = 2
	hfMaxRequestIDLen  = 128
	// rateLimitWaitTotalMax bounds the rate-limit waits of one download
	// (they do not count as failed attempts); past it the download fails
	// with the rate-limit code.
	rateLimitWaitTotalMax = 24 * time.Hour
)

// importJob is one Hugging Face or GitHub import of the document: its files
// are downloaded from src into staging, verified and installed. The fields
// above mu are set before the job is published and never change afterwards;
// the ones below are guarded by mu.
type importJob struct {
	jobID    string
	src      importSource
	codes    importCodes
	pkg      transfer.PackageSpec // normalised: a model from the HF list, or a GitHub asset's binary
	root     *os.Root
	rootDir  string
	pkgDir   string
	staging  string
	files    []*importFile
	validJob bool
	intent   *installIntent
	ctx      context.Context
	cancel   context.CancelFunc

	mu      sync.Mutex
	phase   string // a transfer.Phase* value
	errCode string
	errMsg  string
	result  *transfer.JobResult
	current string
	meter   rateMeter
	gone    bool // left the document
	running bool // the worker goroutine has not exited
	removed bool // staging was removed (or handed to discardStaging)
	// inspecting is the open archive of a running binary inspection; closing
	// it (Close, the job leaving) aborts the inspection.
	inspecting *os.File
	// waitCode and waitMsg say why a started job waits (a rate limit until
	// its reset): it reports queued with them as a non-terminal reason.
	waitCode, waitMsg string

	// slot is the worker's hold on an import slot; only the worker
	// goroutine touches it.
	slot importSlot
}

// importSlot is a worker's hold on one of the server's import slots
// (importSem). A worker gives its slot back while it waits for a rate-limit
// reset, so other imports run meanwhile.
type importSlot struct {
	sem  chan struct{}
	held bool
}

// acquire takes a slot; false when ctx ended first.
func (sl *importSlot) acquire(ctx context.Context) bool {
	select {
	case sl.sem <- struct{}{}:
		sl.held = true
		return true
	case <-ctx.Done():
		return false
	}
}

// release gives the slot back when it is held.
func (sl *importSlot) release() {
	if sl.held {
		<-sl.sem
		sl.held = false
	}
}

// importSource is where an import's files come from.
type importSource interface {
	// download appends the rest of file f to dst, resuming where dst ends
	// when the source allows it; a transient failure is a retryable
	// fetchError and the caller resumes from dst.Offset().
	download(ctx context.Context, f transfer.HFFileSpec, dst *resumable.File, progress func(int64)) error
}

// importCodes are the error codes and the hash mismatch message of an
// import, per source.
type importCodes struct {
	download     downloadCodes
	hashMismatch string
	hashMsg      string // the message of a file whose SHA-256 differs from the expected one
}

var hfImportCodes = importCodes{
	download:     hfDownloadCodes,
	hashMismatch: errHFHashMismatch,
	hashMsg:      "file content does not match its LFS SHA-256",
}

// hfSource downloads the files of one repository commit from Hugging Face.
type hfSource struct {
	c            *hfClient
	repo, commit string
}

func (h hfSource) download(ctx context.Context, f transfer.HFFileSpec, dst *resumable.File, progress func(int64)) error {
	return h.c.download(ctx, h.repo, h.commit, f, dst, progress)
}

// An importFile's spec is a Hugging Face file, or a GitHub asset as an
// LFS-like one: its SHA-256 (GitHub's digest) known in advance, resumable.
type importFile struct {
	spec     transfer.HFFileSpec
	staged   string // .staging/<job>/files/<index>
	done     int64  // bytes on disk (mu)
	complete bool   // (mu)
	sum      string // SHA-256 once complete (mu)
}

// newHFImportJob validates spec and restores or creates its staging
// (setupImport).
func (s *Server) newHFImportJob(spec transfer.HFImport) *importJob {
	j := s.newImportJob(spec.JobID, hfSource{c: s.hf, repo: spec.Repo, commit: spec.Commit}, hfImportCodes)
	if f := s.validateHFImport(j, spec); f != nil {
		j.phase, j.errCode, j.errMsg = transfer.PhaseFailed, f.code, f.msg
		return j
	}
	s.setupImport(j)
	return j
}

// newImportJob is a queued import job of src, not yet validated.
func (s *Server) newImportJob(jobID string, src importSource, codes importCodes) *importJob {
	ctx, cancel := context.WithCancel(s.ctx)
	return &importJob{
		jobID: jobID, src: src, codes: codes, validJob: validID(jobID), ctx: ctx, cancel: cancel,
		phase: transfer.PhaseQueued, slot: importSlot{sem: s.importSem},
	}
}

// setupImport restores or creates a validated job's staging. It leaves the
// job queued (a worker downloads), installing with an intent (a worker
// completes the interrupted install), done (a matching manifest exists) or
// failed.
func (s *Server) setupImport(j *importJob) {
	ij := j.installJob()
	if done, f := s.matchingManifest(ij); f != nil {
		s.failImportSetup(j, f)
		return
	} else if done != nil {
		j.phase, j.result = transfer.PhaseDone, done
		return
	}
	if in, f := s.loadIntent(ij); f != nil {
		s.failImportSetup(j, f)
		return
	} else if in != nil {
		j.intent = in
		for i, f := range j.files {
			f.done, f.complete, f.sum = f.spec.Size, true, in.Files[i].SHA256
		}
		j.phase = transfer.PhaseInstalling
		return
	}
	if f := s.destinationFree(ij); f != nil {
		s.failImportSetup(j, f)
		return
	}
	if f := s.restoreImportStaging(j); f != nil {
		s.failImportSetup(j, f)
		return
	}
	if remaining := j.remainingLocked(); remaining > 0 {
		if f := reserveFailure(s.space.Reserve(j.jobID, j.rootDir, remaining), j.codes.download.noSpace, "import"); f != nil {
			s.failImportSetup(j, f)
			return
		}
	}
}

func (s *Server) failImportSetup(j *importJob, f *jobFailure) {
	j.phase, j.errCode, j.errMsg = transfer.PhaseFailed, f.code, f.msg
	s.space.Release(j.jobID)
	if j.validJob && j.root != nil {
		s.discardStaging(j.root, j.jobID)
	}
	j.removed = true
}

func (s *Server) validateHFImport(j *importJob, h transfer.HFImport) *jobFailure {
	if f := s.validateHFTarget(j, h); f != nil {
		return f
	}
	p := h.Package
	if len(h.Files) == 0 || len(h.Files) > hfMaxImportFiles {
		return hfInvalid("invalid number of files")
	}
	// The package's file list, when the document carries one, must be the
	// import's: same rel_paths and sizes in the same order.
	if len(p.Files) != 0 && len(p.Files) != len(h.Files) {
		return hfInvalid("package files do not match the import files")
	}
	if msg := checkHFFiles(h.Files, p.Files); msg != "" {
		return hfInvalid(msg)
	}
	j.pkg = transfer.PackageSpec{ID: p.ID, Kind: p.Kind, Category: p.Category, Name: p.Name}
	for i, f := range h.Files {
		j.pkg.Files = append(j.pkg.Files, transfer.FileSpec{RelPath: f.RelPath, Size: f.Size})
		j.files = append(j.files, &importFile{spec: f, staged: j.staging + "/files/" + strconv.Itoa(i)})
	}
	return nil
}

// hfInvalid is an hf.invalid_request failure.
func hfInvalid(msg string) *jobFailure { return &jobFailure{errHFInvalidRequest, msg} }

// validateHFTarget checks the import's job id, repository, commit and
// package coordinates and resolves its storage root, package directory and
// staging directory into j.
func (s *Server) validateHFTarget(j *importJob, h transfer.HFImport) *jobFailure {
	if !j.validJob {
		return hfInvalid("invalid job id")
	}
	p := h.Package
	if !validHFRepo(h.Repo) || !validHFCommit(h.Commit) {
		return &jobFailure{errHFInvalidRepo, "invalid repository or commit"}
	}
	if !validID(p.ID) {
		return hfInvalid("invalid package id")
	}
	if p.Kind != pkgfmt.KindModel {
		return hfInvalid("a hugging face import is a model package")
	}
	if p.Platform != "" {
		return hfInvalid("a model package has no platform")
	}
	rootName, pkgDir, err := packageDir(p.Kind, p.Category, p.Name, p.Version, p.Variant)
	if err != nil {
		return hfInvalid("invalid package coordinates")
	}
	root, dir := s.rootFor(rootName)
	if root == nil {
		return &jobFailure{errDirNotConfigured, "no storage directory is configured for this package kind"}
	}
	j.root, j.rootDir, j.pkgDir = root, dir, pkgDir
	j.staging = stagingDirName + "/" + j.jobID
	return nil
}

// checkHFFiles checks every import file and, when the package carries a file
// list (pkgFiles, already the same length), that it matches the import's in
// order; then the rel_paths as a set. It returns the first problem, "" when
// none.
func checkHFFiles(files []transfer.HFFileSpec, pkgFiles []transfer.FileSpec) string {
	rels := make([]string, 0, len(files))
	for i, f := range files {
		if msg := checkHFFile(f); msg != "" {
			return msg
		}
		if len(pkgFiles) != 0 && (pkgFiles[i].RelPath != f.RelPath || pkgFiles[i].Size != f.Size) {
			return "package files do not match the import files"
		}
		rels = append(rels, f.RelPath)
	}
	return checkRelPaths(rels)
}

// checkHFFile checks one import file's repository path, rel_path, size and
// content id (the LFS SHA-256, else the git blob id).
func checkHFFile(f transfer.HFFileSpec) string {
	if !validHFPath(f.Path) {
		return "invalid repository file path"
	}
	if !pkgfmt.ValidRelPath(f.RelPath) {
		return "invalid file path"
	}
	if f.Size < 0 || f.Size > maxUploadFileSize {
		return "invalid file size"
	}
	if f.LFSSHA256 != "" {
		if !pkgfmt.ValidSHA256(f.LFSSHA256) {
			return "invalid LFS SHA-256"
		}
	} else if !hfBlobIDRE.MatchString(f.BlobID) {
		return "a non-LFS file needs its git blob id"
	}
	return ""
}

// restoreImportStaging creates the staging directory and reads every file's
// checkpoint. A complete file gets its sum.
func (s *Server) restoreImportStaging(j *importJob) *jobFailure {
	ioFail := &jobFailure{j.codes.download.ioFailed, "staging could not be prepared"}
	if err := j.root.MkdirAll(j.staging+"/files", 0o700); err != nil {
		slog.Warn("storage: import staging failed", "job", j.jobID, "error", logErr(err))
		return ioFail
	}
	for _, f := range j.files {
		rf, err := resumable.OpenIn(j.root, f.staged)
		if err != nil {
			slog.Warn("storage: import staging failed", "job", j.jobID, "error", logErr(err))
			return ioFail
		}
		if rf.Offset() > f.spec.Size {
			if err := rf.Reset(); err != nil {
				_ = rf.Close()
				return ioFail
			}
		}
		f.done = rf.Offset()
		if f.done == f.spec.Size {
			f.complete, f.sum = true, rf.Sum()
		}
		_ = rf.Close()
	}
	return nil
}

// installJob snapshots the import for the shared install path. An LFS file's
// SHA-256 is known in advance and pins the manifest; a non-LFS file's is
// computed.
func (j *importJob) installJob() *installJob {
	ij := &installJob{
		ctx: j.ctx, jobID: j.jobID, spec: j.pkg, root: j.root, pkgDir: j.pkgDir,
		staging: j.staging, ioCode: j.codes.download.ioFailed, gone: j.isGone,
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, f := range j.files {
		ij.files = append(ij.files, installFile{rel: f.spec.RelPath, staged: f.staged, size: f.spec.Size, sum: f.sum, expected: f.spec.LFSSHA256})
	}
	return ij
}

func (j *importJob) remainingLocked() int64 {
	var r int64
	for _, f := range j.files {
		r += f.spec.Size - f.done
	}
	return r
}

func (j *importJob) isGone() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.gone
}

func (j *importJob) needsWorker() bool {
	return j.phase == transfer.PhaseQueued || (j.phase == transfer.PhaseInstalling && j.intent != nil)
}

// fail records a terminal failure (a done or failed job stays as it is).
func (j *importJob) fail(code, msg string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.phase == transfer.PhaseDone || j.phase == transfer.PhaseFailed {
		return
	}
	j.phase, j.errCode, j.errMsg, j.current = transfer.PhaseFailed, code, msg, ""
}

func (j *importJob) setPhase(p string) {
	j.mu.Lock()
	j.phase = p
	if p != transfer.PhaseTransferring {
		j.current = ""
	}
	j.mu.Unlock()
}

// leave marks the job as gone from the document and aborts its worker. The
// staging goes now when no worker runs, else when the worker exits.
func (s *Server) leaveImport(j *importJob) {
	j.mu.Lock()
	j.gone = true
	rm := !j.running && !j.removed && j.validJob && j.root != nil
	if rm {
		j.removed = true
	}
	j.mu.Unlock()
	j.cancel()
	j.abortInspection()
	s.space.Release(j.jobID)
	if rm {
		s.discardStaging(j.root, j.jobID)
	}
}

// exitWorker ends the worker; a terminal or leaving job's staging goes. After
// Close aborted the worker the staging stays for the next start.
func (s *Server) exitWorker(j *importJob) {
	j.cancel() // nothing runs on the job's context any more
	j.mu.Lock()
	j.running = false
	terminal := j.phase == transfer.PhaseDone || j.phase == transfer.PhaseFailed
	rm := (j.gone || terminal) && !j.removed && j.validJob && j.root != nil
	if rm {
		j.removed = true
	}
	j.mu.Unlock()
	if rm {
		s.discardStaging(j.root, j.jobID)
	}
}

// spawnImport starts the worker of a job that needs one. Called before the
// job is published; after Close started nothing is spawned.
func (s *Server) spawnImport(j *importJob) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing.Load() {
		return false
	}
	s.wg.Add(1)
	j.mu.Lock()
	j.running = true
	j.mu.Unlock()
	return true
}

// runImport downloads, verifies and installs one import. At most
// MaxConcurrent imports transfer at once (the gateway queues; this is
// defence in depth); completing an interrupted install needs no slot.
func (s *Server) runImport(j *importJob) {
	defer s.wg.Done()
	defer s.exitWorker(j)
	var listing *pkgfmt.Listing
	if j.intent == nil {
		l, ok := s.fetchImport(j)
		if !ok {
			return
		}
		listing = l
	}
	j.setPhase(transfer.PhaseInstalling)
	res, f := s.finalizePackage(j.installJob(), listing, j.intent)
	if f == errSimulatedCrash || f == errAborted {
		return
	}
	s.space.Release(j.jobID)
	if f != nil {
		j.fail(f.code, f.msg)
		return
	}
	j.mu.Lock()
	j.phase, j.result, j.current = transfer.PhaseDone, res, ""
	j.mu.Unlock()
	s.rescan()
}

// fetchImport downloads and verifies a job's files, and inspects a binary
// package's archive, holding an import slot. It reports false when the
// worker is to stop: the job failed (recorded), or Close (staging kept) or
// the job leaving (staging goes) aborted it.
func (s *Server) fetchImport(j *importJob) (*pkgfmt.Listing, bool) {
	if !j.slot.acquire(j.ctx) {
		return nil, false
	}
	f := s.transferImport(j)
	if f == nil {
		f = s.verifyImport(j)
	}
	var listing *pkgfmt.Listing
	if f == nil && j.pkg.Kind == pkgfmt.KindBinary {
		listing, f = s.inspectImport(j)
	}
	j.slot.release()
	if j.ctx.Err() != nil || f == errAborted {
		return nil, false
	}
	if f != nil {
		j.fail(f.code, f.msg)
		s.space.Release(j.jobID)
		return nil, false
	}
	return listing, true
}

// inspectImport lists a binary package's verified archive (pkgfmt, the
// same inspection as an upload's), so the result carries its entries. A
// refused archive fails the job with the archive code.
func (s *Server) inspectImport(j *importJob) (*pkgfmt.Listing, *jobFailure) {
	f, err := j.root.Open(j.files[0].staged)
	if err != nil {
		slog.Warn("storage: import archive could not be opened", "job", j.jobID, "error", logErr(err))
		return nil, &jobFailure{j.codes.download.ioFailed, "archive could not be read"}
	}
	j.mu.Lock()
	if j.gone || j.ctx.Err() != nil {
		j.mu.Unlock()
		_ = f.Close()
		return nil, errAborted
	}
	j.inspecting = f
	j.mu.Unlock()
	l, err := pkgfmt.InspectFile(f, j.pkg.ArchiveFormat, pkgfmt.DefaultLimits)
	j.mu.Lock()
	j.inspecting = nil
	j.mu.Unlock()
	_ = f.Close()
	if j.ctx.Err() != nil {
		return nil, errAborted
	}
	if err != nil {
		var ae *pkgfmt.ArchiveError
		if errors.As(err, &ae) {
			return nil, &jobFailure{ae.Code, "archive refused: " + ae.Code}
		}
		slog.Warn("storage: import archive inspection failed", "job", j.jobID, "error", logErr(err))
		return nil, &jobFailure{j.codes.download.ioFailed, "archive could not be read"}
	}
	return &l, nil
}

// abortInspection closes a running inspection's archive (Close, or the job
// leaving the document), which makes the inspection fail at once.
func (j *importJob) abortInspection() {
	j.mu.Lock()
	f := j.inspecting
	j.mu.Unlock()
	if f != nil {
		_ = f.Close()
	}
}

// transferImport downloads every file not yet complete, retrying transient
// failures with backoff; each retry resumes from the file's checkpoint.
func (s *Server) transferImport(j *importJob) *jobFailure {
	j.setPhase(transfer.PhaseTransferring)
	for _, f := range j.files {
		j.mu.Lock()
		complete := f.complete
		j.mu.Unlock()
		if complete {
			continue
		}
		if fl := s.downloadImportFile(j, f); fl != nil {
			return fl
		}
	}
	return nil
}

func (s *Server) downloadImportFile(j *importJob, f *importFile) *jobFailure {
	rf, err := resumable.OpenIn(j.root, f.staged)
	if err != nil {
		slog.Warn("storage: import staging failed", "job", j.jobID, "error", logErr(err))
		return &jobFailure{j.codes.download.ioFailed, "staging could not be opened"}
	}
	defer rf.Close()
	start := s.opts.Now()
	j.mu.Lock()
	f.done, j.current = rf.Offset(), f.spec.RelPath
	j.mu.Unlock()
	progress := func(off int64) {
		now := s.opts.Now()
		j.mu.Lock()
		if d := off - f.done; d > 0 {
			j.meter.add(start, now, d)
		}
		f.done = off
		s.space.Update(j.jobID, j.remainingLocked())
		j.mu.Unlock()
	}
	if fl := s.downloadWithRetries(j, f, rf, progress); fl != nil {
		return fl
	}
	if rf.Offset() != f.spec.Size {
		return &jobFailure{j.codes.download.sizeMismatch, "file size differs from its listed size"}
	}
	sum := rf.Sum()
	if f.spec.LFSSHA256 != "" && sum != f.spec.LFSSHA256 {
		// Fail fast; verifyImport checks every file again.
		return &jobFailure{j.codes.hashMismatch, j.codes.hashMsg}
	}
	j.mu.Lock()
	f.done, f.complete, f.sum = f.spec.Size, true, sum
	j.mu.Unlock()
	return nil
}

// downloadWithRetries runs download attempts of f into rf until one
// succeeds, a failure is final, the job is aborted, or hfMaxAttempts
// consecutive attempts made no progress. A free retry (a rate limit waiting
// for its reset) is not counted as an attempt, but the free waits are
// bounded in total (nextRetry).
func (s *Server) downloadWithRetries(j *importJob, f *importFile, rf *resumable.File, progress func(int64)) *jobFailure {
	var st retryState
	for {
		before := rf.Offset()
		err := j.src.download(j.ctx, f.spec, rf, progress)
		if err == nil {
			return nil
		}
		he, fl := retryableImportFailure(j, rf, err)
		if fl != nil {
			return fl
		}
		if rf.Offset() > before {
			st.failures = 0
		}
		d, fl := s.nextRetry(&st, he)
		if fl != nil {
			return fl
		}
		if !s.waitHFRetry(j, d, he) {
			return errAborted
		}
	}
}

// retryState is what downloadWithRetries counts: consecutive failed
// attempts without progress and the free (rate-limit) waiting so far.
type retryState struct {
	failures   int
	freeWaited time.Duration
}

// nextRetry counts a failed attempt and returns the wait before the next
// one, or the failure that ends the download: hfMaxAttempts counted
// failures, or free waits beyond the total bound.
func (s *Server) nextRetry(st *retryState, he *fetchError) (time.Duration, *jobFailure) {
	if !he.free {
		st.failures++
	}
	if st.failures >= hfMaxAttempts {
		return 0, &jobFailure{he.code, he.msg + " (retries exhausted)"}
	}
	d := s.retryWait(max(st.failures, 1), he)
	if he.free {
		limit := rateLimitWaitTotalMax
		if h := s.opts.hooks.rateLimitWaitTotal; h > 0 {
			limit = h
		}
		if st.freeWaited += d; st.freeWaited > limit {
			return 0, &jobFailure{he.code, he.msg + " (still limited after the longest wait)"}
		}
	}
	return d, nil
}

// retryableImportFailure classifies a failed download attempt: the
// retryable fetchError (with what arrived checkpointed), or the failure that
// ends the download (an aborted job keeps what arrived for the next start).
func retryableImportFailure(j *importJob, rf *resumable.File, err error) (*fetchError, *jobFailure) {
	if j.ctx.Err() != nil {
		_ = rf.Checkpoint() // keep what arrived for the next start
		return nil, errAborted
	}
	var he *fetchError
	if !errors.As(err, &he) {
		return nil, &jobFailure{j.codes.download.ioFailed, "download failed"}
	}
	if !he.retryable {
		return nil, &jobFailure{he.code, he.msg}
	}
	if cerr := rf.Checkpoint(); cerr != nil {
		wf := writeFailure(cerr, j.codes.download)
		return nil, &jobFailure{wf.code, wf.msg}
	}
	return he, nil
}

// waitHFRetry waits d before a retry; false when the job ended first. A
// free wait (a rate limit until its reset) gives the import slot back, takes
// one again afterwards and reports the job queued with the reason meanwhile:
// the reason stays until a slot is held again (also while the job waits for
// one after the reset), so the gateway never counts the job against the
// server's import cap while it holds no slot. Every way out of a free wait
// clears the reason.
func (s *Server) waitHFRetry(j *importJob, d time.Duration, he *fetchError) bool {
	if h := s.opts.hooks.retryWait; h != nil {
		d = h(d)
	}
	if he.free {
		j.slot.release()
		j.setWaiting(he)
	}
	t := time.NewTimer(d)
	select {
	case <-t.C:
	case <-j.ctx.Done():
		t.Stop()
		j.setWaiting(nil)
		return false
	}
	if he.free {
		ok := j.slot.acquire(j.ctx)
		// Cleared on both outcomes, like the timer's abort above: the job
		// either holds a slot again or has ended.
		j.setWaiting(nil)
		return ok
	}
	return true
}

// setWaiting records why the started job waits (he's code, with the reset
// time when known), or clears it (nil): a waiting job reports queued with
// the reason, without a rate.
func (j *importJob) setWaiting(he *fetchError) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if he == nil {
		j.waitCode, j.waitMsg = "", ""
		return
	}
	j.waitCode, j.waitMsg = he.code, he.msg
	if !he.resetAt.IsZero() {
		j.waitMsg += " until " + he.resetAt.UTC().Format(time.RFC3339)
	}
}

// retryWait is the wait before the n-th retry: the answer's Retry-After
// (capped at the error's waitMax, else hfRetryAfterMax) or an exponential
// backoff.
func (s *Server) retryWait(n int, he *fetchError) time.Duration {
	if he.retryAfter > 0 {
		limit := hfRetryAfterMax
		if he.waitMax > 0 {
			limit = he.waitMax
		}
		return min(he.retryAfter, limit)
	}
	return s.hfBackoff(n)
}

func (s *Server) hfBackoff(n int) time.Duration {
	if h := s.opts.hooks.hfBackoff; h != nil {
		return h(n)
	}
	d := hfBackoffBase << min(n-1, 10)
	return min(d, hfBackoffMax)
}

// verifyImport checks every file: an LFS file's (or GitHub asset's) SHA-256
// against the expected one, a non-LFS file's git blob id (SHA-1 over
// "blob <size>\0" + content) against the listed one. The SHA-256 of every
// file is already known from staging.
func (s *Server) verifyImport(j *importJob) *jobFailure {
	j.setPhase(transfer.PhaseVerifying)
	for _, f := range j.files {
		j.mu.Lock()
		sum := f.sum
		j.mu.Unlock()
		if f.spec.LFSSHA256 != "" {
			if sum != f.spec.LFSSHA256 {
				return &jobFailure{j.codes.hashMismatch, j.codes.hashMsg}
			}
			continue
		}
		blob, err := hashFilePrefixed(j.ctx, j.root, f.staged, sha1.New(), gitBlobPrefix(f.spec.Size)) //nolint:gosec // git blob id
		if j.ctx.Err() != nil {
			return errAborted
		}
		if err != nil {
			return &jobFailure{j.codes.download.ioFailed, "staged file could not be read"}
		}
		if blob != f.spec.BlobID {
			return &jobFailure{j.codes.hashMismatch, "file content does not match its git blob id"}
		}
	}
	return nil
}

func (j *importJob) report(now time.Time) transfer.JobReport {
	j.mu.Lock()
	defer j.mu.Unlock()
	r := transfer.JobReport{JobID: j.jobID, Phase: j.phase, CurrentFile: j.current}
	for _, f := range j.files {
		r.BytesDone += f.done
		r.BytesTotal += f.spec.Size
	}
	switch j.phase {
	case transfer.PhaseTransferring:
		if j.waitCode != "" {
			// Not a failure: the reason a started job waits, like
			// install.dependency_pending on a queued copy.
			r.Phase, r.ErrorCode, r.ErrorMessage = transfer.PhaseQueued, j.waitCode, j.waitMsg
			break
		}
		r.RateBPS = j.meter.value(now)
	case transfer.PhaseDone:
		r.Result, r.CurrentFile = j.result, ""
		r.BytesDone, r.BytesTotal = 0, 0
		for _, f := range j.result.Files {
			r.BytesDone += f.Size
			r.BytesTotal += f.Size
		}
	case transfer.PhaseFailed:
		r.ErrorCode, r.ErrorMessage, r.CurrentFile = j.errCode, j.errMsg, ""
	}
	return r
}

// listJob is one list request of the document (Hugging Face or GitHub):
// run once, its result kept until the request leaves the document.
type listJob[Req, Res any] struct {
	req    Req
	cancel context.CancelFunc
	done   bool // s.mu
	result Res  // s.mu
}

// hfList is one Hugging Face list request.
type hfList = listJob[transfer.HFListRequest, transfer.HFListResult]

// validRequestID bounds a list request id (it is only a key and echoed).
func validRequestID(id string) bool {
	if id == "" || len(id) > hfMaxRequestIDLen {
		return false
	}
	for i := 0; i < len(id); i++ {
		if c := id[i]; c <= 0x20 || c >= 0x7f {
			return false
		}
	}
	return true
}

// spawnList runs one list request in the background, at most
// hfMaxListsInFlight at once (Hugging Face and GitHub together). A run that
// ends because ctx is done (the request left the document, or Close)
// records nothing.
func spawnList[Req, Res any](ctx context.Context, s *Server, l *listJob[Req, Res], run func(context.Context, Req) Res) {
	if s.closing.Load() {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		select {
		case s.listSem <- struct{}{}:
		case <-ctx.Done():
			return
		}
		defer func() { <-s.listSem }()
		res := run(ctx, l.req)
		if ctx.Err() != nil {
			return // left the document or Close
		}
		s.mu.Lock()
		l.done, l.result = true, res
		s.mu.Unlock()
	}()
}

// applyListsLocked starts the list requests new in the document (first of
// each valid id wins) and forgets the ones that left it (aborting a running
// one). Called with s.mu held.
func applyListsLocked[Req, Res any](s *Server, held map[string]*listJob[Req, Res], reqs []Req, id func(Req) string, run func(context.Context, Req) Res) {
	want := map[string]Req{}
	for _, r := range reqs {
		if !validRequestID(id(r)) {
			continue
		}
		if _, dup := want[id(r)]; !dup {
			want[id(r)] = r
		}
	}
	for k, l := range held {
		if _, ok := want[k]; !ok {
			l.cancel()
			delete(held, k)
		}
	}
	ids := make([]string, 0, len(want))
	for k := range want {
		ids = append(ids, k)
	}
	sort.Strings(ids)
	for _, k := range ids {
		if _, ok := held[k]; ok {
			continue
		}
		ctx, cancel := context.WithCancel(s.ctx)
		l := &listJob[Req, Res]{req: want[k], cancel: cancel}
		held[k] = l
		spawnList(ctx, s, l, run)
	}
}

// doneListResults returns the results of the finished list requests in
// held, by id. Called with s.mu held.
func doneListResults[Req, Res any](held map[string]*listJob[Req, Res]) []Res {
	ids := make([]string, 0, len(held))
	for k, l := range held {
		if l.done {
			ids = append(ids, k)
		}
	}
	sort.Strings(ids)
	out := make([]Res, 0, len(ids))
	for _, k := range ids {
		out = append(out, held[k].result)
	}
	return out
}

// runHFList resolves and lists one Hugging Face repository.
func (s *Server) runHFList(ctx context.Context, req transfer.HFListRequest) transfer.HFListResult {
	res := transfer.HFListResult{RequestID: req.RequestID}
	rev := req.Revision
	if rev == "" {
		rev = "main"
	}
	commit, files, truncated, err := s.hf.List(ctx, req.Repo, rev)
	if err != nil {
		var he *fetchError
		if errors.As(err, &he) {
			res.ErrorCode, res.ErrorMessage = he.code, he.msg
		} else {
			res.ErrorCode, res.ErrorMessage = errHFUnavailable, "hugging face could not be listed"
		}
		return res
	}
	res.Commit, res.Files, res.Truncated = commit, files, truncated
	return res
}

// applyHFListsLocked applies the document's Hugging Face list requests.
// Called with s.mu held.
func (s *Server) applyHFListsLocked(reqs []transfer.HFListRequest) {
	applyListsLocked(s, s.lists, reqs, func(r transfer.HFListRequest) string { return r.RequestID }, s.runHFList)
}
