package images

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"op-ai-server-agent/internal/ociimage"
	"op-ai-server-agent/internal/ociimage/ocitest"
	"op-ai-server-agent/internal/transfer"
	"op-ai-server-agent/internal/wlrt/docker"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestMain keeps the store's state log lines out of the test output.
func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.DiscardHandler))
	os.Exit(m.Run())
}

// calls is the ordered call log shared by the fakes and the Remove hook.
type calls struct {
	mu  sync.Mutex
	log []string
}

func (c *calls) add(s string) {
	c.mu.Lock()
	c.log = append(c.log, s)
	c.mu.Unlock()
}

func (c *calls) all() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.log)
}

// changes is the call log without the read-only inspects.
func (c *calls) changes() []string {
	return slices.DeleteFunc(c.all(), func(s string) bool { return strings.HasPrefix(s, "docker.inspect ") })
}

func (c *calls) reset() {
	c.mu.Lock()
	c.log = nil
	c.mu.Unlock()
}

func (c *calls) count(prefix string) int {
	n := 0
	for _, s := range c.all() {
		if strings.HasPrefix(s, prefix) {
			n++
		}
	}
	return n
}

var errConflict = &docker.Error{Reason: docker.ReasonDaemonError}

// fakeDocker is an image store with Docker's tag semantics, as the Task 13
// live runs showed them in both stores: a load tags the image (moving the
// tag from any earlier image); removing a tag only untags while another tag
// holds the image, and deletes it with the last tag unless a container uses
// it; removing by ID is refused while several tags name the image or a
// container uses it. A load parses the archive as the daemon would: a
// docker-archive (manifest.json) gets the config digest as its ID, an OCI
// layout (index.json) the manifest digest.
type fakeDocker struct {
	calls      *calls
	mu         sync.Mutex
	containerd bool
	// loadedID, when set, is the ID every load produces (a daemon that
	// loaded something else).
	loadedID string
	// block: the load waits for its ctx. shortRead: it reads a few bytes
	// and answers success. failAfterTag: it tags the image, then fails.
	block, shortRead, failAfterTag bool
	ids                            map[string]bool
	tags                           map[string]string // tag -> ID
	used                           map[string]bool   // IDs a container uses
	removeErr                      map[string]error
	archives                       [][]byte
}

func newFakeDocker(c *calls, containerd bool) *fakeDocker {
	return &fakeDocker{
		calls: c, containerd: containerd,
		ids: map[string]bool{}, tags: map[string]string{}, used: map[string]bool{}, removeErr: map[string]error{},
	}
}

func (d *fakeDocker) Info(context.Context) (docker.DaemonInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return docker.DaemonInfo{ContainerdStore: d.containerd, DockerRootDir: "/var/lib/docker"}, nil
}

func (d *fakeDocker) LoadImage(ctx context.Context, r io.Reader) error {
	d.calls.add("docker.load")
	if d.block {
		<-ctx.Done()
		return ctx.Err()
	}
	if d.shortRead {
		_, err := io.ReadFull(r, make([]byte, 16))
		return err
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	files := untar(b)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.archives = append(d.archives, b)
	var id, tag string
	if m, ok := files["manifest.json"]; ok {
		var dm []struct {
			Config   string
			RepoTags []string
		}
		if err := json.Unmarshal(m, &dm); err != nil || len(dm) != 1 || len(dm[0].RepoTags) != 1 {
			return errors.New("bad manifest.json")
		}
		id, tag = "sha256:"+strings.TrimPrefix(dm[0].Config, "blobs/sha256/"), dm[0].RepoTags[0]
	} else {
		var idx struct {
			Manifests []struct {
				Digest      string
				Annotations map[string]string
			}
		}
		if err := json.Unmarshal(files["index.json"], &idx); err != nil || len(idx.Manifests) != 1 {
			return errors.New("bad index.json")
		}
		id, tag = idx.Manifests[0].Digest, idx.Manifests[0].Annotations["io.containerd.image.name"]
	}
	if d.loadedID != "" {
		id = d.loadedID
	}
	d.ids[id], d.tags[tag] = true, id
	if d.failAfterTag {
		return &docker.Error{Reason: docker.ReasonImageLoadFailed}
	}
	return nil
}

// tagsOf lists the tags naming id (d.mu held).
func (d *fakeDocker) tagsOf(id string) []string {
	var out []string
	for t, i := range d.tags {
		if i == id {
			out = append(out, t)
		}
	}
	slices.Sort(out)
	return out
}

func (d *fakeDocker) InspectImage(_ context.Context, ref string) (docker.ImageInfo, error) {
	d.calls.add("docker.inspect " + ref)
	d.mu.Lock()
	defer d.mu.Unlock()
	id := ref
	if t, ok := d.tags[ref]; ok {
		id = t
	}
	if !d.ids[id] {
		return docker.ImageInfo{}, &docker.Error{Reason: docker.ReasonNotFound}
	}
	return docker.ImageInfo{ID: id, RepoTags: d.tagsOf(id)}, nil
}

func (d *fakeDocker) RemoveImage(_ context.Context, ref string) error {
	d.calls.add("docker.remove " + ref)
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.removeErr[ref]; err != nil {
		return err
	}
	if id, ok := d.tags[ref]; ok {
		last := len(d.tagsOf(id)) == 1
		if last && d.used[id] {
			return errConflict
		}
		delete(d.tags, ref)
		if last {
			delete(d.ids, id)
		}
		return nil
	}
	if !d.ids[ref] {
		return &docker.Error{Reason: docker.ReasonNotFound}
	}
	if len(d.tagsOf(ref)) > 1 || d.used[ref] {
		return errConflict
	}
	d.prune(ref)
	return nil
}

// prune drops the image id and every tag of it (d.mu held; a docker
// image prune by hand).
func (d *fakeDocker) prune(id string) {
	delete(d.ids, id)
	for t, i := range d.tags {
		if i == id {
			delete(d.tags, t)
		}
	}
}

// with runs f under d.mu.
func (d *fakeDocker) with(f func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	f()
}

func (d *fakeDocker) has(id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.ids[id]
}

func (d *fakeDocker) tag(tag string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.tags[tag]
}

func (d *fakeDocker) archive(t *testing.T, i int) map[string][]byte {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.archives) <= i {
		t.Fatalf("%d archives loaded, want at least %d", len(d.archives), i+1)
	}
	return untar(d.archives[i])
}

// untar returns the regular files of a tar by name.
func untar(b []byte) map[string][]byte {
	out := map[string][]byte{}
	tr := tar.NewReader(bytes.NewReader(b))
	for {
		h, err := tr.Next()
		if err != nil {
			return out
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return out
		}
		out[h.Name] = data
	}
}

type fakeVM struct {
	calls      *calls
	prepareErr error
	block      bool
	removeErr  error
	// onPrepare, when set, runs inside Prepare (as the VM backend's disk
	// source asks the store for the image).
	onPrepare func(ctx context.Context, image string)
}

func (v *fakeVM) Prepare(ctx context.Context, image, auth string) error {
	v.calls.add("vm.prepare " + image + " auth=" + auth)
	if v.onPrepare != nil {
		v.onPrepare(ctx, image)
	}
	if v.block {
		<-ctx.Done()
		return ctx.Err()
	}
	return v.prepareErr
}

func (v *fakeVM) RemoveImage(_ context.Context, ref string) error {
	v.calls.add("vm.remove " + ref)
	return v.removeErr
}

var fixedNow = time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

// testStore is a store over a fresh images root and index path.
type testStore struct {
	*Store
	opts  Options
	calls *calls
}

func newTestStore(t *testing.T, d Docker, vm VM, c *calls) testStore {
	t.Helper()
	dir := t.TempDir()
	opts := Options{
		Docker: d, VM: vm, Dir: filepath.Join(dir, "images"), IndexPath: filepath.Join(dir, "state", "server-agent-images.json"),
		Remove: func(jobID string) error { c.add("remove " + jobID); return nil },
		Now:    func() time.Time { return fixedNow },
	}
	if err := os.MkdirAll(opts.Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := New(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	return testStore{Store: s, opts: opts, calls: c}
}

// reopen is a fresh store over the same index (an agent restart).
func (ts testStore) reopen(t *testing.T) *Store {
	t.Helper()
	s, err := New(t.Context(), ts.opts)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// stage writes the canonical layout of f below <Dir>/<name>/<version> (as
// the installer stages a copy) and returns the request for platform.
func (ts testStore) stage(t *testing.T, f ocitest.Fixture, job, name, version, platform string) Request {
	t.Helper()
	root, err := os.OpenRoot(ts.opts.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := root.MkdirAll(name, 0o755); err != nil {
		t.Fatal(err)
	}
	rel := filepath.Join(name, version)
	img, err := ociimage.ReadArchive(t.Context(), bytes.NewReader(f.BuildxTar()), root, rel, ociimage.DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(img.Platforms, func(p ociimage.PlatformImage) bool { return p.Platform.String() == platform })
	if i < 0 {
		t.Fatalf("fixture has no %s", platform)
	}
	p := img.Platforms[i]
	return Request{JobID: job, Name: name, Version: version, Path: filepath.Join(ts.opts.Dir, rel), Image: transfer.ImageCopy{
		IndexDigest: img.IndexDigest, Platform: platform, ManifestDigest: p.Manifest.Digest, ConfigDigest: p.Config.Digest, Bytes: p.Bytes(),
	}}
}

func refOf(r Request) string { return ociimage.ImageRef(r.Name, r.Image.IndexDigest) }

func tagOf(r Request) string { return dockerTag(r.Name, r.Version, r.Image.IndexDigest) }

func codeOf(t *testing.T, err error) string {
	t.Helper()
	var c interface{ ErrorCode() string }
	if !errors.As(err, &c) {
		t.Fatalf("error %v carries no ErrorCode", err)
	}
	return c.ErrorCode()
}

func noPhase(string) {}

// entry returns a copy of ref's entry, nil when there is none.
func (s *Store) entry(ref string) *Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneEntry(s.entries[ref])
}

// mustImport imports r and fails the test on an error.
func (ts testStore) mustImport(t *testing.T, r Request) {
	t.Helper()
	if err := ts.Import(t.Context(), r, noPhase); err != nil {
		t.Fatalf("Import %s: %v", r.Name, err)
	}
}
