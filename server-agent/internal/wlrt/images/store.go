package images

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"op-ai-server-agent/internal/ociimage"
	"op-ai-server-agent/internal/sample"
	"op-ai-server-agent/internal/transfer"
	"op-ai-server-agent/internal/wlrt/docker"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// States of an image reference (sample.WorkloadImageEntry.State).
const (
	StatePresent   = "present"
	StateImporting = "importing"
	StatePreparing = "preparing"
	StateMissing   = "missing"
	StateFailed    = "failed"
)

// Error codes of an import (Error.ErrorCode). A layout that fails its
// re-verification keeps ociimage's own image.* code.
const (
	CodeImportMismatch = "image.import_mismatch"
	CodeImportTimeout  = "image.import_timeout"
	CodeImportFailed   = "image.import_failed"
	// CodeStoreUnsupported is reserved for a Docker image store the agent
	// cannot import into with an identity check. The Task 10 spike found
	// both stores keep a checkable identity, so no daemon produces it today.
	CodeStoreUnsupported = "image.docker_store_unsupported"
	CodePrepareFailed    = "image.prepare_failed"
	CodePrepareTimeout   = "image.prepare_timeout"
)

// Defaults of Options.
const (
	DefaultLoadTimeout    = 15 * time.Minute
	DefaultPrepareTimeout = 6 * time.Minute
)

const (
	// reverifyTimeout bounds the re-verification New runs.
	reverifyTimeout = 30 * time.Second
	// cleanupTimeout bounds the removal of an image a failed import loaded.
	cleanupTimeout = 30 * time.Second
)

// Error is an import failure with a stable code and never a request value,
// a path or daemon text.
type Error struct{ Code string }

func (e *Error) Error() string { return e.Code }

// ErrorCode is the code the installer fails the copy job with.
func (e *Error) ErrorCode() string { return e.Code }

// Docker is the part of the Docker client the store uses (*docker.Client).
type Docker interface {
	Info(ctx context.Context) (docker.DaemonInfo, error)
	LoadImage(ctx context.Context, tar io.Reader) error
	// InspectImage answers an absent image with docker.ReasonNotFound.
	InspectImage(ctx context.Context, ref string) (docker.ImageInfo, error)
	// RemoveImage answers an absent image with docker.ReasonNotFound; an
	// image a container uses is refused.
	RemoveImage(ctx context.Context, ref string) error
}

// VM is the part of the VM backend the store uses.
type VM interface {
	// Prepare resolves image and prepares its rootfs ahead of the first
	// start.
	Prepare(ctx context.Context, image, auth string) error
	// RemoveImage removes a prepared image; one it does not hold is removed
	// (nil). An image a created instance uses is refused (image_in_use).
	RemoveImage(ctx context.Context, ref string) error
}

// Options configure a Store.
type Options struct {
	// Docker and VM are the workload backends; nil means that backend is
	// absent.
	Docker Docker
	VM     VM
	// Dir is the images root (install.Options.ImagesDir); every request's
	// Path must lie below it.
	Dir string
	// IndexPath is the persisted index (server-agent-images.json), written
	// 0600 through a temp file and a rename.
	IndexPath string
	// Remove removes an image's install record and staged layout
	// (install.Installer.RemoveImage, bound after install.New). Collect
	// calls it synchronously, and RemoveImage takes the installer's
	// installMu and asks BinariesInUse: Collect's caller must never be a
	// goroutine BinariesInUse waits on. Import never calls it. nil skips
	// the step.
	Remove func(jobID string) error
	// LoadTimeout bounds a Docker load with its identity check;
	// PrepareTimeout bounds a VM preparation. Zero: 15 and 6 minutes.
	LoadTimeout, PrepareTimeout time.Duration
	Now                         func() time.Time
}

// Request is one image to import: the installed record of copy job JobID,
// image Name and Version, staged as a canonical layout at Path.
type Request struct {
	JobID, Name, Version, Path string
	Image                      transfer.ImageCopy
}

// Entry is one image the store imported, by reference
// (op-images.invalid/<name>@<index digest>).
type Entry struct {
	Ref            string       `json:"ref"`
	Name           string       `json:"name"`
	Version        string       `json:"version"`
	JobID          string       `json:"job_id"`
	Platform       string       `json:"platform"`
	ManifestDigest string       `json:"manifest_digest"`
	ConfigDigest   string       `json:"config_digest"`
	Docker         *DockerEntry `json:"docker,omitempty"`
	VMPrepared     bool         `json:"vm_prepared,omitempty"`
	ImportedAt     time.Time    `json:"imported_at"`
	// State and Code live in memory only; a persisted entry loads as
	// present and is re-verified.
	State string `json:"-"`
	Code  string `json:"-"`
}

// DockerEntry is an entry's Docker image: the image store it was loaded
// into ("classic" or "containerd") and its image ID (the config digest in
// the classic store, the platform manifest digest in the containerd store).
type DockerEntry struct {
	Store   string `json:"store"`
	ImageID string `json:"image_id"`
}

// Store is the workload runtime's image store.
type Store struct {
	opts Options

	mu sync.Mutex
	// entries are the finished imports, all of them persisted.
	entries map[string]*Entry
	// inflight are the imports in flight (importing, preparing), in memory.
	inflight map[string]*Entry
	// failed is the code of each reference's last failed import.
	failed map[string]string
	// busy marks the references an Import or a Collect works on; the
	// channel closes when it is done.
	busy map[string]chan struct{}
	// kind is the image store the last Info reported.
	kind string
}

// New opens the store: it reads the index (an unreadable one is an empty
// one, logged) and re-verifies the Docker entries, bounded by
// reverifyTimeout.
func New(o Options) (*Store, error) {
	if o.Dir == "" || o.IndexPath == "" {
		return nil, errors.New("images: the images root and the index path are required")
	}
	if o.LoadTimeout <= 0 {
		o.LoadTimeout = DefaultLoadTimeout
	}
	if o.PrepareTimeout <= 0 {
		o.PrepareTimeout = DefaultPrepareTimeout
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	s := &Store{
		opts: o, entries: loadIndex(o.IndexPath),
		inflight: map[string]*Entry{}, failed: map[string]string{}, busy: map[string]chan struct{}{},
	}
	ctx, cancel := context.WithTimeout(context.Background(), reverifyTimeout)
	defer cancel()
	s.Reverify(ctx)
	return s, nil
}

// Import imports the layout of r into each present backend: Docker loads it
// with an identity check (importDocker), the VM prepares its rootfs ahead
// (phase preparing, bounded by PrepareTimeout). The layout is re-verified
// first (OpenPlatform) and must be the image r names.
//
// Import is idempotent: a backend that already holds the image (an entry
// whose Docker image still inspects, a prepared VM image) is not asked
// again, so the installer may hand the same record over after every
// restart. A failure removes what this call loaded and carries its code
// (ErrorCode); the job's cancel passes through as the ctx error. It never
// calls Options.Remove.
func (s *Store) Import(ctx context.Context, r Request, phase func(string)) error {
	if phase == nil {
		phase = func(string) {}
	}
	ref := ociimage.ImageRef(r.Name, r.Image.IndexDigest)
	if _, _, ok := ociimage.ParseImageRef(ref); !ok || r.JobID == "" || !dockerTagRE.MatchString(r.Version) {
		s.logState(r, StateFailed, CodeImportFailed)
		return &Error{Code: CodeImportFailed}
	}
	if s.opts.Docker == nil && s.opts.VM == nil {
		// The installer's image check refuses such copies first.
		s.logState(r, StateFailed, CodeImportFailed)
		return &Error{Code: CodeImportFailed}
	}
	if err := s.claim(ctx, ref); err != nil {
		return err
	}
	defer s.release(ref)

	s.mu.Lock()
	delete(s.failed, ref)
	prev := cloneEntry(s.entries[ref])
	s.mu.Unlock()
	if prev != nil && prev.ManifestDigest != r.Image.ManifestDigest {
		prev = nil // another platform's image under the same reference
	}
	needDocker := s.opts.Docker != nil && !s.dockerHolds(ctx, prev)
	needVM := s.opts.VM != nil && (prev == nil || !prev.VMPrepared)
	if !needDocker && !needVM && prev != nil {
		s.adopt(ref, r.JobID)
		return nil
	}

	e := &Entry{
		Ref: ref, Name: r.Name, Version: r.Version, JobID: r.JobID, Platform: r.Image.Platform,
		ManifestDigest: r.Image.ManifestDigest, ConfigDigest: r.Image.ConfigDigest,
	}
	if prev != nil {
		if !needDocker {
			e.Docker = prev.Docker
		}
		e.VMPrepared = prev.VMPrepared
	}
	s.setInflight(e, StateImporting)
	phase(StateImporting)

	root, rel, pi, err := s.open(ctx, r)
	if err != nil {
		return s.fail(ctx, e, "", err)
	}
	defer root.Close()

	loaded := ""
	if needDocker {
		out, err := s.importDocker(ctx, root, rel, r, pi)
		if err != nil {
			return s.fail(ctx, e, out.loaded, err)
		}
		loaded = out.imageID
		e.Docker = &DockerEntry{Store: out.store, ImageID: out.imageID}
	}
	if needVM {
		s.setInflight(e, StatePreparing)
		phase(StatePreparing)
		if err := s.prepare(ctx, ref); err != nil {
			return s.fail(ctx, e, loaded, err)
		}
		e.VMPrepared = true
	}
	return s.finish(ctx, e, loaded)
}

// dockerHolds reports whether prev's Docker image is still in the daemon
// under its ID.
func (s *Store) dockerHolds(ctx context.Context, prev *Entry) bool {
	if prev == nil || prev.Docker == nil {
		return false
	}
	got, err := s.opts.Docker.InspectImage(ctx, prev.Docker.ImageID)
	return err == nil && got.ID == prev.Docker.ImageID
}

// adopt finishes an Import that found everything in place: the entry now
// belongs to jobID, the job whose record the layout is.
func (s *Store) adopt(ref, jobID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[ref]
	if e == nil {
		return
	}
	e.State, e.Code = StatePresent, ""
	if e.JobID != jobID {
		e.JobID = jobID
		s.persistLocked()
	}
}

// open re-verifies the layout at r.Path below the images root and checks
// that it is the image r names: its index digest, and the platform's
// manifest and config digests.
func (s *Store) open(ctx context.Context, r Request) (*os.Root, string, ociimage.PlatformImage, error) {
	rel, err := filepath.Rel(s.opts.Dir, r.Path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		slog.Warn("images: the staged layout lies outside the images root", "job", r.JobID)
		return nil, "", ociimage.PlatformImage{}, &Error{Code: CodeImportFailed}
	}
	root, err := os.OpenRoot(s.opts.Dir)
	if err != nil {
		slog.Warn("images: the images root cannot be opened", "job", r.JobID)
		return nil, "", ociimage.PlatformImage{}, &Error{Code: CodeImportFailed}
	}
	pi, err := ociimage.OpenPlatform(ctx, root, rel, r.Image.Platform, ociimage.DefaultLimits)
	if err == nil && (pi.Manifest.Digest != r.Image.ManifestDigest || pi.Config.Digest != r.Image.ConfigDigest || indexDigest(root, rel) != r.Image.IndexDigest) {
		err = &Error{Code: CodeImportMismatch}
	}
	if err != nil {
		_ = root.Close()
		var ie *ociimage.ImageError
		switch {
		case ctx.Err() != nil:
			return nil, "", ociimage.PlatformImage{}, ctx.Err()
		case errors.As(err, &ie):
			return nil, "", ociimage.PlatformImage{}, &Error{Code: ie.Code}
		case errors.As(err, new(*Error)):
			return nil, "", ociimage.PlatformImage{}, err
		}
		return nil, "", ociimage.PlatformImage{}, &Error{Code: CodeImportFailed}
	}
	return root, rel, pi, nil
}

// indexDigest is the digest of the image index dir/index.json points at
// ("" when unreadable; OpenPlatform verified the blob itself).
func indexDigest(root *os.Root, dir string) string {
	b, err := root.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil {
		return ""
	}
	var top struct {
		Manifests []struct {
			Digest string `json:"digest"`
		} `json:"manifests"`
	}
	if json.Unmarshal(b, &top) != nil || len(top.Manifests) != 1 {
		return ""
	}
	return top.Manifests[0].Digest
}

// prepare runs VM.Prepare for ref, bounded by PrepareTimeout. The backend's
// error text is never returned.
func (s *Store) prepare(ctx context.Context, ref string) error {
	pctx, cancel := context.WithTimeout(ctx, s.opts.PrepareTimeout)
	defer cancel()
	err := s.opts.VM.Prepare(pctx, ref, "")
	switch {
	case err == nil:
		return nil
	case ctx.Err() != nil:
		return ctx.Err()
	case pctx.Err() != nil:
		return &Error{Code: CodePrepareTimeout}
	}
	return &Error{Code: CodePrepareFailed}
}

// finish records the finished import e and persists the index. A failed
// write fails the import: after a restart nothing would know the image.
func (s *Store) finish(ctx context.Context, e *Entry, loaded string) error {
	e.ImportedAt = s.opts.Now()
	s.mu.Lock()
	prev := s.entries[e.Ref]
	fin := cloneEntry(e)
	fin.State, fin.Code = StatePresent, ""
	s.entries[e.Ref] = fin
	if err := writeIndex(s.opts.IndexPath, s.entries); err != nil {
		if prev != nil {
			s.entries[e.Ref] = prev
		} else {
			delete(s.entries, e.Ref)
		}
		s.mu.Unlock()
		slog.Warn("images: the image index could not be written", "job", e.JobID)
		return s.fail(ctx, e, loaded, &Error{Code: CodeImportFailed})
	}
	delete(s.inflight, e.Ref)
	s.mu.Unlock()
	s.logEntry(fin, StatePresent, "")
	return nil
}

// fail ends the import e with err. It removes the Docker image this call
// loaded (loaded: a verified image, or whatever a failed identity check
// found). When that removal fails, a verified image stays in the index as
// failed, so that Collect removes it later (or the next Import adopts it);
// an image that failed its identity check is only logged. A reference's
// earlier entry is kept as it was otherwise.
func (s *Store) fail(ctx context.Context, e *Entry, loaded string, err error) error {
	code := CodeImportFailed
	var se *Error
	if errors.As(err, &se) {
		code = se.Code
	}
	if loaded != "" {
		if rmErr := s.removeDocker(ctx, loaded); rmErr != nil {
			slog.Warn("images: an image a failed import loaded could not be removed", "image", e.Name, "version", e.Version, "job", e.JobID, "reason", docker.ReasonOf(rmErr))
			if e.Docker != nil && e.Docker.ImageID == loaded {
				kept := cloneEntry(e)
				kept.ImportedAt, kept.State, kept.Code = s.opts.Now(), StateFailed, code
				s.mu.Lock()
				s.entries[e.Ref] = kept
				s.persistLocked()
				s.mu.Unlock()
			}
		}
	}
	s.mu.Lock()
	delete(s.inflight, e.Ref)
	if ctx.Err() == nil {
		s.failed[e.Ref] = code
	}
	s.mu.Unlock()
	if ctx.Err() != nil {
		s.logEntry(e, StateFailed, "canceled")
		return ctx.Err()
	}
	s.logEntry(e, StateFailed, code)
	return &Error{Code: code}
}

// DockerImage returns the Docker image ID of ref when the store imported it
// and it was not found missing.
func (s *Store) DockerImage(ref string) (imageID string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[ref]
	if e == nil || e.Docker == nil || e.State == StateMissing {
		return "", false
	}
	return e.Docker.ImageID, true
}

// Collect removes every image the store imported whose reference is not in
// keep and that no import is working on: its Docker image (in use keeps the
// entry for the next run), its prepared VM image (image_in_use keeps it),
// then its job's record and layout (Options.Remove), and then the entry.
// Each finished step is persisted, so a kept entry resumes where it
// stopped. Images the store did not import are never touched. It calls
// Options.Remove synchronously (see there).
func (s *Store) Collect(ctx context.Context, keep []string) {
	kept := make(map[string]bool, len(keep))
	for _, k := range keep {
		kept[k] = true
	}
	s.mu.Lock()
	for ref := range s.failed {
		if !kept[ref] && s.busy[ref] == nil {
			delete(s.failed, ref)
		}
	}
	var refs []string
	for ref := range s.entries {
		if !kept[ref] {
			refs = append(refs, ref)
		}
	}
	s.mu.Unlock()
	slices.Sort(refs)
	for _, ref := range refs {
		if ctx.Err() != nil {
			return
		}
		if !s.tryClaim(ref) {
			continue
		}
		s.collect(ctx, ref)
		s.release(ref)
	}
}

// collect runs Collect's steps for ref (claimed).
func (s *Store) collect(ctx context.Context, ref string) {
	s.mu.Lock()
	e := cloneEntry(s.entries[ref])
	s.mu.Unlock()
	if e == nil {
		return
	}
	if e.Docker != nil && s.opts.Docker != nil {
		err := s.opts.Docker.RemoveImage(ctx, e.Docker.ImageID)
		if err != nil && docker.ReasonOf(err) != docker.ReasonNotFound {
			s.logEntry(e, "kept", "docker:"+docker.ReasonOf(err))
			return
		}
		s.update(ref, func(e *Entry) { e.Docker = nil })
	}
	if e.VMPrepared && s.opts.VM != nil {
		if err := s.opts.VM.RemoveImage(ctx, ref); err != nil {
			s.logEntry(e, "kept", "vm")
			return
		}
		s.update(ref, func(e *Entry) { e.VMPrepared = false })
	}
	if s.opts.Remove != nil {
		if err := s.opts.Remove(e.JobID); err != nil {
			var c interface{ ErrorCode() string }
			code := "remove"
			if errors.As(err, &c) {
				code = c.ErrorCode()
			}
			s.logEntry(e, "kept", code)
			return
		}
	}
	s.mu.Lock()
	delete(s.entries, ref)
	delete(s.failed, ref)
	s.persistLocked()
	s.mu.Unlock()
	s.logEntry(e, "collected", "")
}

// update changes ref's entry and persists the index.
func (s *Store) update(ref string, change func(*Entry)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.entries[ref]; e != nil {
		change(e)
		s.persistLocked()
	}
}

// Reverify reads the daemon's image store and inspects the image of every
// Docker entry: one whose image ID is gone (a prune), or that lives in
// another image store than the daemon's, reads missing; one found again
// reads present. An unreachable daemon changes nothing. New runs it; the
// caller runs it before each Status.
func (s *Store) Reverify(ctx context.Context) {
	if s.opts.Docker == nil {
		return
	}
	if info, err := s.opts.Docker.Info(ctx); err == nil {
		kind := storeClassic
		if info.ContainerdStore {
			kind = storeContainerd
		}
		s.setKind(kind)
	}
	kind := s.StoreKind()
	type check struct{ ref, id, store string }
	var checks []check
	s.mu.Lock()
	for ref, e := range s.entries {
		if e.Docker != nil && (e.State == StatePresent || e.State == StateMissing) {
			checks = append(checks, check{ref, e.Docker.ImageID, e.Docker.Store})
		}
	}
	s.mu.Unlock()
	slices.SortFunc(checks, func(a, b check) int { return strings.Compare(a.ref, b.ref) })
	for _, c := range checks {
		state := StateMissing
		if kind == "" || c.store == kind {
			got, err := s.opts.Docker.InspectImage(ctx, c.id)
			switch {
			case err == nil && got.ID == c.id:
				state = StatePresent
			case err != nil && docker.ReasonOf(err) != docker.ReasonNotFound:
				continue // unreachable or unknown: no verdict
			}
		}
		s.mu.Lock()
		e := s.entries[c.ref]
		changed := e != nil && e.Docker != nil && e.Docker.ImageID == c.id && e.State != state &&
			(e.State == StatePresent || e.State == StateMissing)
		if changed {
			e.State = state
		}
		s.mu.Unlock()
		if changed {
			s.logEntry(e, state, "")
		}
	}
}

// Status returns one entry per distinct reference of refs, sorted: an
// import in flight reads importing or preparing, a failed import failed
// with its code, an imported image present or missing, and a reference the
// store does not hold missing.
func (s *Store) Status(refs []string) []sample.WorkloadImageEntry {
	sorted := slices.Clone(refs)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	out := make([]sample.WorkloadImageEntry, 0, len(sorted))
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ref := range sorted {
		st := sample.WorkloadImageEntry{Image: ref, State: StateMissing}
		if e := s.inflight[ref]; e != nil {
			st.State = e.State
		} else if code, ok := s.failed[ref]; ok {
			st.State, st.Code = StateFailed, code
		} else if e := s.entries[ref]; e != nil {
			st.State, st.Code = e.State, e.Code
		}
		out = append(out, st)
	}
	return out
}

// StoreKind is the Docker image store the last Info reported ("classic" or
// "containerd"); "" without Docker or before a successful Info.
func (s *Store) StoreKind() string {
	if s.opts.Docker == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.kind
}

func (s *Store) setKind(kind string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.kind = kind
}

// setInflight records a copy of e as in flight in state (Import goes on
// changing its own e) and logs the change.
func (s *Store) setInflight(e *Entry, state string) {
	e.State = state
	s.mu.Lock()
	s.inflight[e.Ref] = cloneEntry(e)
	s.mu.Unlock()
	s.logEntry(e, state, "")
}

// claim marks ref busy, waiting for a running Import or Collect of it.
func (s *Store) claim(ctx context.Context, ref string) error {
	for {
		s.mu.Lock()
		ch, busy := s.busy[ref]
		if !busy {
			s.busy[ref] = make(chan struct{})
			s.mu.Unlock()
			return nil
		}
		s.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// tryClaim marks ref busy unless it already is.
func (s *Store) tryClaim(ref string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, busy := s.busy[ref]; busy {
		return false
	}
	s.busy[ref] = make(chan struct{})
	return true
}

func (s *Store) release(ref string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ch, ok := s.busy[ref]; ok {
		close(ch)
		delete(s.busy, ref)
	}
}

// persistLocked writes the index (s.mu held); a failure is logged, and the
// next change writes it again.
func (s *Store) persistLocked() {
	if err := writeIndex(s.opts.IndexPath, s.entries); err != nil {
		slog.Warn("images: the image index could not be written")
	}
}

func cloneEntry(e *Entry) *Entry {
	if e == nil {
		return nil
	}
	cp := *e
	if e.Docker != nil {
		d := *e.Docker
		cp.Docker = &d
	}
	return &cp
}

// logEntry writes the one log line of a state change: image, version, job
// and code, never a path.
func (s *Store) logEntry(e *Entry, state, code string) {
	level := slog.LevelInfo
	if state == StateFailed || state == StateMissing || state == "kept" {
		level = slog.LevelWarn
	}
	slog.Log(context.Background(), level, "images: image state", "image", e.Name, "version", e.Version, "job", e.JobID, "state", state, "code", code)
}

func (s *Store) logState(r Request, state, code string) {
	s.logEntry(&Entry{Name: r.Name, Version: r.Version, JobID: r.JobID}, state, code)
}
