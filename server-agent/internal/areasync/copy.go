// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package areasync keeps a local working tree and an encrypted file area in
// step: the workload ServerAgent's sync engine for agent working copies. A
// Copy materializes the area (opened with its keys, internal/areacrypt) as
// plain files under <dir>/work, pushes local changes as compare-and-swap
// journal appends and applies remote ones, with the gateway client's
// conflict semantics: a change is never silently lost, the loser of a race
// becomes a conflict copy next to the winner.
//
// Every host file operation goes through an os.Root on the copy's directory
// or its work/ tree, so nothing an area holds (a symlink to /etc, a "..")
// can make the engine write, chmod or delete outside the working copy.
package areasync

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"op-ai-server-agent/internal/areaclient"
	"op-ai-server-agent/internal/areacrypt"
	"op-ai-server-agent/internal/fsx"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// Sync modes: live follows the journal and pushes on change; interval
// pushes and pulls every IntervalSeconds; start_end pulls once when the copy
// runs and pushes when it closes; auto picks live or interval by the
// round-trip time to the first direct target (see auto.go).
const (
	ModeLive     = "live"
	ModeInterval = "interval"
	ModeStartEnd = "start_end"
	ModeAuto     = "auto"
)

// Paths a copy reaches the area by (State.Path).
const (
	PathDirect = "direct"
	PathRelay  = "relay"
)

// Problem codes in State.Error.
const (
	// CodeGitConflictDropped is a conflict inside a .git directory: the local
	// side was dropped instead of leaving a conflict copy in the repository.
	CodeGitConflictDropped = "sync.git_conflict_dropped"
	// CodeRepoGCEnabled is a git repository below <root>/repos whose config does not
	// set gc.auto = 0: a background gc in one working copy rewrites objects other
	// copies are syncing. The workload container's entrypoint sets it; the engine only
	// reports. Any other problem replaces it.
	CodeRepoGCEnabled = "sync.repo_gc_enabled"
	// CodeEntrySkipped is a remote entry the copy could not materialize: an
	// unclean or host-unsafe path, a symlink or file on its way, a local I/O
	// failure.
	CodeEntrySkipped       = "sync.entry_skipped"
	CodeStorageUnavailable = "sync.storage_unavailable"
	CodeReadOnly           = "sync.read_only"
	CodeQuotaExceeded      = "sync.quota_exceeded"
	CodeTooLarge           = "sync.too_large"
	// CodeWatchLimited: a live copy on Linux has no complete file watch (the
	// kernel's inotify limits are used up): changes in the unwatched
	// directories wait for the 60 s rescan. Nothing is lost.
	CodeWatchLimited = "sync.watch_limited"
	// CodeSnapshotLimit: a snapshot mark was refused because nothing is left
	// to thin out: the area holds only named marks, the newest restore point
	// and the head mark (see areastore.ErrSnapshotLimit).
	CodeSnapshotLimit = "sync.snapshot_limit"
	// CodeMarksChanged: the area's marks changed under a request planned
	// against them.
	CodeMarksChanged = "sync.marks_changed"
	// CodeAreaGone: the area was purged on the storage server.
	CodeAreaGone = "sync.area_gone"
	// CodeStale is a push that kept losing races to other writers, or a
	// mark whose seq went below a checkpoint between the head read and the
	// put (410 area.journal_truncated); the next interval marks again.
	CodeStale = "sync.stale"
	// CodeLocalIO prefixes a local file-system failure (path-free).
	CodeLocalIO = "sync.local_io"
)

// Spec is what a working copy syncs and how.
type Spec struct {
	// AreaID is the area; it must be Keys.AreaID.
	AreaID string
	// Root is the visible root the area is mounted under ("/me", ...).
	Root     string
	ReadOnly bool
	Keys     *areacrypt.Keys
	// Targets reach the area's storage server directly, Relay through the
	// gateway. Each call tries the direct ones in order, then the relay
	// ones, moving on while a target is unavailable. At least one of the
	// two is needed.
	Targets, Relay  []areaclient.Target
	Mode            string
	IntervalSeconds int
	// Dial measures one TCP connect to addr (host:port) for the auto mode's
	// round-trip time; nil dials for real with a 2 s timeout. Tests inject
	// a fake.
	Dial func(ctx context.Context, addr string) (time.Duration, error)
	// Writer is recorded in every entry and named in conflict copies
	// ("agent <session id prefix>").
	Writer string
	// Epoch is the fencing epoch of an exclusive area's lease; nil for a
	// shared area (appends are unfenced).
	Epoch func() uint64
	// RelayClient is the HTTP client of the Relay targets (the agent's own
	// gateway transport, with its trust roots); nil builds one per target
	// with areaclient.NewHTTPClient.
	RelayClient *http.Client
	// Exclude lists area paths ("/a/b") the copy never syncs, in either
	// direction: the mount points of other areas nested in this one's tree.
	// They match exactly (no glob), with everything below them.
	Exclude []string
	// Owner, when set, is given every file, directory and link the copy
	// creates in the working tree (best effort: a failed chown is ignored).
	Owner *Owner
	// NoDefaultIgnores drops the default ignore list (node_modules/, dist/,
	// ...): a workload volume syncs every file its container writes, only
	// an .opignore in it keeps something local.
	NoDefaultIgnores bool
	// KeepModes keeps the mode of every file and directory (the permission
	// bits with setuid, setgid and sticky) in the area: a chmod is a change
	// that is pushed, and a pulled entry that carries a mode is materialized
	// with it (one without gets 0644, or 0755 with the exec bit, and a
	// directory 0755). Only a workload volume's copy sets it (ADR-191); it
	// has no effect on a read-only copy or on Windows. An index entry
	// written without a mode (by an agent that predates it, or for a pulled
	// entry without one) adopts a local mode that is the default at the next
	// scan, and pushes any other once, without reading the content.
	KeepModes bool
	// KeepOwners, with KeepModes, keeps the numeric owner (uid and gid) of
	// every file and directory the same way; the default an older entry is
	// adopted with is the fallback owner (SetFallbackOwner); until that is
	// set, such an entry's owner is neither adopted nor pushed. Set it only
	// where the agent may chown (root or CAP_CHOWN): a pulled owner is
	// applied best effort.
	KeepOwners bool
}

// keepModes reports whether the copy reads, pushes and materializes modes.
func (c *Copy) keepModes() bool { return c.spec.KeepModes && !c.spec.ReadOnly && execTracked }

// keepOwners reports whether the copy reads, pushes and materializes owners.
func (c *Copy) keepOwners() bool { return c.keepModes() && c.spec.KeepOwners && ownersTracked }

// Owner is the numeric owner of the working tree's entries.
type Owner struct{ UID, GID int }

// PushResult is what one Push did: entries appended, and the conflict
// copies it made.
type PushResult struct {
	Pushed, Conflicts int
	ConflictPaths     []string
}

// State is a copy's sync state for the gateway's view.
type State struct {
	Mode, Path         string
	RTTMillis          int
	PendingLocal       int
	LastPush, LastPull time.Time
	// Conflicts counts the conflict copies made since Open.
	Conflicts int
	// Paused is set while no target can be reached; work goes on locally.
	Paused bool
	// Error is the problem the last operation reported ("" when none).
	Error string
	// Skipped counts remote entries that were not materialized (see
	// CodeEntrySkipped).
	Skipped int
	// GitDropped counts the conflicts inside .git whose local side was
	// dropped since Open (CodeGitConflictDropped).
	GitDropped int
	// Unsyncable counts what the last scan had to leave out of sync: local
	// names the area cannot hold (a whole directory counts once) and
	// directories it could not read. Nothing below them is pushed or
	// deleted remotely.
	Unsyncable int
}

// Errors of Open and of a closed copy.
var (
	ErrSpec   = errors.New("areasync: invalid spec")
	ErrClosed = errors.New("areasync: working copy closed")
)

// Copy is one working copy. Its methods are safe for concurrent use; sync
// operations run one at a time.
type Copy struct {
	spec    Spec
	now     func() time.Time
	base    *os.Root // the copy's directory: index.json, tmp/
	work    *os.Root // work/, the working tree
	clients []*areaclient.Client
	ign     atomic.Pointer[ignorer]

	mu     sync.Mutex // one sync operation at a time; guards the fields below
	closed bool
	index  map[string]indexEntry
	tree   *areaclient.Tree // the remote namespace; nil until loaded
	// skippedPaths are remote paths that could not be materialized;
	// badEntries counts journal entries whose payload did not decode.
	skippedPaths map[string]bool
	badEntries   int
	opErr        string   // the problem the running operation reports
	opConflicts  []string // conflict copies the running operation made
	opGitDropped int      // conflicts in .git the running operation dropped
	gcEnabled    bool     // a repo below repos/ lacks gc.auto = 0 (the last push's scan)
	asides       []aside  // local files moved aside during the pass
	// rmdirLater are remotely deleted directories (deepest first) that were
	// not empty while their files were still being moved aside.
	rmdirLater []string
	unsyncable int // what the last scan left out (State.Unsyncable)
	// dirty are directories (os.Root names) whose entries the pass changed.
	dirty map[string]bool
	// unlocked are the read-only copy's directories a pass touched: true
	// once made writable; all are given mode 0555 again at its end.
	unlocked map[string]bool
	// fallback is the owner an entry without one has in the working tree
	// (SetFallbackOwner; nil: the agent's own). fallbackKnown is whether it
	// was set: until then a scan leaves the owner of such an entry alone.
	fallback      *Owner
	fallbackKnown bool
	// dirMetas are the directories a pass materialized whose remote node
	// carries a mode or owner, set at its end (setDirMetas).
	dirMetas map[string]areaclient.Node

	smu     sync.Mutex // guards state, stopping and runs
	state   State
	stop    chan struct{}
	stopped bool
	running bool
	runs    sync.WaitGroup
	// kick asks a live Run to push now (the copy caught up after a pause).
	kick chan struct{}
	// leaseLost: the exclusive area's lease was lost (LeaseLost, or an
	// append refused as fenced); the copy pushes no more.
	leaseLost atomic.Bool

	// self are the names the running remote apply touches (the watcher's
	// events for them do not arm a push).
	self selfApplied
	// watchCount reports the directories the live watcher could not watch;
	// watchAbsent is set when a live copy on Linux has no watcher at all.
	// watchLogged keeps the log to one line per copy.
	watchCount  atomic.Pointer[func() int]
	watchAbsent atomic.Bool
	watchLogged atomic.Bool

	// foldsCase: the working tree's file system folds case (probed at
	// Open; see casefold.go). folded is the pass's case-folded view of the
	// placed paths (folded spelling -> path), built on first use, nil
	// outside a remote apply.
	foldsCase bool
	folded    map[string]string
	twins     map[string]bool // the skipped paths that are case twins
}

// testForceFoldsCase, set by tests, makes every copy opened treat its
// working tree as case-folding.
var testForceFoldsCase bool

// Open opens (or creates) the working copy in dir: dir/work is the working
// tree, dir/index.json the synced base of every path, dir/tmp staging for
// index writes. It does not touch the network; Pull fills the tree.
func Open(dir string, s Spec, now func() time.Time) (*Copy, error) {
	if s.Keys == nil || s.AreaID == "" || s.AreaID != s.Keys.AreaID || len(s.Targets)+len(s.Relay) == 0 {
		return nil, ErrSpec
	}
	switch s.Mode {
	case ModeLive, ModeInterval, ModeStartEnd, ModeAuto:
	default:
		return nil, fmt.Errorf("%w: unknown mode %q", ErrSpec, s.Mode)
	}
	if now == nil {
		now = time.Now
	}
	clients, err := clientsOf(s)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	base, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	c := &Copy{
		spec: s, now: now, base: base, clients: clients,
		skippedPaths: map[string]bool{}, stop: make(chan struct{}),
		state: State{Mode: s.Mode, Path: PathDirect},
		kick:  make(chan struct{}, 1),
	}
	if len(s.Targets) == 0 {
		c.state.Path = PathRelay
	}
	if err := c.openTree(); err != nil {
		_ = base.Close()
		return nil, err
	}
	c.foldsCase = testForceFoldsCase || probeFoldsCase(c.work)
	c.dropIndexedTwins()
	c.ign.Store(newIgnorerWith(nil, s.Exclude, !s.NoDefaultIgnores))
	c.loadIgnorer()
	c.sweepLeftovers()
	c.syncDirs()
	c.state.Conflicts = len(c.opConflicts)
	c.opConflicts = nil
	return c, nil
}

// clientsOf is the area clients of s's targets, direct ones first, then the relay.
func clientsOf(s Spec) ([]*areaclient.Client, error) {
	clients := make([]*areaclient.Client, 0, len(s.Targets)+len(s.Relay))
	for _, t := range slices.Concat(s.Targets, relayTargets(s.Relay)) {
		hc := s.RelayClient
		if !t.Relay || hc == nil {
			var err error
			if hc, err = areaclient.NewHTTPClient(t); err != nil {
				return nil, err
			}
		}
		clients = append(clients, areaclient.New(t, s.Keys, hc))
	}
	return clients, nil
}

// openTree prepares work/ and tmp/ and loads the index.
func (c *Copy) openTree() error {
	if err := c.base.Mkdir(workDir, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	// Staging left by a crash is garbage: the old index is still whole.
	if err := c.base.RemoveAll(tmpDir); err != nil {
		return err
	}
	if err := c.base.Mkdir(tmpDir, 0o700); err != nil {
		return err
	}
	work, err := c.base.OpenRoot(workDir)
	if err != nil {
		return err
	}
	idx, err := loadIndex(c.base, c.spec.AreaID)
	if err != nil {
		_ = work.Close()
		return err
	}
	c.work, c.index = work, idx
	return nil
}

// State returns the copy's sync state.
func (c *Copy) State() State {
	c.smu.Lock()
	defer c.smu.Unlock()
	return c.state
}

// OwnedNames are the working-tree names (slash-separated, relative to the
// tree) whose area entry carries an owner, for a KeepOwners copy: the
// entries that keep their own owner rather than take a fallback such as
// the image's user. nil for any other copy.
func (c *Copy) OwnedNames() map[string]bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.keepOwners() || c.tree == nil {
		return nil
	}
	out := map[string]bool{}
	for p, n := range c.tree.Nodes {
		if n.Type == areaclient.TypeSymlink || n.UID == nil && n.GID == nil {
			continue
		}
		if rel, ok := hostRel(p); ok {
			out[filepath.ToSlash(rel)] = true
		}
	}
	return out
}

// PendingChanges counts the local changes of the working tree that are not
// in the area (a scan against the copy's index), as the next push would
// find them. An error means the tree could not be scanned; ErrClosed once
// the copy is closed.
func (c *Copy) PendingChanges() (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, ErrClosed
	}
	_, changed, err := c.scanChanges()
	return len(changed), err
}

// Close stops Run, makes the final push (a read-only copy pushes nothing)
// and closes the copy. The working tree stays on disk. A push that fails
// leaves the copy open (Run stays stopped): Close may be called again to
// retry it, and Abort gives up.
func (c *Copy) Close(ctx context.Context) error {
	c.stopRuns()
	_, err := c.Push(ctx)
	if errors.Is(err, ErrClosed) {
		return nil
	}
	if err != nil {
		return err
	}
	return c.closeLocked()
}

// Abort stops Run and closes the copy without a push: the changes not
// pushed yet stay in the working tree on disk only.
func (c *Copy) Abort() error {
	c.stopRuns()
	return c.closeLocked()
}

// stopRuns ends Run and waits for it.
func (c *Copy) stopRuns() {
	c.smu.Lock()
	if !c.stopped {
		c.stopped = true
		close(c.stop)
	}
	c.smu.Unlock()
	c.runs.Wait()
}

// closeLocked saves the index and closes the trees (once).
func (c *Copy) closeLocked() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	err := saveIndex(c.base, c.spec.AreaID, c.index)
	_ = c.work.Close()
	_ = c.base.Close()
	return err
}

// --- operations ---

// begin starts a sync operation; the caller holds c.mu.
func (c *Copy) begin() error {
	if c.closed {
		return ErrClosed
	}
	c.opErr, c.opConflicts, c.opGitDropped = "", nil, 0
	return nil
}

// report records a problem of the running operation; the first one wins.
func (c *Copy) report(code string) {
	if c.opErr == "" {
		c.opErr = code
	}
}

// finish ends a sync operation: the state takes its problem (or err's) and
// its conflict copies. The caller holds c.mu.
func (c *Copy) finish(err error, update func(*State)) {
	code := c.opErr
	if err != nil && !errors.Is(err, context.Canceled) {
		code = codeFor(err)
	}
	if errors.Is(err, areaclient.ErrFenced) {
		c.leaseLost.Store(true)
	}
	if c.leaseLost.Load() {
		code = CodeLeaseLost // sticky: no later pull clears it
	}
	c.smu.Lock()
	defer c.smu.Unlock()
	// A dropped .git conflict stays reported until another problem
	// replaces it; GitDropped keeps the count either way.
	if code == "" && c.gcEnabled && c.state.Error != CodeGitConflictDropped {
		code = CodeRepoGCEnabled
	}
	if limited := c.watchLimited(); code == "" && limited && c.state.Error != CodeGitConflictDropped {
		code = CodeWatchLimited
	}
	if code != "" || c.state.Error != CodeGitConflictDropped {
		c.state.Error = code
	}
	c.state.GitDropped += c.opGitDropped
	c.state.Conflicts += len(c.opConflicts)
	c.state.Skipped = c.badEntries + len(c.skippedPaths)
	if update != nil {
		update(&c.state)
	}
}

// watchLimited reports whether the live copy lacks a complete file watch,
// logging that once per copy.
func (c *Copy) watchLimited() bool {
	limited := c.watchAbsent.Load()
	if f := c.watchCount.Load(); f != nil && (*f)() > 0 {
		limited = true
	}
	if limited && c.watchLogged.CompareAndSwap(false, true) {
		slog.Warn("areasync: file watches are not available for the whole working copy; live sync falls back to the periodic rescan",
			"code", CodeWatchLimited)
	}
	return limited
}

// localError is a local file-system failure; its code names no path.
type localError struct{ err error }

func (e *localError) Error() string { return "areasync: local: " + e.err.Error() }
func (e *localError) Unwrap() error { return e.err }

func local(err error) error {
	if err == nil {
		return nil
	}
	return &localError{err}
}

// codeFor maps an operation's error to a State.Error code.
func codeFor(err error) string {
	var le *localError
	switch {
	case errors.As(err, &le):
		return CodeLocalIO + ": " + fsx.PathFree(le.err)
	case errors.Is(err, errStale), errors.Is(err, areaclient.ErrTruncated):
		// A journal read absorbs a truncation (it reloads from the
		// checkpoint); only a mark put reaches here with it.
		return CodeStale
	case errors.Is(err, ErrLeaseLost), errors.Is(err, areaclient.ErrFenced):
		return CodeLeaseLost
	case errors.Is(err, areaclient.ErrReadOnly):
		return CodeReadOnly
	case errors.Is(err, areaclient.ErrQuota):
		return CodeQuotaExceeded
	case errors.Is(err, areaclient.ErrTooLarge):
		return CodeTooLarge
	case errors.Is(err, areaclient.ErrSnapshotLimit):
		return CodeSnapshotLimit
	case errors.Is(err, areaclient.ErrMarksChanged):
		return CodeMarksChanged
	case errors.Is(err, areaclient.ErrGone):
		return CodeAreaGone
	}
	return CodeStorageUnavailable
}

// do runs fn against the targets in order (direct, then relay), moving on
// while one is unavailable. When every target is, the copy is paused; any
// answer unpauses it and names the path it came by.
func (c *Copy) do(ctx context.Context, fn func(*areaclient.Client) error) error {
	var err error
	answered := -1
	for i, cl := range c.clients {
		if err = fn(cl); !errors.Is(err, areaclient.ErrUnavailable) || ctx.Err() != nil {
			answered = i
			break
		}
	}
	if ctx.Err() == nil {
		c.smu.Lock()
		c.state.Paused = errors.Is(err, areaclient.ErrUnavailable)
		if answered >= 0 && !c.state.Paused {
			c.state.Path = PathDirect
			if answered >= len(c.spec.Targets) {
				c.state.Path = PathRelay
			}
		}
		c.smu.Unlock()
	}
	return err
}

// epoch is the fencing epoch of an append (0: unfenced).
func (c *Copy) epoch() uint64 {
	if c.spec.Epoch == nil {
		return 0
	}
	return c.spec.Epoch()
}

// loadIgnorer reads .opignore from the working tree's root, without
// following a link, blocking on a FIFO or reading past maxIgnoreFile. An
// absent file leaves the defaults; one that cannot be used (not a regular
// file, too large) keeps the rules in force, so a broken .opignore does not
// suddenly push what it used to keep local.
func (c *Copy) loadIgnorer() {
	data, ok, err := readSmallFile(c.work, ignoreFile, maxIgnoreFile)
	if err != nil {
		return
	}
	if !ok {
		data = nil
	}
	c.ign.Store(newIgnorerWith(data, c.spec.Exclude, !c.spec.NoDefaultIgnores))
}

// mkdir makes the directory rel (an os.Root name) of the working tree. A
// KeepModes copy gives it 0755 whatever the umask, as writeFile gives a file
// its mode: under umask 077 it would be 0700, a mode the next scan pushes
// into the area. The area's own mode, if it holds one, follows at the end
// of the pass (setDirMetas) or right away (restoreDir).
func (c *Copy) mkdir(rel string) error {
	if err := c.work.Mkdir(rel, 0o755); err != nil {
		return err
	}
	if c.keepModes() {
		_ = chmodDir(c.work, rel, 0o755)
	}
	return nil
}

// own gives the working-tree entry rel the copy's Owner (best effort).
func (c *Copy) own(rel string) {
	if o := c.spec.Owner; o != nil {
		_ = c.work.Lchown(rel, o.UID, o.GID)
	}
}

// skip records that the remote path p was not materialized.
func (c *Copy) skip(p string) {
	c.skippedPaths[p] = true
	c.report(CodeEntrySkipped)
}

// relayTargets marks ts as gateway relays.
func relayTargets(ts []areaclient.Target) []areaclient.Target {
	out := slices.Clone(ts)
	for i := range out {
		out[i].Relay = true
	}
	return out
}
