// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package storage is the storage-server role of the agent: it keeps binaries
// as <binaries_dir>/<name>/<version>.<zip|tar.gz> and models as
// <models_dir>/<category>/<name>/<rel_path>, with a local manifest per package
// under .catalog, per-job staging under .staging and a content store under
// .blobs that every package file is hard-linked into (blobStore). It consumes the
// gateway's transfer document (transfer.Consumer). Every filesystem operation
// below a storage directory goes through an os.Root opened once in New, and
// every path is computed from validated segments, never taken from a document.
//
// os.Root confines symlinks to the storage root but still follows a symlink
// inside it. The agent never creates symlinks, so a symlink planted inside the
// root by someone with write access to the directory is accepted residual risk
// (it could redirect a delete or an inventory stat to another path in the
// same root, never outside it).
package storage

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"op-ai-server-agent/internal/diskspace"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/sample"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

const rescanInterval = 5 * time.Minute

// Error codes carried in a job report.
const errDeleteFailed = "storage.delete_failed"

// Options configures a Server. An empty directory disables that half.
type Options struct {
	BinariesDir, ModelsDir string
	ListenHost             string
	ListenPort             int
	HFTokenEnv, HFEndpoint string
	// GitHubTokenEnv names the environment variable holding the optional
	// GitHub token (empty = unauthenticated).
	GitHubTokenEnv  string
	MaxConcurrent   int
	MaxTransferMbps int
	GetCertificate  func(*tls.ClientHelloInfo) (*tls.Certificate, error)
	LeafLoaded      func() bool
	// ReloadLeaf re-reads the gateway-issued leaf from cert_dir; ReloadCert
	// calls it first (nil = nothing to reload).
	ReloadLeaf func() error
	// Mirror, when set, serves /v1/mirror/ and /v1/mirror-sync/ on the
	// listener (the storage mirror's read and sync routes; it gets the full
	// request path).
	Mirror http.Handler
	// Areas, when set, serves /v1/areas/ on the listener (the file areas'
	// chunk, journal and checkpoint routes; it gets the full request path).
	// It also lets the server run with only an areas directory.
	Areas http.Handler
	Now   func() time.Time
	// Reservations, when set, is the space tracker shared with the other
	// writers on this host (the copy-target installer), so concurrent jobs of
	// both roles do not overcommit one volume. nil = the server keeps its own.
	Reservations *diskspace.Reservations

	// Test hooks for the space reservations (nil = diskspace.Free and
	// diskspace.VolumeOf).
	freeSpace func(string) (uint64, error)
	volumeOf  func(string) string
	hooks     testHooks
}

// Server is the storage role. It implements transfer.Consumer.
type Server struct {
	opts Options
	bin  *os.Root
	mod  *os.Root
	// binBlobs and modBlobs are the content stores of bin and mod (nil when
	// that directory is not configured).
	binBlobs *blobStore
	modBlobs *blobStore

	listening atomic.Bool
	tlsMode   atomic.Bool // new connections are served TLS (a leaf is loaded)
	lis       listenerState
	installMu sync.Mutex // see installLocked
	// undoWarned holds the job ids whose undo was deferred because a
	// manifest was unreadable (logged once per job).
	undoWarned sync.Map
	space      *diskspace.Reservations
	limiter    *rateLimiter // shared by every served copy response; nil = unlimited
	hashMu     sync.Mutex   // hashes; lock order: mu, then hashMu
	hashes     map[hashKey]*hashEntry
	closing    atomic.Bool
	wg         sync.WaitGroup // finalize, import, list, delete, discard, adopt and extract goroutines
	ctx        context.Context
	cancel     context.CancelFunc // cancelled by Close: aborts downloads, lists, hashing
	hf         *hfClient
	gh         *githubClient
	importSem  chan struct{} // MaxConcurrent transferring imports
	listSem    chan struct{} // hfMaxListsInFlight running list requests (HF and GitHub)

	mu        sync.Mutex
	firstSet  bool                          // the first document has been applied
	jobIDs    map[string]struct{}           // upload/import jobs of the last document
	jobs      map[string]transfer.JobReport // delete outcomes of jobs still in the document
	uploads   map[string]*uploadSession     // upload sessions of the document
	imports   map[string]*importJob         // Hugging Face and GitHub imports of the document
	deleting  map[string]struct{}           // deletes running in the background
	deleteDoc map[string]struct{}           // delete job ids of the last document
	lists     map[string]*hfList            // Hugging Face list requests of the document
	ghLists   map[string]*ghList            // GitHub list requests of the document
	grants    map[string]*copyGrant         // copy grants of the document
	// extracts holds the extract outcomes the gateway has not acknowledged
	// yet, extracting the extracts running in the background.
	extracts   map[string]transfer.JobReport
	extracting map[string]struct{}

	scanMu   sync.Mutex // one rescan at a time: an older scan never overwrites a newer one
	invMu    sync.Mutex
	inv      []sample.StoragePackageInventory
	invHash  [sha256.Size]byte
	invReady bool
	invSent  bool
	invSentH [sha256.Size]byte

	stop chan struct{}
	done chan struct{}
	once sync.Once
}

var _ transfer.Consumer = (*Server)(nil)

// New opens the configured storage directories (creating them and their
// .staging and .catalog), scans the manifests, starts the periodic rescan and
// starts adopting pre-existing package files into the content store in the
// background (adoptCatalog).
func New(opts Options) (*Server, error) {
	if opts.BinariesDir == "" && opts.ModelsDir == "" && opts.Areas == nil {
		return nil, errors.New("storage: no storage directory configured")
	}
	opts, concurrent := withServerDefaults(opts)
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		opts:       opts,
		jobIDs:     map[string]struct{}{},
		jobs:       map[string]transfer.JobReport{},
		uploads:    map[string]*uploadSession{},
		imports:    map[string]*importJob{},
		deleting:   map[string]struct{}{},
		deleteDoc:  map[string]struct{}{},
		lists:      map[string]*hfList{},
		ghLists:    map[string]*ghList{},
		grants:     map[string]*copyGrant{},
		extracts:   map[string]transfer.JobReport{},
		extracting: map[string]struct{}{},
		hashes:     map[hashKey]*hashEntry{},
		limiter:    newRateLimiter(opts.MaxTransferMbps, time.Now, time.Sleep),
		space:      opts.Reservations,
		ctx:        ctx,
		cancel:     cancel,
		hf:         newHFClient(opts.HFEndpoint, opts.HFTokenEnv),
		gh:         newGitHubClient(defaultGitHubAPI, opts.GitHubTokenEnv),
		importSem:  make(chan struct{}, concurrent),
		listSem:    make(chan struct{}, hfMaxListsInFlight),
		stop:       make(chan struct{}),
		done:       make(chan struct{}),
	}
	if s.space == nil {
		s.space = diskspace.NewReservations(opts.freeSpace, opts.volumeOf)
	}
	if n := opts.hooks.hfCheckpointEvery; n > 0 {
		s.hf.checkpointEvery, s.gh.checkpointEvery = n, n
	}
	if d := opts.hooks.hfIdle; d > 0 {
		s.hf.idle, s.gh.idle = d, d
	}
	if h := opts.hooks.githubTransport; h != nil {
		h(s.gh.tr)
	}
	if err := s.openRoots(); err != nil {
		cancel()
		return nil, err
	}
	// An extract interrupted during its commit is completed or undone
	// before the sweep, which would otherwise take blobs it still needs.
	s.recoverExtracts()
	for _, root := range s.roots() {
		s.sweepBlobs(root)
	}
	s.rescan()
	go s.rescanLoop()
	s.startAdopt()
	return s, nil
}

// withServerDefaults fills opts' unset clock and disk probes and returns the
// import concurrency (MaxConcurrent, at least 1; 2 when unset).
func withServerDefaults(opts Options) (Options, int) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.freeSpace == nil {
		opts.freeSpace = diskspace.Free
	}
	if opts.volumeOf == nil {
		opts.volumeOf = diskspace.VolumeOf
	}
	concurrent := opts.MaxConcurrent
	if concurrent < 1 {
		concurrent = 2
	}
	return opts, concurrent
}

// openRoots opens the configured storage directories; when the models
// directory fails, the already opened binaries root is closed again.
func (s *Server) openRoots() error {
	var err error
	if s.opts.BinariesDir != "" {
		if s.bin, err = openStorageRoot(s.opts.BinariesDir); err != nil {
			return err
		}
		s.binBlobs = newBlobStore(s.bin)
		s.binBlobs.ctx = s.ctx
	}
	if s.opts.ModelsDir != "" {
		if s.mod, err = openStorageRoot(s.opts.ModelsDir); err != nil {
			if s.bin != nil {
				_ = s.bin.Close()
			}
			return err
		}
		s.modBlobs = newBlobStore(s.mod)
		s.modBlobs.ctx = s.ctx
	}
	return nil
}

// blobsFor returns the content store of a configured root.
func (s *Server) blobsFor(root *os.Root) *blobStore {
	if root == s.mod && s.mod != nil {
		return s.modBlobs
	}
	return s.binBlobs
}

// sweepBlobs removes the blobs of root that no package links any more: at
// start (a stop between a delete and its sweep, or during a rollback) and
// after a discarded partial install. A failure is logged; the next sweep
// retries.
func (s *Server) sweepBlobs(root *os.Root) {
	removed, err := s.blobsFor(root).Sweep()
	if err != nil {
		slog.Warn("storage: sweeping unreferenced blobs failed", "error", logErr(err))
	}
	if removed > 0 {
		slog.Debug("storage: removed unreferenced blobs", "count", removed)
	}
}

// sweepReleasedBlobs sweeps the blobs of a deleted package's files (the
// manifest's SHA-256), so a delete costs its own files, not the whole store.
func (s *Server) sweepReleasedBlobs(root *os.Root, e catalogEntry) {
	sums := make([]string, 0, len(e.Files))
	for _, f := range e.Files {
		sums = append(sums, f.SHA256)
	}
	removed, err := s.blobsFor(root).SweepSums(sums)
	if err != nil {
		slog.Warn("storage: sweeping a deleted package's blobs failed", "package", e.ID, "error", logErr(err))
	}
	if removed > 0 {
		slog.Debug("storage: removed unreferenced blobs", "package", e.ID, "count", removed)
	}
}

func openStorageRoot(dir string) (*os.Root, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	for _, sub := range []string{stagingDirName, catalogDirName} {
		if err := r.MkdirAll(sub, 0o700); err != nil {
			_ = r.Close()
			return nil, err
		}
	}
	return r, nil
}

// Close stops the listener, aborts running archive inspections, downloads,
// list requests and recovery hashing (a restart resumes them; staging is
// kept), waits for those goroutines, stops the rescan loop and closes the
// roots. It is idempotent.
func (s *Server) Close() {
	s.once.Do(func() {
		s.mu.Lock()
		s.closing.Store(true) // under mu: no goroutine is added after this
		s.mu.Unlock()
		s.cancel()
		s.stopListener()
		s.mu.Lock()
		sessions := make([]*uploadSession, 0, len(s.uploads))
		for _, u := range s.uploads {
			sessions = append(sessions, u)
		}
		imports := make([]*importJob, 0, len(s.imports))
		for _, j := range s.imports {
			imports = append(imports, j)
		}
		s.mu.Unlock()
		for _, u := range sessions {
			u.abortInspection()
		}
		for _, j := range imports {
			j.abortInspection()
		}
		s.wg.Wait()
		close(s.stop)
		<-s.done
		if s.bin != nil {
			_ = s.bin.Close()
		}
		if s.mod != nil {
			_ = s.mod.Close()
		}
	})
}

func (s *Server) isClosing() bool { return s.closing.Load() }

// spawnFinalize runs finalize for a session on which begin succeeded. After
// Close started nothing is spawned (a restart finalizes from staging).
func (s *Server) spawnFinalize(u *uploadSession) {
	s.mu.Lock()
	if s.closing.Load() {
		s.mu.Unlock()
		u.end()
		return
	}
	s.wg.Add(1)
	s.mu.Unlock()
	go s.finalize(u)
}

func (s *Server) rescanLoop() {
	defer close(s.done)
	t := time.NewTicker(rescanInterval)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-t.C:
			s.rescan()
			s.retryListen()
		}
	}
}

// rootByName returns the root of a package root name (nil when that storage
// directory is not configured).
func (s *Server) rootByName(name string) *os.Root {
	r, _ := s.rootFor(name)
	return r
}

// roots returns the configured roots with their names.
func (s *Server) roots() map[string]*os.Root {
	m := map[string]*os.Root{}
	if s.bin != nil {
		m[rootBinaries] = s.bin
	}
	if s.mod != nil {
		m[rootModels] = s.mod
	}
	return m
}

// Caps reports the storage capabilities and live state.
func (s *Server) Caps() *sample.StorageCaps {
	hf := false
	if s.opts.HFTokenEnv != "" {
		hf = os.Getenv(s.opts.HFTokenEnv) != ""
	}
	return &sample.StorageCaps{
		BinariesDir:            s.opts.BinariesDir != "",
		ModelsDir:              s.opts.ModelsDir != "",
		ListenPort:             s.opts.ListenPort,
		Listening:              s.listening.Load(),
		TLS:                    s.listening.Load() && s.tlsMode.Load(),
		HFTokenConfigured:      hf,
		MaxConcurrentTransfers: s.opts.MaxConcurrent,
		MaxTransferMbps:        s.opts.MaxTransferMbps,
	}
}

// Apply adopts a transfer document: it sets up new upload sessions and
// Hugging Face imports, ends the ones that left, starts new list requests and
// forgets the ones that left, starts the deletes not yet answered (in the
// background, each under the install lock), drops outcomes of jobs that left the document and
// manages staging hygiene. The first Apply is authoritative for staging: the
// driver never applies before a real document is held.
func (s *Server) Apply(doc transfer.Document) {
	var st transfer.StorageSection
	if doc.Storage != nil {
		st = *doc.Storage
	}
	want := documentJobIDs(st)

	s.mu.Lock()
	first := !s.firstSet
	s.firstSet = true
	prev := s.jobIDs
	s.jobIDs = want
	s.forgetDeleteOutcomesLocked(st.Deletes)
	fresh, leaving, wantUp := s.diffUploadsLocked(st.Uploads)
	freshHF, leavingHF := s.diffImportsLocked(importSpecs(st), wantUp)
	s.applyHFListsLocked(st.HFLists)
	s.applyGitHubListsLocked(st.GitHubLists)
	s.applyGrantsLocked(st.Grants)
	s.startDeletesLocked(st.Deletes)
	forget := s.applyExtractsLocked(st.Extracts, st.ExtractAcks)
	s.mu.Unlock()

	s.forgetExtractOutcomes(forget)

	s.cleanLeftStaging(first, want, prev, leaving, leavingHF)
	s.endUploads(leaving)
	for _, j := range leavingHF {
		s.leaveImport(j)
		if j.root == nil {
			s.removeStaging(j.jobID)
		}
	}
	s.startUploads(fresh)
	s.startImports(freshHF)
}

// documentJobIDs is the set of upload and import job ids in st.
func documentJobIDs(st transfer.StorageSection) map[string]struct{} {
	want := map[string]struct{}{}
	for _, u := range st.Uploads {
		want[u.JobID] = struct{}{}
	}
	for _, h := range st.HFImports {
		want[h.JobID] = struct{}{}
	}
	for _, g := range st.GitHubImports {
		want[g.JobID] = struct{}{}
	}
	return want
}

// forgetDeleteOutcomesLocked forgets delete outcomes whose job left the
// document and records the deletes the document holds. Called with s.mu
// held.
func (s *Server) forgetDeleteOutcomesLocked(deletes []transfer.PackageDelete) {
	inDoc := map[string]struct{}{}
	for _, d := range deletes {
		inDoc[d.JobID] = struct{}{}
	}
	for id := range s.jobs {
		if _, ok := inDoc[id]; !ok {
			delete(s.jobs, id)
		}
	}
	s.deleteDoc = inDoc
}

// diffUploadsLocked compares the document's upload sessions (first of each
// job id wins) with the held ones: it returns the new specs, the held
// sessions that left (already removed from s.uploads) and the document's
// upload job ids. Called with s.mu held.
func (s *Server) diffUploadsLocked(uploads []transfer.UploadSession) (fresh []transfer.UploadSession, leaving []*uploadSession, wantUp map[string]struct{}) {
	wantUp = map[string]struct{}{}
	for _, u := range uploads {
		if _, dup := wantUp[u.JobID]; dup {
			continue
		}
		wantUp[u.JobID] = struct{}{}
		if _, held := s.uploads[u.JobID]; !held {
			fresh = append(fresh, u)
		}
	}
	for id, u := range s.uploads {
		if _, ok := wantUp[id]; !ok {
			leaving = append(leaving, u)
			delete(s.uploads, id)
		}
	}
	return fresh, leaving, wantUp
}

// importSpec is one import of the document: a Hugging Face or a GitHub one.
type importSpec struct {
	jobID string
	hf    *transfer.HFImport
	gh    *transfer.GitHubImport
}

// importSpecs lists the document's imports, the Hugging Face ones first.
func importSpecs(st transfer.StorageSection) []importSpec {
	out := make([]importSpec, 0, len(st.HFImports)+len(st.GitHubImports))
	for i := range st.HFImports {
		out = append(out, importSpec{jobID: st.HFImports[i].JobID, hf: &st.HFImports[i]})
	}
	for i := range st.GitHubImports {
		out = append(out, importSpec{jobID: st.GitHubImports[i].JobID, gh: &st.GitHubImports[i]})
	}
	return out
}

// diffImportsLocked compares the document's imports (first of each job id
// wins; an id that is an upload's is skipped) with the held ones: it returns
// the new specs and the held imports that left (already removed from
// s.imports). Called with s.mu held.
func (s *Server) diffImportsLocked(imports []importSpec, wantUp map[string]struct{}) (fresh []importSpec, leaving []*importJob) {
	wantHF := map[string]struct{}{}
	for _, h := range imports {
		if _, dup := wantHF[h.jobID]; dup {
			continue
		}
		if _, isUpload := wantUp[h.jobID]; isUpload {
			continue // one job id is one job
		}
		wantHF[h.jobID] = struct{}{}
		if _, held := s.imports[h.jobID]; !held {
			fresh = append(fresh, h)
		}
	}
	for id, j := range s.imports {
		if _, ok := wantHF[id]; !ok {
			leaving = append(leaving, j)
			delete(s.imports, id)
		}
	}
	return fresh, leaving
}

// startDeletesLocked spawns every document delete that is neither answered
// nor running. Called with s.mu held.
func (s *Server) startDeletesLocked(deletes []transfer.PackageDelete) {
	for _, d := range deletes {
		_, done := s.jobs[d.JobID]
		_, running := s.deleting[d.JobID]
		if !done && !running {
			s.spawnDeleteLocked(d)
		}
	}
}

// cleanLeftStaging manages staging hygiene: the first Apply sweeps every
// staging not in want; a later one removes the staging of each job that left
// the document, except a leaving session's or import's (that goes once
// nothing runs on it).
func (s *Server) cleanLeftStaging(first bool, want, prev map[string]struct{}, leaving []*uploadSession, leavingHF []*importJob) {
	left := map[string]struct{}{}
	for _, u := range leaving {
		left[u.jobID] = struct{}{}
	}
	for _, j := range leavingHF {
		left[j.jobID] = struct{}{}
	}
	if first {
		s.sweepOrphanStaging(want)
		return
	}
	for id := range prev {
		if _, ok := want[id]; ok {
			continue
		}
		if _, isSession := left[id]; !isSession {
			s.removeStaging(id)
		}
	}
}

// endUploads ends the leaving sessions. A leaving session's staging goes once
// no PUT or finalize runs on it.
func (s *Server) endUploads(leaving []*uploadSession) {
	for _, u := range leaving {
		u.leave()
		u.abortInspection()
		if u.root == nil {
			// Refused before a root was chosen: no operation ever touches
			// its staging, so any leftover goes from every root now.
			s.removeStaging(u.jobID)
		}
		s.space.Release(u.jobID)
	}
}

// startUploads sets up and publishes the new upload sessions, starting the
// finalize of one restored as finalizing.
func (s *Server) startUploads(fresh []transfer.UploadSession) {
	for _, spec := range fresh {
		u := s.newUploadSession(spec)
		// Decided before publishing: afterwards state is read under u.mu.
		finalizeNow := u.state == uploadFinalizing
		s.mu.Lock()
		s.uploads[u.jobID] = u
		s.mu.Unlock()
		if finalizeNow && u.begin() {
			s.spawnFinalize(u)
		}
	}
}

// startImports sets up and publishes the new imports, starting a worker for
// each that needs one.
func (s *Server) startImports(fresh []importSpec) {
	for _, spec := range fresh {
		var j *importJob
		if spec.gh != nil {
			j = s.newGitHubImportJob(*spec.gh)
		} else {
			j = s.newHFImportJob(*spec.hf)
		}
		start := j.needsWorker() && s.spawnImport(j)
		s.mu.Lock()
		s.imports[j.jobID] = j
		s.mu.Unlock()
		if start {
			go s.runImport(j)
		}
	}
}

// spawnDeleteLocked runs one delete in the background under the install
// lock, so Apply never waits behind an install, a recovery or an undo. The
// outcome is recorded when the job is still in the document; until then the
// job reports queued. Called with s.mu held; after Close started nothing is
// spawned (the next start runs the delete).
func (s *Server) spawnDeleteLocked(d transfer.PackageDelete) {
	if s.closing.Load() {
		return
	}
	s.deleting[d.JobID] = struct{}{}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		var rep transfer.JobReport
		s.installLocked(func() { rep = s.runDelete(d) })
		s.mu.Lock()
		delete(s.deleting, d.JobID)
		if _, ok := s.deleteDoc[d.JobID]; ok {
			s.jobs[d.JobID] = rep
		}
		s.mu.Unlock()
		s.rescan()
	}()
}

// Report returns the current job outcomes and the finished list results
// (stable order). Sessions and imports report after s.mu is released, so a
// busy one never stalls the lookups the upload API makes under s.mu.
func (s *Server) Report() transfer.Report {
	s.mu.Lock()
	jobs := make([]transfer.JobReport, 0, len(s.jobs)+len(s.uploads)+len(s.imports))
	for _, j := range s.jobs {
		jobs = append(jobs, j)
	}
	for id := range s.deleting {
		if _, ok := s.deleteDoc[id]; ok {
			jobs = append(jobs, transfer.JobReport{JobID: id, Phase: transfer.PhaseQueued})
		}
	}
	jobs = append(jobs, s.extractReportsLocked()...)
	sessions := make([]*uploadSession, 0, len(s.uploads))
	for _, u := range s.uploads {
		sessions = append(sessions, u)
	}
	imports := make([]*importJob, 0, len(s.imports))
	for _, j := range s.imports {
		imports = append(imports, j)
	}
	lists := doneListResults(s.lists)
	ghLists := doneListResults(s.ghLists)
	s.mu.Unlock()
	now := s.opts.Now()
	for _, u := range sessions {
		jobs = append(jobs, u.report(now))
	}
	for _, j := range imports {
		jobs = append(jobs, j.report(now))
	}
	sort.Slice(jobs, func(i, k int) bool { return jobs[i].JobID < jobs[k].JobID })
	r := transfer.Report{Jobs: jobs}
	if len(lists) > 0 {
		r.HFLists = lists
	}
	if len(ghLists) > 0 {
		// Bounded per report by the transfer driver, which merges every
		// consumer's results (transfer.BoundGitHubListReport).
		r.GitHubLists = ghLists
	}
	return r
}

// runDelete removes one package; an unknown package id is done (idempotent).
// Runs under installLocked, so a delete never races an install.
func (s *Server) runDelete(d transfer.PackageDelete) transfer.JobReport {
	fail := func(msg string) transfer.JobReport {
		return transfer.JobReport{JobID: d.JobID, Phase: transfer.PhaseFailed, ErrorCode: errDeleteFailed, ErrorMessage: msg}
	}
	if _, err := catalogPath(d.PackageID); err != nil {
		return fail("invalid package id")
	}
	for name, root := range s.roots() {
		e, ok, err := readCatalogEntry(root, d.PackageID)
		if err != nil {
			return fail("manifest unreadable")
		}
		if !ok {
			continue
		}
		if err := deletePackage(root, s.blobsFor(root), name, e); err != nil {
			slog.Warn("storage: package delete failed", "package", d.PackageID, "error", logErr(err))
			return fail("delete failed")
		}
		s.sweepReleasedBlobs(root, e)
		return transfer.JobReport{JobID: d.JobID, Phase: transfer.PhaseDone}
	}
	return transfer.JobReport{JobID: d.JobID, Phase: transfer.PhaseDone}
}

// deletePackage removes exactly the manifest's files (unlinking them from
// their blobs; the caller sweeps the blobs left without a link) and the
// temporary links an interrupted adopt pass left next to them, then empty
// directories up to and including the package directory, then the manifest.
// A foreign file keeps its directory (and everything above it) in place.
func deletePackage(root *os.Root, blobs *blobStore, rootName string, e catalogEntry) error {
	pkgDir, rels, err := deletableFiles(rootName, e)
	if err != nil {
		return err
	}
	for _, rel := range rels {
		if err := blobs.Release(rel); err != nil {
			return err
		}
	}
	// A temporary link an interrupted adopt pass left would keep the
	// package directory.
	for _, tmp := range adoptLeftovers(rels) {
		if err := blobs.Release(tmp); err != nil {
			return err
		}
	}
	removePackageDirs(root, pkgDir, rels)
	if e.Kind == pkgfmt.KindImage {
		// .images/<name> and .images, once empty (a non-empty one stays).
		_ = root.Remove(path.Dir(pkgDir))
		_ = root.Remove(imagesDirName)
	}
	p, err := catalogPath(e.ID)
	if err != nil {
		return err
	}
	if err := root.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// deletableFiles checks that the manifest describes a package of this root
// with a safe layout (a binary package: exactly its one archive file; an
// image package: OCI layout files only) and returns its package directory
// and file paths; errUnsafePackage otherwise.
func deletableFiles(rootName string, e catalogEntry) (pkgDir string, rels []string, _ error) {
	if name, _, err := packageDir(e.Kind, e.Category, e.Name, e.Version, e.Variant); err != nil || name != rootName {
		return "", nil, errUnsafePackage
	}
	pkgDir, rels, ok := e.fileRels()
	if !ok {
		return "", nil, errUnsafePackage
	}
	switch e.Kind {
	case pkgfmt.KindBinary:
		// A binary package is exactly one archive file.
		if len(e.Files) != 1 || !validBinaryArchiveRel(e.Version, e.ArchiveFormat, e.Files[0].RelPath) {
			return "", nil, errUnsafePackage
		}
	case pkgfmt.KindImage:
		for _, f := range e.Files {
			if !validImageLayoutRel(f.RelPath) {
				return "", nil, errUnsafePackage
			}
		}
	}
	return pkgDir, rels, nil
}

// removePackageDirs removes the directories below pkgDir that held rels, and
// pkgDir itself, deepest first. A non-empty or already-missing directory is
// simply left alone, which stops the climb at the first non-empty one.
func removePackageDirs(root *os.Root, pkgDir string, rels []string) {
	dirs := map[string]struct{}{}
	for _, rel := range rels {
		for d := path.Dir(rel); len(d) > len(pkgDir) && d != "."; d = path.Dir(d) {
			dirs[d] = struct{}{}
		}
	}
	ordered := make([]string, 0, len(dirs)+1)
	for d := range dirs {
		ordered = append(ordered, d)
	}
	ordered = append(ordered, pkgDir)
	sort.Slice(ordered, func(i, k int) bool { return len(ordered[i]) > len(ordered[k]) })
	for _, d := range ordered {
		_ = root.Remove(d)
	}
}

// sweepOrphanStaging removes every direct child of .staging named like a job id
// whose job is not in want; one holding an install intent first has its
// partial install undone (discardStaging). Symlinks and non-directories are
// never followed.
func (s *Server) sweepOrphanStaging(want map[string]struct{}) {
	for _, root := range s.roots() {
		d, err := root.Open(stagingDirName)
		if err != nil {
			continue
		}
		names, _ := d.Readdirnames(-1)
		_ = d.Close()
		for _, n := range names {
			if _, keep := want[n]; keep {
				continue
			}
			s.discardStaging(root, n)
		}
	}
}

// removeStaging removes the staging directory of one job in every root
// (through discardStaging, so a partial install is undone first).
func (s *Server) removeStaging(jobID string) {
	for _, root := range s.roots() {
		s.discardStaging(root, jobID)
	}
}

func removeStagingDir(root *os.Root, jobID string) {
	if !validID(jobID) {
		return
	}
	p := stagingDirName + "/" + jobID
	fi, err := root.Lstat(p)
	if err != nil || !fi.IsDir() {
		return
	}
	if err := root.RemoveAll(p); err != nil {
		slog.Warn("storage: staging removal failed", "job", jobID, "error", logErr(err))
	}
}

// rescan rebuilds the on-disk inventory from the manifests.
func (s *Server) rescan() {
	s.scanMu.Lock()
	defer s.scanMu.Unlock()
	inv := []sample.StoragePackageInventory{}
	for name, root := range s.roots() {
		for _, e := range listCatalog(root) {
			if pn, _, err := packageDir(e.Kind, e.Category, e.Name, e.Version, e.Variant); err != nil || pn != name {
				continue
			}
			inv = append(inv, inventoryOf(root, e))
		}
	}
	sort.Slice(inv, func(i, k int) bool { return inv[i].PackageID < inv[k].PackageID })
	raw, _ := json.Marshal(inv)
	h := sha256.Sum256(raw)
	s.invMu.Lock()
	s.inv, s.invHash, s.invReady = inv, h, true
	s.invMu.Unlock()
}

func inventoryOf(root *os.Root, e catalogEntry) sample.StoragePackageInventory {
	out := sample.StoragePackageInventory{PackageID: e.ID, Files: []sample.StorageFileInventory{}}
	_, rels, ok := e.fileRels()
	for i, f := range e.Files {
		size := int64(-1)
		if ok {
			if fi, err := root.Lstat(rels[i]); err == nil && fi.Mode().IsRegular() {
				size = fi.Size()
			}
		}
		out.Files = append(out.Files, sample.StorageFileInventory{RelPath: f.RelPath, Size: size})
	}
	return out
}

// PendingInventory returns the inventory to attach to the next sample, or nil
// when it equals what was last delivered (the binaryInventory.pending
// contract). The func records the delivery once the sample was accepted.
func (s *Server) PendingInventory() (*[]sample.StoragePackageInventory, func()) {
	s.invMu.Lock()
	defer s.invMu.Unlock()
	if !s.invReady || (s.invSent && s.invSentH == s.invHash) {
		return nil, func() { /* nothing attached */ }
	}
	list := append([]sample.StoragePackageInventory{}, s.inv...)
	h := s.invHash
	return &list, func() {
		s.invMu.Lock()
		s.invSent, s.invSentH = true, h
		s.invMu.Unlock()
	}
}

// ResendInventory makes the next sample carry the inventory again.
func (s *Server) ResendInventory() {
	s.invMu.Lock()
	s.invSent = false
	s.invMu.Unlock()
}
