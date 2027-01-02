package images

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"op-ai-server-agent/internal/ociimage"
	"op-ai-server-agent/internal/ocipull"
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

// cleanupTimeout bounds the removal of an image a failed import loaded.
const cleanupTimeout = 30 * time.Second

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
	// RemoveImage never forces: it answers an absent image with
	// docker.ReasonNotFound, untags a tag whose image other tags still hold,
	// and refuses an image a container uses or, by ID, one several tags
	// name.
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
	// calls it synchronously, once per job that delivered the image, and
	// RemoveImage takes the installer's installMu and asks BinariesInUse:
	// Collect's caller must never be a goroutine BinariesInUse waits on.
	// Import never calls it. nil skips the step.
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
	Ref     string `json:"ref"`
	Name    string `json:"name"`
	Version string `json:"version"`
	// JobIDs are the copy jobs that delivered the reference, sorted; each
	// job's record is removed when the entry is collected.
	JobIDs         []string     `json:"job_ids"`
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
// into ("classic" or "containerd"), its image ID (the config digest in the
// classic store, the platform manifest digest in the containerd store) and
// the tag the load gave it.
type DockerEntry struct {
	Store   string `json:"store"`
	ImageID string `json:"image_id"`
	Tag     string `json:"tag"`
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
	// kind is the image store and dockerRoot the data root the last Info
	// reported.
	kind, dockerRoot string
	// keptLogged is the code each collection step last kept an entry with
	// (key: reference and step), so a stuck entry is logged at Warn once
	// and at Debug while it stays stuck (logKept).
	keptLogged map[string]string
}

// New opens the store: it reads the index (an unreadable one is moved
// aside, logged, and read as empty) and re-verifies the Docker entries,
// bounded by ctx.
func New(ctx context.Context, o Options) (*Store, error) {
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
		opts: o, entries: loadIndex(o.IndexPath, o.Now),
		inflight: map[string]*Entry{}, failed: map[string]string{}, busy: map[string]chan struct{}{},
		keptLogged: map[string]string{},
	}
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
// restart; r's job joins the entry's jobs. A reference whose platform
// manifest changed replaces its earlier Docker image, which is removed once
// the new import finished. A failure removes what this call loaded and
// carries its code (ErrorCode); the job's cancel passes through as the ctx
// error. It never calls Options.Remove.
func (s *Store) Import(ctx context.Context, r Request, phase func(string)) error {
	if phase == nil {
		phase = func(string) {
			// No caller reports the phases.
		}
	}
	ref := ociimage.ImageRef(r.Name, r.Image.IndexDigest)
	if _, _, ok := ociimage.ParseImageRef(ref); !ok || r.JobID == "" || r.Version == "" {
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

	p := s.planImport(ctx, ref, r)
	if p.same && !p.needDocker && !p.needVM {
		s.adopt(ref, r.JobID)
		return nil
	}
	return s.runImport(ctx, r, p, phase)
}

// importPlan is what an Import does: the entry it builds, the Docker image
// of an earlier manifest it replaces (nil for none), whether the reference
// already holds this manifest (same) and which backends still need the
// image.
type importPlan struct {
	entry              *Entry
	replaced           *DockerEntry
	same               bool
	needDocker, needVM bool
}

// planImport reads the earlier entry of ref (and forgets its failure) and
// plans the import of r: the backends that lack the image, and the entry it
// builds from what the earlier one holds.
func (s *Store) planImport(ctx context.Context, ref string, r Request) importPlan {
	s.mu.Lock()
	delete(s.failed, ref)
	prev := cloneEntry(s.entries[ref])
	s.clearKeptLocked(ref, "")
	s.mu.Unlock()
	p := importPlan{same: prev != nil && prev.ManifestDigest == r.Image.ManifestDigest}
	p.needDocker = s.opts.Docker != nil && !(p.same && s.dockerHolds(ctx, prev))
	p.needVM = s.opts.VM != nil && !(p.same && prev.VMPrepared)
	p.entry = &Entry{
		Ref: ref, Name: r.Name, Version: r.Version, JobIDs: []string{r.JobID}, Platform: r.Image.Platform,
		ManifestDigest: r.Image.ManifestDigest, ConfigDigest: r.Image.ConfigDigest,
	}
	if prev != nil {
		p.entry.JobIDs = withJob(prev.JobIDs, r.JobID)
		if p.same {
			if !p.needDocker {
				p.entry.Docker = prev.Docker
			}
			p.entry.VMPrepared = prev.VMPrepared
		} else {
			p.replaced = prev.Docker
		}
	}
	return p
}

// runImport runs the import p of r: Docker loads the layout when it needs
// the image, the VM prepares it when it does, then the entry is finished and
// the Docker image of an earlier manifest removed (see Import).
func (s *Store) runImport(ctx context.Context, r Request, p importPlan, phase func(string)) error {
	e := p.entry
	s.setInflight(e, StateImporting)
	phase(StateImporting)

	root, rel, pi, err := s.open(ctx, r)
	if err != nil {
		return s.fail(ctx, e, nil, err)
	}
	defer root.Close()

	var loaded *DockerEntry
	if p.needDocker {
		out, err := s.importDocker(ctx, root, rel, r, pi)
		if err != nil {
			return s.fail(ctx, e, out.loaded, err)
		}
		e.Docker = &out.entry
		loaded = e.Docker
	}
	if p.needVM {
		s.setInflight(e, StatePreparing)
		phase(StatePreparing)
		if err := s.prepare(ctx, e.Ref); err != nil {
			return s.fail(ctx, e, loaded, err)
		}
		e.VMPrepared = true
	}
	if err := s.finish(ctx, e, loaded); err != nil {
		return err
	}
	if p.replaced != nil && s.opts.Docker != nil && (e.Docker == nil || p.replaced.ImageID != e.Docker.ImageID) {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		if err := s.dropDocker(cctx, "", *p.replaced); err != nil {
			s.logEntry(e, "kept", "replaced:"+docker.ReasonOf(err))
		}
	}
	return nil
}

// withJob is jobs with job added, sorted and without duplicates.
func withJob(jobs []string, job string) []string {
	out := append(slices.Clone(jobs), job)
	slices.Sort(out)
	return slices.Compact(out)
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

// adopt finishes an Import that found everything in place: jobID joins the
// entry's jobs (the layout is its record too), and the entry reads present.
func (s *Store) adopt(ref, jobID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[ref]
	if e == nil {
		return
	}
	e.State, e.Code = StatePresent, ""
	if jobs := withJob(e.JobIDs, jobID); !slices.Equal(jobs, e.JobIDs) {
		e.JobIDs = jobs
		s.persistLocked()
	}
}

// open re-verifies the layout at r.Path below the images root and checks
// that it is the image r names: its index digest, and the platform's
// manifest and config digests.
func (s *Store) open(ctx context.Context, r Request) (*os.Root, string, ociimage.PlatformImage, error) {
	rel, err := filepath.Rel(s.opts.Dir, r.Path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		logImageStep(slog.LevelWarn, "staged layout rejected", imageLogFields{Image: r.Name, Version: r.Version, Job: r.JobID, Code: CodeImportFailed})
		return nil, "", ociimage.PlatformImage{}, &Error{Code: CodeImportFailed}
	}
	root, err := os.OpenRoot(s.opts.Dir)
	if err != nil {
		logImageStep(slog.LevelWarn, "images root unavailable", imageLogFields{Image: r.Name, Version: r.Version, Job: r.JobID, Code: CodeImportFailed})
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

// LocalImage gives the VM backend's disk source the storage-delivered image
// ref: the platform image of its entry (Digest = the index digest; the
// config and layers read from the layout) and, by layer digest, the
// absolute path of each layer blob below the images root. An import in
// flight counts: Import prepares the VM before the entry is finished.
//
// The layout at <Dir>/<name>/<version> is re-verified first (OpenPlatform)
// and must still be the image the entry names; every layer must be a
// regular file, never a symlink, so the backend links only verified bytes.
// ok is false when the store holds no such ref or the layout fails, and
// when ctx ends before the verification finished.
func (s *Store) LocalImage(ctx context.Context, ref string) (ocipull.Image, map[string]string, bool) {
	_, indexDigest, ok := ociimage.ParseImageRef(ref)
	if !ok {
		return ocipull.Image{}, nil, false
	}
	s.mu.Lock()
	e := s.inflight[ref]
	if e == nil {
		e = s.entries[ref]
	}
	e = cloneEntry(e)
	s.mu.Unlock()
	if e == nil {
		return ocipull.Image{}, nil, false
	}
	r := Request{
		JobID: e.jobs(), Name: e.Name, Version: e.Version, Path: filepath.Join(s.opts.Dir, e.Name, e.Version),
		Image: transfer.ImageCopy{
			IndexDigest: indexDigest, Platform: e.Platform, ManifestDigest: e.ManifestDigest, ConfigDigest: e.ConfigDigest,
		},
	}
	root, rel, pi, err := s.open(ctx, r)
	if err != nil {
		if ctx.Err() != nil {
			return ocipull.Image{}, nil, false
		}
		code := CodeImportFailed
		if se, ok := errors.AsType[*Error](err); ok {
			code = se.Code
		}
		logImageStep(slog.LevelWarn, "unavailable to the VM", imageLogFields{Image: e.Name, Version: e.Version, Code: code})
		return ocipull.Image{}, nil, false
	}
	defer root.Close()
	img, layers, err := localImage(root, s.opts.Dir, rel, indexDigest, pi)
	if err != nil {
		logImageStep(slog.LevelWarn, "unavailable to the VM", imageLogFields{Image: e.Name, Version: e.Version, Code: CodeImportFailed})
		return ocipull.Image{}, nil, false
	}
	return img, layers, true
}

// localImage builds LocalImage's answer from the verified platform image pi
// of the layout rel below root (the images root dir).
func localImage(root *os.Root, dir, rel, indexDigest string, pi ociimage.PlatformImage) (ocipull.Image, map[string]string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return ocipull.Image{}, nil, err
	}
	blobs := filepath.Join(rel, "blobs", "sha256")
	chex := strings.TrimPrefix(pi.Config.Digest, ocipull.DigestPrefix)
	raw, err := root.ReadFile(filepath.Join(blobs, chex))
	if err != nil {
		return ocipull.Image{}, nil, err
	}
	// Read again after OpenPlatform: the bytes handed on are checked here.
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != chex {
		return ocipull.Image{}, nil, errors.New("images: the config blob changed")
	}
	cfg, err := ocipull.ParseConfig(raw)
	if err != nil {
		return ocipull.Image{}, nil, err
	}
	img := ocipull.Image{Digest: indexDigest, Config: cfg, RawConfig: raw}
	layers := make(map[string]string, len(pi.Layers))
	for _, l := range pi.Layers {
		name := filepath.Join(blobs, strings.TrimPrefix(l.Digest, ocipull.DigestPrefix))
		fi, err := root.Lstat(name)
		if err != nil {
			return ocipull.Image{}, nil, err
		}
		if !fi.Mode().IsRegular() {
			return ocipull.Image{}, nil, errors.New("images: a layer blob is no regular file")
		}
		img.Layers = append(img.Layers, ocipull.Layer{Digest: l.Digest, MediaType: l.MediaType, Size: l.Size})
		layers[l.Digest] = filepath.Join(dir, name)
	}
	return img, layers, nil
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
func (s *Store) finish(ctx context.Context, e *Entry, loaded *DockerEntry) error {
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
		logImageStep(slog.LevelWarn, "index write failed", imageLogFields{Image: e.Name, Version: e.Version, Job: e.jobs(), Code: CodeImportFailed})
		return s.fail(ctx, e, loaded, &Error{Code: CodeImportFailed})
	}
	delete(s.inflight, e.Ref)
	s.mu.Unlock()
	s.logEntry(fin, StatePresent, "")
	return nil
}

// fail ends the import e with err. It removes the Docker image this call
// loaded (loaded: a verified image, or whatever a failed identity check
// found) under dropDocker's rules: never an image another entry holds.
// When that removal fails, a verified image stays in the index as failed,
// so that Collect removes it later (or the next Import adopts it); an image
// that failed its identity check is only logged. A reference's earlier
// entry is kept as it was otherwise.
func (s *Store) fail(ctx context.Context, e *Entry, loaded *DockerEntry, err error) error {
	code := CodeImportFailed
	var se *Error
	if errors.As(err, &se) {
		code = se.Code
	}
	if loaded != nil {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		rmErr := s.dropDocker(cctx, "", *loaded)
		cancel()
		if rmErr != nil {
			s.logEntry(e, "kept", "rollback:"+docker.ReasonOf(rmErr))
			if e.Docker != nil && e.Docker.ImageID == loaded.ImageID {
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

func (s *Store) setInfo(kind, dockerRoot string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.kind, s.dockerRoot = kind, dockerRoot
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
		logImageStep(slog.LevelWarn, "index write failed", imageLogFields{})
	}
}

func cloneEntry(e *Entry) *Entry {
	if e == nil {
		return nil
	}
	cp := *e
	cp.JobIDs = slices.Clone(e.JobIDs)
	if e.Docker != nil {
		d := *e.Docker
		cp.Docker = &d
	}
	return &cp
}

// jobs is the entry's jobs for a log line.
func (e *Entry) jobs() string { return strings.Join(e.JobIDs, ",") }

// logEntry writes the one log line of a state change: image, version, job
// and code, never a path.
func (s *Store) logEntry(e *Entry, state, code string) {
	level := slog.LevelInfo
	if state == StateFailed || state == StateMissing || state == "kept" {
		level = slog.LevelWarn
	}
	logImageStep(level, "state", imageLogFields{Image: e.Name, Version: e.Version, Job: e.jobs(), State: state, Code: code})
}

func (s *Store) logState(r Request, state, code string) {
	s.logEntry(&Entry{Name: r.Name, Version: r.Version, JobIDs: []string{r.JobID}}, state, code)
}
