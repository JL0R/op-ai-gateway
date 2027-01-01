// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package install is the target side of a storage copy: the AI server's agent
// pulls a copy job's files from the storage agent into a staging directory
// inside its own install dir (<install dir>/.staging/<job>), resumably and
// verified against the gateway manifest's SHA-256, extracts a binary's
// archive there, and only then renames the assembled tree onto the final
// path computed from its own config and validated segments. An existing final
// path is never overwritten; a failed or cancelled job leaves nothing outside
// .staging. Every install is recorded two-phase in the agent's install ledger
// (Begin before the rename, Commit after it); the ledger's committed records
// are the installed-package inventory, and a delete entry of the document
// removes exactly the files (and then empty directories) a record lists. A
// workload server's agent takes image copies the same way into its image
// root, pulling only its own platform's blobs, records each as a ledger
// record of kind image (never listed as an installed package) and hands it
// to the image store (Options.OnInstalled). The Installer is a
// transfer.Consumer.
package install

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"op-ai-server-agent/internal/diskspace"
	"op-ai-server-agent/internal/ociimage"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// stagingDir is the per-install-dir directory every job stages below.
const stagingDir = ".staging"

// StagingDir is stagingDir for the install helper, whose WSL root has the
// same layout.
const StagingDir = stagingDir

const (
	defaultRetryBudget   = 5 * time.Minute
	defaultMaxConcurrent = 2
)

// Record describes one installation: what the ledger receives (Begin) before
// the package is renamed onto its final path.
type Record struct {
	JobID     string
	PackageID string
	Kind      string
	Category  string
	Name      string
	Version   string
	// Variant is the package variant ("" when it has none); it adds a path
	// segment below the version.
	Variant string `json:",omitempty"`
	// Digest is pkgfmt.PackageDigest over the gateway manifest's files (the
	// archive file for a binary).
	Digest string
	// Path is the absolute final directory.
	Path string
	// Files are the installed files: the archive's file entries for a
	// binary, the manifest files for a model.
	Files       []RecordFile
	InstalledAt time.Time
	// Target is where the package is installed: "" natively, "wsl:<distro>"
	// inside a WSL distro (Path is then a Linux path in that distro).
	Target string `json:",omitempty"`
	// Descriptor is the package's op-package.json, when it has one. Its entry
	// points, when set, are the only files of the package that may start.
	Descriptor *pkgfmt.Descriptor `json:",omitempty"`
	// Phase is set on pending records only: "" or PhaseScripting (the tree
	// is at its final path and the install script runs or ran there).
	Phase string `json:",omitempty"`
	// SnapshotDigest is SnapshotDigest over the installed tree's snapshot,
	// set on a scripted install (Ledger.SetSnapshot) before its Commit. The
	// snapshot itself is kept in a file beside the ledger; a committed record
	// with a digest is verified against it instead of against Files.
	SnapshotDigest string `json:",omitempty"`
	// Shared marks a shared package, installed once below the .shared
	// directory of its kind's install dir (native only) and kept while any
	// record depends on it. A shared record has no Dependencies.
	Shared bool `json:",omitempty"`
	// AsDependency marks a shared record installed only because a dependant
	// needed it (the copy entry's as_dependency): it is removed again once
	// its last dependant is deleted. An explicit copy of the same package
	// clears it.
	AsDependency bool `json:",omitempty"`
	// Dependencies are the shared packages this package depends on, by key
	// and digest (the copy entry's dependencies; native only).
	Dependencies []DependencyRef `json:",omitempty"`
}

// DependencyRef names a shared package by its key and package digest: a
// record satisfies it when it is a native shared record with exactly these
// coordinates and Digest (Record.satisfies).
type DependencyRef struct {
	Kind     string
	Category string `json:",omitempty"`
	Name     string
	Version  string `json:",omitempty"`
	Variant  string `json:",omitempty"`
	Digest   string
}

// satisfies reports whether r is a native shared record with exactly ref's
// coordinates and digest.
func (r Record) satisfies(ref DependencyRef) bool {
	return r.Shared && r.Target == "" && r.Kind == ref.Kind && r.Category == ref.Category && r.Name == ref.Name &&
		r.Version == ref.Version && r.Variant == ref.Variant && r.Digest == ref.Digest
}

// PhaseScripting is the pending phase of a scripted install: the tree was
// renamed onto its final path and the install script runs there. A crash in
// it cannot be completed; OpenLedger removes the tree.
const PhaseScripting = "scripting"

// RecordFile is one installed file of a Record.
type RecordFile struct {
	RelPath    string
	Size       int64
	SHA256     string
	Executable bool
	// Linked marks a file installed as a hard link to its store entry
	// (install_dedup_hardlinks, blobs.go): only such a file may have more
	// than one link, and only the entry and other recorded Linked paths of
	// the same bytes and mode (Ledger.checkLinks). Native records without a
	// snapshot only.
	Linked bool `json:",omitempty"`
}

// Options configures an Installer. Empty BinariesDir or ModelsDir disables
// that kind: jobs of it fail with copy.kind_not_configured.
//
// Both install dirs must be writable only by the agent's account (and
// administrators). The verification of an installed binary before every
// start (the ledger, with its hash cache) checks what is on disk at that
// moment; a local account that can write into the dir could swap a verified
// file before it is executed or loaded. New warns at startup when a dir is
// group- or world-writable on Unix; on Windows the agent reads no ACLs and
// the operator must set them.
type Options struct {
	BinariesDir   string
	ModelsDir     string
	MaxConcurrent int
	// TLSConfig returns the client config that verifies the storage listener
	// for the given certificate name. It is injected (a func) so this package
	// does not import the trust store.
	TLSConfig func(serverName string) *tls.Config
	// Free and VolumeOf feed the space reservation of the lifecycle. Without
	// both (and without Reservations) no space is reserved.
	Free     func(string) (uint64, error)
	VolumeOf func(string) string
	// Reservations, when set, is shared with other writers on this host (the
	// storage server) so neither overcommits a volume the other writes to;
	// Free and VolumeOf are then not used.
	Reservations *diskspace.Reservations
	// Ledger records every installation two-phase: Begin before
	// the rename onto the final path, Commit after it, Abort when the rename
	// is rolled back. A Begin or Commit error rolls the package back into
	// staging and fails the job install.record_failed. It is also what a
	// delete entry removes through (only the files a committed record lists)
	// and the source of the installed-package inventory. nil = installs still
	// work, unrecorded (logged once by New), nothing is deletable and no
	// inventory is reported. Assign only a proven-non-nil value (never a
	// typed-nil interface). *Ledger implements it.
	Ledger PackageLedger
	// BinariesInUse lists the binaries of every runtime instance that is not
	// stopped or failed (runtime.Manager.BinariesInUse). A delete refuses
	// while any file of the package is one of them. nil = nothing runs here.
	BinariesInUse func() []string
	// AllowInstalledBinaries is the operator's runtime_allow_installed_binaries
	// opt-in. The installer does not act on it; Caps reports it (effective
	// only with a binaries dir) for the telemetry sample.
	AllowInstalledBinaries bool
	// AllowScripts is the effective install_allow_scripts opt-in: a binary
	// package whose descriptor names an install script is installed only
	// while it is on (install.scripts_not_allowed otherwise, before anything
	// moves). The caller turns it off where scripts never run
	// (NativeScriptsSupported).
	AllowScripts bool
	// ScriptTimeout bounds one script's run (install_script_timeout);
	// <= 0 means DefaultScriptTimeout.
	ScriptTimeout time.Duration
	// Platform is this host's package platform (pkgfmt.HostPlatform; see
	// NativePlatform), "" when unknown. A scripted package must name exactly
	// it (install.platform_mismatch otherwise).
	Platform string
	// IsRoot reports whether the agent runs as uid 0; a script is then
	// refused (install.script_root_refused). nil = the real check.
	IsRoot func() bool
	// MirrorEnv returns the mirror environment (clientcfg.Env of the local
	// forwarder) for the next install script of one target: "native", or
	// "wsl:<distro>" for a WSL target (the target names of the install
	// block). For a distro whose helper does not accept mirror entries it
	// returns none. Only clientcfg.EnvNames entries are passed on
	// (ScriptEnv). It must not block. nil, or an empty list, means no
	// mirror: the scripts get the empty mirror hooks.
	MirrorEnv func(target string) []string
	// WSLTargets are the configured WSL install roots by distro
	// (install_wsl_roots; Windows only). Caps reports each as a copy target
	// with its last helper check (RefreshWSLTargets); a copy job whose
	// Target is "wsl:<distro>" installs there through the helper
	// (finalize_wsl.go), staging in the native install dir of its kind.
	// nil = none.
	WSLTargets map[string]*WSLTarget
	// WSLAllowScripts is install_allow_scripts for the WSL targets: their
	// scripts run as runtime_wsl_user inside the distro, never natively, so
	// AllowScripts (off on Windows) does not apply to them.
	WSLAllowScripts bool
	// DedupHardlinks is the effective install_dedup_hardlinks opt-in: on,
	// the installed files of a native package without an install script
	// become hard links into the content store of their install root
	// (<dir>/.blobs, blobs.go), so identical files of different packages
	// are stored once. WSL targets and scripted packages are never linked.
	DedupHardlinks bool
	// ImagesDir is the image root of a workload server (workload_image_dir):
	// an image copy (package kind image) pulls its platform's blobs into
	// <ImagesDir>/.staging/<job> and installs them at
	// <ImagesDir>/<name>/<version> as a ledger record of kind image, which
	// is then handed to OnInstalled. Empty: image copies fail
	// copy.kind_not_configured. Image records are no installed packages:
	// the inventory leaves them out and a document delete refuses them
	// (install.image_not_deletable); their lifetime belongs to the image
	// store (RemoveImage). Never linked (DedupHardlinks does not apply).
	ImagesDir string
	// ImageCheck admits an image copy before any byte moves (the agent's
	// allowlist, the host platform, a workload backend); nil admits. Its
	// error's code (ErrorCode) is the job's: image.not_allowed,
	// image.no_platform or copy.kind_not_configured.
	ImageCheck ImageCheck
	// OnInstalled hands an installed image record to the workload runtime's
	// image store (the Docker or VM import). It runs in the job's flow after
	// the commit, with phase importing; the job reports done only once it
	// returned nil. An error removes the image again (RemoveImage) and fails
	// the job with its code (image.import_failed without one). nil: image
	// copies fail copy.kind_not_configured (there is nothing to hand them
	// to).
	OnInstalled OnInstalledFunc
	// ImageHeld reports whether the image store still holds the image the
	// committed image record of jobID delivered. A new image copy whose
	// final path holds another job's record whose image is not held
	// replaces that record (replaceGoneImage); nil holds every image, so
	// such a copy fails install.target_exists.
	ImageHeld   func(jobID string) bool
	RetryBudget time.Duration
	Now         func() time.Time
}

// ImageCheck admits an image copy (Options.ImageCheck): nil admits, an error
// refuses it with the error's code.
type ImageCheck func(spec transfer.CopyJob) error

// OnInstalledFunc hands the committed image record rec of a copy delivering
// img to the image store (Options.OnInstalled). phase sets the job's
// reported phase (importing, preparing).
type OnInstalledFunc func(ctx context.Context, rec Record, img transfer.ImageCopy, phase func(string)) error

// PackageLedger is the install ledger as the installer uses it. Its lock is a
// leaf: the installer calls it under installMu (never under mu, so a ledger
// that writes its file does not hold up Report), and it calls nothing back.
type PackageLedger interface {
	// Begin persists r as pending before the rename onto the final path.
	Begin(r Record) error
	// SetLinked sets the Linked flag of jobID's pending record to exactly
	// the files in linked (by rel path): an adopted install clears the flag
	// of each file that stayed a plain file before its Commit.
	SetLinked(jobID string, linked []string) error
	// SetSnapshot records the snapshot of jobID's pending (scripting) record
	// before its Commit.
	SetSnapshot(jobID string, entries []SnapshotEntry) error
	// ReconciledAtOpen returns what opening the ledger did with each pending
	// record it found, by job id, and what SettleWSL recorded since.
	ReconciledAtOpen() map[string]ReconcileOutcome
	// PendingWSL returns the pending records of a WSL target
	// ("wsl:<distro>") with whether each overlaps another record there.
	PendingWSL(target string) []WSLPending
	// SettleWSL records the reconcile outcome of jobID's pending WSL record:
	// committed, or dropped unless keep.
	SettleWSL(jobID string, outcome ReconcileOutcome, keep bool) error
	// Nested reports whether path on target ("" native, "wsl:<distro>") lies
	// strictly inside, or strictly around, the directory of a committed or
	// pending record of another job on that target. Equal paths are not
	// nested (a conflict is Begin's to report).
	Nested(jobID, target, path string) bool
	// Commit turns jobID's pending record into a committed one.
	Commit(jobID string) error
	// Abort drops jobID's pending record (absent is not an error).
	Abort(jobID string) error
	// Committed returns jobID's committed record.
	Committed(jobID string) (Record, bool)
	// Remove drops jobID's records (absent is not an error) and its
	// deleting mark.
	Remove(jobID string) error
	// MarkDeleting makes jobID's committed record answer "not installed"
	// (no start, no probe) until ClearDeleting or Remove.
	MarkDeleting(jobID string)
	// ClearDeleting removes jobID's deleting mark.
	ClearDeleting(jobID string)
	// Records returns the committed records, native and WSL, sorted by
	// InstalledAt.
	Records() []Record
	// SetWSLStats stores the install helper's hash cache of jobID's
	// committed WSL record (a seal-snapshot's stats), so the first verify of
	// a start there is warm.
	SetWSLStats(jobID string, stats []StatKey)
	// Snapshot returns the snapshot of jobID's committed or pending record
	// (a delete of a snapshot record follows it).
	Snapshot(jobID string) ([]SnapshotEntry, bool)
	// Verifications returns the last verification result of each committed
	// snapshot record, by job id; VerificationGen changes with every stored
	// result.
	Verifications() map[string]PackageVerification
	VerificationGen() uint64
	// Subscribe returns a channel signalled when the committed set, a
	// deleting mark or a snapshot record's verification state changes.
	Subscribe() <-chan struct{}
	// DependenciesInstalled reports whether every ref is satisfied by a
	// committed record that is not marked deleting.
	DependenciesInstalled(refs []DependencyRef) bool
	// HasDependants reports whether another committed, pending or dormant
	// record lists a dependency jobID's committed record satisfies.
	HasDependants(jobID string) bool
	// ClearAsDependency clears the AsDependency mark of jobID's committed
	// record (absent, or not marked, is not an error).
	ClearAsDependency(jobID string) error
	// VerifyContent re-hashes every file of jobID's committed package
	// against its record (an on-demand verify; progress gets the size of
	// each entry checked).
	VerifyContent(ctx context.Context, jobID string, progress func(int64)) (ContentVerdict, error)
}

var _ PackageLedger = (*Ledger)(nil)

// Installer owns one os.Root per configured install dir.
type Installer struct {
	opts  Options
	roots map[string]*os.Root // package kind -> install dir
	// blobs is the content store of each install root (blobs.go), by
	// package kind; used for adopting only under Options.DedupHardlinks,
	// for sweeping after deletes always. Adopt, Unshare and Sweep run
	// under installMu (or in New, before any job), so an install root
	// shared by both kinds is never worked on twice at once.
	blobs map[string]*installBlobs

	// sleep waits for d or the context; tests replace it.
	sleep func(c ctxDone, d time.Duration) error
	// watchdog is the read no-progress limit of a response body.
	watchdog time.Duration

	// reservations pads and holds the bytes of admitted jobs (nil = no
	// reservation: neither Options.Reservations nor Free and VolumeOf set).
	reservations *diskspace.Reservations

	// goos is the host OS the install record's executable flags are derived
	// for (recordFiles); runtime.GOOS, tests replace it.
	goos string

	// afterRename is a test hook run right after the rename onto the final
	// path (natively and through the WSL helper; nil in production).
	afterRename func()
	// wslScriptGrace is how long after install_script_timeout a WSL job
	// gives up on a run-script the helper did not end
	// (defaultWSLScriptGrace; tests shorten it).
	wslScriptGrace time.Duration
	// onPhase is a test hook run with every phase a job's lifecycle sets
	// (nil in production).
	onPhase func(jobID, phase string)
	// beforePackageOpen is a test hook run by a delete between checking the
	// package path's components and opening the package root (nil in
	// production).
	beforePackageOpen func()

	// installMu serialises the final-path re-check and rename of every
	// worker, so two jobs for one final path can not both pass the check,
	// and every delete's mark, in-use query and removal against them.
	installMu sync.Mutex

	// applyMu serialises Apply and Close.
	applyMu sync.Mutex

	// wg counts workers and removal cleanups; Close waits for it.
	wg sync.WaitGroup

	// inv is the installed-package inventory delta (inventory.go); its own
	// lock is a leaf.
	inv installedInventory

	// wslRes reserves the space of WSL jobs per distro ("wsl:<key>"), with
	// the free space each job looked up itself through the helper's statfs
	// (ReserveFree; nil without WSL targets).
	wslRes *diskspace.Reservations
	// wslLocks holds one lock per Options.WSLTargets key (fixed after New):
	// it serialises the reconcile of that distro's pending records (and its
	// staging sweep) and every job's probe..Begin..rename..Commit there.
	// Taken without mu or installMu held; under it the ledger, wslMu and the
	// helper are called, and the staging sweep takes mu briefly.
	wslLocks map[string]*sync.Mutex
	// wslMu (a leaf) guards wslLive: the jobs whose pending WSL record this
	// installer holds (ReconcileWSLPending skips them).
	wslMu   sync.Mutex
	wslLive map[string]struct{}

	// Lock order: applyMu, then mu, then a copyJob's mu. installMu,
	// Reservations' lock, inv.mu and the ledger's lock are leaves: installMu
	// is never taken while holding mu, and under installMu only the ledger,
	// the os.Root and (by a delete) Options.BinariesInUse are called --
	// the runtime's event loop answering it takes only the ledger's lock.
	// A WSL target's lock (wslLocks) comes before mu: it is never taken
	// while holding mu.
	//
	// liveMu (a leaf) guards liveDeps: the dependencies of every admitted
	// dependant copy that has not finished, by job state (addLive,
	// dropLive). Its record does not exist yet, but it needs its shared
	// packages as much as an installed dependant (hasDependants). It also
	// guards freshDeps: the dependencies of the copies of the document being
	// applied that are not admitted yet. Apply sets them before it adopts
	// the document's deletes and clears them once those copies are admitted
	// (counted in liveDeps from then on) or refused, so a delete of the same
	// document never removes a shared package one of them needs. And it
	// guards docShared: the package references of the current document's
	// shared package copies (provides, readable under installMu), so a
	// delete never auto-removes a package the document asks to install.
	liveMu    sync.Mutex
	liveDeps  map[*jobState][]DependencyRef
	freshDeps []DependencyRef
	docShared map[DependencyRef]struct{}
	// provides (guarded by mu) holds the package references of the current
	// document's shared package copies: a dependency one of them installs
	// is worth waiting for (missingDependency).
	provides map[DependencyRef]struct{}

	// depsMu serialises refreshDeps (taken before mu, never under it or
	// under installMu); depsKick asks watchDeps for a refresh, stop ends it.
	depsMu   sync.Mutex
	depsKick chan struct{}
	stop     chan struct{}

	// verifySlots caps the verifies that read packages at once
	// (maxConcurrentVerifies); a verify holds a slot while it checks.
	verifySlots chan struct{}

	// mu guards everything below.
	mu       sync.Mutex
	jobs     map[string]*jobState     // copy jobs of the last document
	deletes  map[string]*deleteState  // delete jobs of the last document
	verifies map[string]*verifyState  // verify jobs of the last document
	removing map[string]chan struct{} // job id -> closed when its removal cleanup ended
	running  int                      // workers started and not yet ended
	applied  bool                     // the first document has been applied
	closed   bool                     // Close was called
	seq      uint64                   // makes reservation keys unique per admission
	// stopping holds the verifies that left the document (cancelled) and
	// whose worker has not stopped yet: a delete of their package still
	// waits for them (verifyStopsLocked).
	stopping map[*verifyState]struct{}
	// docCopies are the ids of every copy the last document names, set
	// before its new copies are admitted (replaceGoneImage).
	docCopies map[string]struct{}
}

// New opens the configured install dirs and creates their .staging dirs.
func New(opts Options) (*Installer, error) {
	opts = withDefaults(opts)
	in := &Installer{
		opts: opts, roots: map[string]*os.Root{}, blobs: map[string]*installBlobs{}, sleep: ctxSleep, watchdog: readWatchdog, goos: runtime.GOOS,
		jobs: map[string]*jobState{}, deletes: map[string]*deleteState{}, verifies: map[string]*verifyState{}, stopping: map[*verifyState]struct{}{}, removing: map[string]chan struct{}{},
		liveDeps: map[*jobState][]DependencyRef{}, depsKick: make(chan struct{}, 1), stop: make(chan struct{}),
		verifySlots: make(chan struct{}, maxConcurrentVerifies),
	}
	in.wslLocks, in.wslLive = map[string]*sync.Mutex{}, map[string]struct{}{}
	for d, t := range opts.WSLTargets {
		if t != nil {
			in.wslLocks[d] = &sync.Mutex{}
		}
	}
	if len(in.wslLocks) > 0 {
		in.wslRes = diskspace.NewReservations(noWSLFreeLookup, func(dir string) string { return dir })
		in.wslScriptGrace = defaultWSLScriptGrace
	}
	if opts.Ledger == nil {
		slog.Warn("install: no install ledger; installed packages are not recorded, listed or deletable")
	} else {
		in.inv.init(opts.Ledger)
	}
	if opts.Reservations != nil {
		in.reservations = opts.Reservations
	} else if opts.Free != nil && opts.VolumeOf != nil {
		in.reservations = diskspace.NewReservations(opts.Free, opts.VolumeOf)
	}
	if err := in.openRoots(); err != nil {
		in.Close()
		return nil, err
	}
	in.startBlobs()
	// The ledger checks its WSL records through the targets this installer
	// owns (a start's verify, the re-verification while a distro runs).
	if c, ok := opts.Ledger.(interface{ setWSLChecker(wslChecker) }); ok && len(in.wslLocks) > 0 {
		c.setWSLChecker(in)
	}
	if opts.Ledger != nil {
		in.wg.Add(1)
		go in.watchDeps(opts.Ledger.Subscribe())
	}
	return in, nil
}

// withDefaults fills the unset options with their defaults.
func withDefaults(opts Options) Options {
	if opts.RetryBudget <= 0 {
		opts.RetryBudget = defaultRetryBudget
	}
	if opts.MaxConcurrent <= 0 {
		opts.MaxConcurrent = defaultMaxConcurrent
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.ScriptTimeout <= 0 {
		opts.ScriptTimeout = DefaultScriptTimeout
	}
	if opts.IsRoot == nil {
		opts.IsRoot = defaultIsRoot
	}
	return opts
}

// openRoots opens each configured install dir (creating it and its
// .staging), with its content store, and the images root (without one:
// images are never linked), and warns about a dir other accounts may write
// to.
func (in *Installer) openRoots() error {
	for kind, dir := range map[string]string{pkgfmt.KindBinary: in.opts.BinariesDir, pkgfmt.KindModel: in.opts.ModelsDir, pkgfmt.KindImage: in.opts.ImagesDir} {
		if dir == "" {
			continue
		}
		r, err := openInstallRoot(dir)
		if err != nil {
			return fmt.Errorf("install: open %s dir: %w", kind, err)
		}
		in.roots[kind] = r
		if kind != pkgfmt.KindImage {
			in.blobs[kind] = newInstallBlobs(r)
		}
		if writableByOthers(dir) {
			// The setting, never the path: log lines may leave the host.
			warnf("install: the install directory is writable by other accounts; "+
				"a local writer could replace verified package files, so restrict it to the agent's account",
				"setting", installDirSetting[kind])
		}
	}
	return nil
}

// installDirSetting names each kind's install dir as the operator configures
// it.
var installDirSetting = map[string]string{
	pkgfmt.KindBinary: "install_binaries_dir",
	pkgfmt.KindModel:  "install_models_dir",
	pkgfmt.KindImage:  "workload_image_dir",
}

// warnf logs a startup warning (tests replace it).
var warnf = slog.Warn

func openInstallRoot(dir string) (*os.Root, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	if err := r.MkdirAll(stagingDir, 0o700); err != nil {
		_ = r.Close()
		return nil, err
	}
	// os.Root follows a symlink inside the root: a .staging planted as a link
	// to another directory of the install dir would stage (and sweep) there.
	fi, err := r.Lstat(stagingDir)
	if err != nil {
		_ = r.Close()
		return nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		_ = r.Close()
		return nil, fmt.Errorf("%s is not a real directory", stagingDir)
	}
	return r, nil
}

// Close stops every worker (their staging stays, so a new Installer on the
// same dirs resumes), waits for workers and removal cleanups, and releases
// the install dir roots. Apply after Close does nothing.
func (in *Installer) Close() {
	in.applyMu.Lock()
	defer in.applyMu.Unlock()
	in.mu.Lock()
	if in.closed {
		in.mu.Unlock()
		return
	}
	in.closed = true
	close(in.stop)
	for _, st := range in.jobs {
		if st.cancel != nil {
			st.cancel()
		}
	}
	for _, d := range in.deletes {
		d.cancel()
	}
	for _, v := range in.verifies {
		v.cancel()
	}
	in.mu.Unlock()
	in.wg.Wait()
	for _, r := range in.roots {
		_ = r.Close()
	}
}

// Progress is a snapshot of a job's pull.
type Progress struct {
	// Phase is a transfer.Phase* value: "queued" before the pull,
	// "transferring" while pulling, then the lifecycle's later phases.
	Phase      string
	BytesDone  int64
	BytesTotal int64
	// RateBps is the EWMA transfer rate in bytes per second.
	RateBps float64
	// File is the rel_path being pulled.
	File string
}

// copyJob is one copy of a document's CopyJob on this target.
type copyJob struct {
	in   *Installer
	spec transfer.CopyJob
	root *os.Root

	// afterFile, when set, is called by pull after each verified file with
	// the manifest bytes staged so far (the lifecycle lowers the job's space
	// reservation with it).
	afterFile func(staged int64)

	mu       sync.Mutex
	progress Progress
	lastTick time.Time
	tickDone int64
	// log is the script log of a scripted install, set when its script
	// starts (nil before and for every other job).
	log *TailBuffer
	// src is the source endpoint the next request dials. It starts as the
	// admitted spec's and is replaced (setSource) when a later document
	// derives another path for the job: the gateway computes the source
	// again on every document (TLS once the listener has its leaf, a new
	// mesh or LAN address, another port). spec.Source is never read after
	// admission.
	src transfer.SourceEndpoint

	// pullSet is an image copy's files to pull, by manifest index: the
	// layout files, the index and manifest blobs and, once the manifest was
	// read, its config and layers (pullImage). nil means every manifest
	// file (binaries and models, and an image copy before its pull).
	// Written by the worker only.
	pullSet []int
	// imageRec is this image copy's committed record found at admission (the
	// agent stopped between the commit and the end of the hand-over): the
	// worker skips the pull and hands it over again. nil otherwise.
	imageRec *Record
}

// newCopyJob validates spec and binds it to the install dir of its kind.
func (in *Installer) newCopyJob(spec transfer.CopyJob) (*copyJob, error) {
	if !pkgfmt.ValidSegment(spec.JobID) {
		return nil, &Error{Code: CodeInvalidJob, Err: errors.New("invalid job id")}
	}
	if k := spec.Package.Kind; k != pkgfmt.KindBinary && k != pkgfmt.KindModel && k != pkgfmt.KindImage {
		return nil, &Error{Code: CodeInvalidJob, Err: errors.New("unknown package kind")}
	}
	root := in.roots[spec.Package.Kind]
	// An image copy without an images root fails at admission, after the
	// image check (admitImage).
	if root == nil && spec.Package.Kind != pkgfmt.KindImage {
		return nil, &Error{Code: CodeKindNotConfigured, Err: fmt.Errorf("no install dir for kind %q", spec.Package.Kind)}
	}
	files := spec.Package.Files
	if len(files) == 0 {
		return nil, &Error{Code: CodeInvalidJob, Err: errors.New("empty manifest")}
	}
	if p := spec.Source.Port; p < 1 || p > 65535 {
		return nil, &Error{Code: CodeInvalidJob, Err: errors.New("invalid source port")}
	}
	total, err := validateManifestFiles(spec.Package.Kind, files)
	if err != nil {
		return nil, err
	}
	if spec.Package.Kind == pkgfmt.KindBinary {
		if len(files) != 1 || pkgfmt.ArchiveExt(spec.Package.ArchiveFormat) == "" {
			return nil, &Error{Code: CodeInvalidJob, Err: errors.New("binary package needs one archive file of a known format")}
		}
	}
	if spec.Package.Kind == pkgfmt.KindImage {
		if err := validateImageSpec(spec); err != nil {
			return nil, err
		}
	} else if spec.Image != nil {
		return nil, &Error{Code: CodeInvalidJob, Err: errors.New("image fields on a copy of another kind")}
	}
	j := &copyJob{in: in, spec: spec, root: root, src: spec.Source, progress: Progress{Phase: "queued", BytesTotal: total}}
	j.progress.BytesTotal = j.plannedBytes()
	return j, nil
}

// validateImageSpec checks an image copy beyond the manifest: its image
// fields (one accepted platform, the same as the package's; a valid image
// name, version segment and digests; a size within the image limit), no
// category, variant, shared or
// dependency fields, a native target, and a manifest of layout files only
// (oci-layout, index.json, blobs/sha256/<hex> whose SHA-256 is its name) that
// holds the layout files and the blobs of the index, the manifest and the
// config.
func validateImageSpec(spec transfer.CopyJob) error {
	if err := validateImageCopyFields(spec); err != nil {
		return err
	}
	p, img := spec.Package, spec.Image
	bad := invalidImageJob
	rels := make(map[string]bool, len(p.Files))
	for _, f := range p.Files {
		if !imageLayoutRel(f.RelPath) {
			return bad("image file outside the OCI layout")
		}
		if h, ok := strings.CutPrefix(f.RelPath, imageBlobDir); ok && f.SHA256 != h {
			return bad("image blob whose checksum is not its name")
		}
		rels[f.RelPath] = true
	}
	for _, rel := range []string{imageLayoutFile, imageIndexFile, blobRel(img.IndexDigest), blobRel(img.ManifestDigest), blobRel(img.ConfigDigest)} {
		if rel == "" || !rels[rel] {
			return bad("image copy without its layout, index, manifest or config")
		}
	}
	return nil
}

// invalidImageJob is the invalid_job error of an image copy with msg.
func invalidImageJob(msg string) error { return &Error{Code: CodeInvalidJob, Err: errors.New(msg)} }

// validateImageCopyFields checks the image fields of an image copy and the
// package fields it may not have (validateImageSpec), not its files.
func validateImageCopyFields(spec transfer.CopyJob) error {
	p, img := spec.Package, spec.Image
	bad := invalidImageJob
	switch {
	case img == nil:
		return bad("image copy without its image fields")
	case p.Platform != img.Platform || (img.Platform != "linux/amd64" && img.Platform != "linux/arm64"):
		return bad("image copy without an accepted platform")
	case !validImageName(p.Name, img.IndexDigest) || !pkgfmt.ValidSegment(p.Version):
		return bad("invalid image name, version or index digest")
	case p.Category != "" || p.Variant != "" || p.Shared || spec.AsDependency || len(spec.Dependencies) > 0:
		return bad("image copy with category, variant or shared package fields")
	case spec.Target != "" && spec.Target != TargetNative:
		return bad("image copy into a WSL target")
	case img.IndexDigest == img.ManifestDigest || img.IndexDigest == img.ConfigDigest || img.ManifestDigest == img.ConfigDigest:
		return bad("image copy whose index, manifest and config are not distinct")
	case img.Bytes < 0 || img.Bytes > ociimage.DefaultLimits.MaxTotalBytes:
		// Bounded by the image limit, so the reservation (twice the bytes
		// on top of the pulled ones) never overflows.
		return bad("image size out of range")
	}
	return nil
}

// The files of an OCI image layout as a storage server keeps it.
const (
	imageLayoutFile = "oci-layout"
	imageIndexFile  = "index.json"
	imageBlobDir    = "blobs/sha256/"
)

// validImageName reports whether name is an image name and indexDigest a
// sha256 digest, as an op-images.invalid reference accepts them.
func validImageName(name, indexDigest string) bool {
	_, _, ok := ociimage.ParseImageRef(ociimage.ImageRef(name, indexDigest))
	return ok
}

// imageLayoutRel reports whether rel is a file of an OCI image layout:
// oci-layout, index.json or blobs/sha256/<64 lowercase hex>.
func imageLayoutRel(rel string) bool {
	if rel == imageLayoutFile || rel == imageIndexFile {
		return true
	}
	h, ok := strings.CutPrefix(rel, imageBlobDir)
	return ok && pkgfmt.ValidSHA256(h)
}

// blobRel is the layout rel_path of the blob with a sha256 digest
// ("sha256:<hex>"), "" for anything else.
func blobRel(digest string) string {
	h, ok := strings.CutPrefix(digest, "sha256:")
	if !ok || !pkgfmt.ValidSHA256(h) {
		return ""
	}
	return imageBlobDir + h
}

// plannedBytes is the manifest bytes the job pulls: every file's, or for an
// image copy the layout files, the index blob and its platform's bytes
// (ImageCopy.Bytes: manifest, config and layers), until its pull knows the
// exact set (pullImage).
func (j *copyJob) plannedBytes() int64 {
	var n int64
	img := j.spec.Image
	for _, f := range j.spec.Package.Files {
		if img == nil || f.RelPath == imageLayoutFile || f.RelPath == imageIndexFile || f.RelPath == blobRel(img.IndexDigest) {
			n += f.Size
		}
	}
	if img != nil {
		n += img.Bytes
	}
	return n
}

// validateManifestFiles checks every manifest file (size, lowercase hex
// SHA-256, a unique rel_path compared case-insensitively, and for a model a
// valid rel_path), then that no rel_path is an ancestor of another. It
// returns the manifest's total size.
func validateManifestFiles(kind string, files []transfer.FileSpec) (int64, error) {
	var total int64
	seen := map[string]bool{}
	for _, f := range files {
		if f.Size < 0 || !pkgfmt.ValidSHA256(f.SHA256) {
			return 0, &Error{Code: CodeInvalidJob, Err: errors.New("manifest file without size or a lowercase hex sha256")}
		}
		key := strings.ToLower(f.RelPath)
		if seen[key] {
			return 0, &Error{Code: CodeInvalidJob, Err: fmt.Errorf("duplicate rel_path %q", f.RelPath)}
		}
		seen[key] = true
		if kind == pkgfmt.KindModel && !pkgfmt.ValidRelPath(f.RelPath) {
			return 0, &Error{Code: CodeInvalidJob, Err: fmt.Errorf("invalid rel_path %q", f.RelPath)}
		}
		total += f.Size
	}
	if err := checkNoAncestorPaths(seen); err != nil {
		return 0, err
	}
	return total, nil
}

// checkNoAncestorPaths refuses a manifest where one file's rel_path (keys of
// seen, lowercased) is an ancestor of another's ("a" and "a/b"): it can
// never be laid out, so it is refused before anything is pulled.
func checkNoAncestorPaths(seen map[string]bool) error {
	for key := range seen {
		for d := path.Dir(key); d != "." && d != "/"; d = path.Dir(d) {
			if seen[d] {
				return &Error{Code: CodeInvalidJob, Err: errors.New("a rel_path is the parent directory of another")}
			}
		}
	}
	return nil
}

// source returns the endpoint the next request dials.
func (j *copyJob) source() transfer.SourceEndpoint {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.src
}

// setSource replaces the endpoint the next request dials. A running pull
// picks it up at its next attempt, after the same checks the admitted
// endpoint passed (endpointFor).
func (j *copyJob) setSource(src transfer.SourceEndpoint) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.src = src
}

// Runnable reports whether the job can be pulled. A copy whose secret is empty
// (the sealed cache could not be opened after a restart) never dials: it stays
// queued until a document carrying the secret replaces it. pull returns
// CodeSecretMissing for such a job.
//
// An image copy that resumes its hand-over (imageRec) dials nothing and is
// always runnable.
func (j *copyJob) Runnable() bool { return j.imageRec != nil || j.spec.Secret != "" }

// Report returns the current progress snapshot.
func (j *copyJob) Report() Progress {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.progress
}

// stagedRel is the staged data path of manifest file i inside the root.
func (j *copyJob) stagedRel(i int) string {
	if j.spec.Package.Kind == pkgfmt.KindBinary {
		return path.Join(stagingDir, j.spec.JobID, "archive"+pkgfmt.ArchiveExt(j.spec.Package.ArchiveFormat))
	}
	// Models are staged by manifest index, never by rel_path, so a rel_path
	// can not collide with another file's checkpoint (<name>.state).
	return path.Join(stagingDir, j.spec.JobID, "files", strconv.Itoa(i))
}

// StagedFile maps a staged data file to the manifest rel_path it becomes.
type StagedFile struct {
	// Staged is the path inside the install dir root.
	Staged  string
	RelPath string
}

// stagedFiles lists every manifest file's staged path (index order) for the
// finalize step, which builds the rel_path tree from it. An image copy's
// pull narrows it to the files it pulled (pullSet).
func (j *copyJob) stagedFiles() []StagedFile {
	idx := j.stagedIndexes()
	out := make([]StagedFile, len(idx))
	for k, i := range idx {
		out[k] = StagedFile{Staged: j.stagedRel(i), RelPath: j.spec.Package.Files[i].RelPath}
	}
	return out
}

// stagedIndexes are the manifest indexes of the files the job stages: all of
// them, or an image copy's pullSet once its pull narrowed it.
func (j *copyJob) stagedIndexes() []int {
	if j.pullSet != nil {
		return j.pullSet
	}
	out := make([]int, len(j.spec.Package.Files))
	for i := range out {
		out[i] = i
	}
	return out
}
