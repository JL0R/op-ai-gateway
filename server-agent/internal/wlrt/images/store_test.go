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
	"op-ai-server-agent/internal/sample"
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

func (c *calls) count(prefix string) int {
	n := 0
	for _, s := range c.all() {
		if strings.HasPrefix(s, prefix) {
			n++
		}
	}
	return n
}

// fakeDocker is an image store that records its calls. A load parses the
// archive as the real daemon would: a docker-archive (manifest.json) gets
// the config digest as its ID, an OCI layout (index.json) the manifest
// digest; both are tagged as the archive names them.
type fakeDocker struct {
	calls      *calls
	mu         sync.Mutex
	containerd bool
	// loadedID, when set, is the ID every load produces (a daemon that
	// loaded something else).
	loadedID  string
	block     bool
	images    map[string]string // ref (ID or tag) -> ID
	removeErr map[string]error
	archives  [][]byte
}

func newFakeDocker(c *calls, containerd bool) *fakeDocker {
	return &fakeDocker{calls: c, containerd: containerd, images: map[string]string{}, removeErr: map[string]error{}}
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
	d.images[id], d.images[tag] = id, id
	return nil
}

func (d *fakeDocker) InspectImage(_ context.Context, ref string) (docker.ImageInfo, error) {
	d.calls.add("docker.inspect " + ref)
	d.mu.Lock()
	defer d.mu.Unlock()
	id, ok := d.images[ref]
	if !ok {
		return docker.ImageInfo{}, &docker.Error{Reason: docker.ReasonNotFound}
	}
	return docker.ImageInfo{ID: id}, nil
}

func (d *fakeDocker) RemoveImage(_ context.Context, ref string) error {
	d.calls.add("docker.remove " + ref)
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.removeErr[ref]; err != nil {
		return err
	}
	if _, ok := d.images[ref]; !ok {
		return &docker.Error{Reason: docker.ReasonNotFound}
	}
	d.prune(ref)
	return nil
}

// prune drops the image id and every tag of it (a docker image prune).
func (d *fakeDocker) prune(id string) {
	for k, v := range d.images {
		if v == id {
			delete(d.images, k)
		}
	}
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

// untar returns the regular files of a tar by name ("" for a broken tar).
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
}

func (v *fakeVM) Prepare(ctx context.Context, image, auth string) error {
	v.calls.add("vm.prepare " + image + " auth=" + auth)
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
	s, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	return testStore{Store: s, opts: opts, calls: c}
}

// reopen is a fresh store over the same index (an agent restart).
func (ts testStore) reopen(t *testing.T) *Store {
	t.Helper()
	s, err := New(ts.opts)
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

func codeOf(t *testing.T, err error) string {
	t.Helper()
	var c interface{ ErrorCode() string }
	if !errors.As(err, &c) {
		t.Fatalf("error %v carries no ErrorCode", err)
	}
	return c.ErrorCode()
}

func noPhase(string) {}

func TestImportClassicStreamsDockerArchive(t *testing.T) {
	c := &calls{}
	d := newFakeDocker(c, false)
	ts := newTestStore(t, d, nil, c)
	f := ocitest.LoadableImage(t, "linux/amd64")
	r := ts.stage(t, f, "job-1", "agent-codex", "1.2.0", "linux/amd64")

	if err := ts.Import(t.Context(), r, noPhase); err != nil {
		t.Fatal(err)
	}
	files := d.archive(t, 0)
	var dm []struct {
		Config   string
		RepoTags []string
		Layers   []string
	}
	if err := json.Unmarshal(files["manifest.json"], &dm); err != nil || len(dm) != 1 {
		t.Fatalf("manifest.json %s: %v", files["manifest.json"], err)
	}
	p := f.Platforms[0]
	if dm[0].Config != "blobs/sha256/"+p.ConfigHex {
		t.Errorf("Config = %q", dm[0].Config)
	}
	var wantLayers []string
	for _, h := range p.LayerHexes {
		wantLayers = append(wantLayers, "blobs/sha256/"+h)
	}
	if !slices.Equal(dm[0].Layers, wantLayers) {
		t.Errorf("Layers = %v, want %v (manifest order)", dm[0].Layers, wantLayers)
	}
	if !slices.Equal(dm[0].RepoTags, []string{"op-images.invalid/agent-codex:1.2.0"}) {
		t.Errorf("RepoTags = %v", dm[0].RepoTags)
	}
	for _, h := range append([]string{p.ConfigHex}, p.LayerHexes...) {
		if !bytes.Equal(files["blobs/sha256/"+h], f.Blobs[h]) {
			t.Errorf("blob %s missing or altered in the archive", h)
		}
	}
	if _, ok := files["index.json"]; ok {
		t.Error("a docker-archive carries no index.json")
	}
	if id, ok := ts.DockerImage(refOf(r)); !ok || id != "sha256:"+p.ConfigHex {
		t.Errorf("DockerImage = %q %v, want the config digest", id, ok)
	}
	if ts.StoreKind() != "classic" {
		t.Errorf("StoreKind = %q", ts.StoreKind())
	}
	if got := ts.entry(refOf(r)); got == nil || got.Docker.Store != "classic" || got.JobID != "job-1" || !got.ImportedAt.Equal(fixedNow) {
		t.Errorf("entry = %+v", got)
	}

	info, err := os.Stat(ts.opts.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("index mode %v, want 0600", info.Mode().Perm())
	}
	again := ts.reopen(t)
	if id, ok := again.DockerImage(refOf(r)); !ok || id != "sha256:"+p.ConfigHex {
		t.Errorf("after a restart DockerImage = %q %v", id, ok)
	}
	if st := again.Status([]string{refOf(r)}); len(st) != 1 || st[0].State != StatePresent {
		t.Errorf("after a restart Status = %+v", st)
	}
}

func TestImportContainerdStreamsNarrowedLayout(t *testing.T) {
	c := &calls{}
	d := newFakeDocker(c, true)
	ts := newTestStore(t, d, nil, c)
	f := ocitest.LoadableImage(t, "linux/amd64", "linux/arm64")
	r := ts.stage(t, f, "job-1", "agent-codex", "1.2.0", "linux/arm64")

	if err := ts.Import(t.Context(), r, noPhase); err != nil {
		t.Fatal(err)
	}
	files := d.archive(t, 0)
	if string(files["oci-layout"]) != ociimage.OCILayoutJSON {
		t.Errorf("oci-layout = %q", files["oci-layout"])
	}
	var idx struct {
		MediaType string
		Manifests []ociimage.Descriptor
	}
	if err := json.Unmarshal(files["index.json"], &idx); err != nil {
		t.Fatal(err)
	}
	if len(idx.Manifests) != 1 {
		t.Fatalf("index.json lists %d manifests, want the platform's only", len(idx.Manifests))
	}
	m := idx.Manifests[0]
	if m.Digest != r.Image.ManifestDigest || m.Platform == nil || m.Platform.String() != "linux/arm64" {
		t.Errorf("manifest descriptor = %+v", m)
	}
	if m.Annotations["io.containerd.image.name"] != "op-images.invalid/agent-codex:1.2.0" {
		t.Errorf("annotations = %v", m.Annotations)
	}
	arm, amd := f.Platforms[1], f.Platforms[0]
	for _, h := range append([]string{arm.ManifestHex, arm.ConfigHex}, arm.LayerHexes...) {
		if !bytes.Equal(files["blobs/sha256/"+h], f.Blobs[h]) {
			t.Errorf("blob %s missing or altered", h)
		}
	}
	for _, h := range append([]string{amd.ManifestHex, amd.ConfigHex}, amd.LayerHexes...) {
		if _, ok := files["blobs/sha256/"+h]; ok {
			t.Errorf("blob %s of another platform was sent", h)
		}
	}
	if _, ok := files["manifest.json"]; ok {
		t.Error("the OCI layout carries no manifest.json")
	}
	got := ts.entry(refOf(r))
	if got == nil || got.Docker.Store != "containerd" || got.Docker.ImageID != r.Image.ManifestDigest {
		t.Fatalf("entry = %+v", got)
	}
	if id, ok := ts.DockerImage(refOf(r)); !ok || id != r.Image.ManifestDigest {
		t.Errorf("DockerImage = %q %v, want the manifest digest", id, ok)
	}
	if ts.StoreKind() != "containerd" {
		t.Errorf("StoreKind = %q", ts.StoreKind())
	}
}

func TestImportIdentityMismatchRemoves(t *testing.T) {
	for _, containerd := range []bool{false, true} {
		t.Run(map[bool]string{false: "classic", true: "containerd"}[containerd], func(t *testing.T) {
			c := &calls{}
			d := newFakeDocker(c, containerd)
			d.loadedID = "sha256:" + strings.Repeat("e", 64)
			ts := newTestStore(t, d, nil, c)
			r := ts.stage(t, ocitest.LoadableImage(t, "linux/amd64"), "job-1", "agent-codex", "1.2.0", "linux/amd64")

			err := ts.Import(t.Context(), r, noPhase)
			if code := codeOf(t, err); code != CodeImportMismatch {
				t.Fatalf("code = %q", code)
			}
			if !slices.Contains(c.all(), "docker.remove "+d.loadedID) {
				t.Errorf("calls %v, want the loaded image removed", c.all())
			}
			if ts.entry(refOf(r)) != nil {
				t.Error("a mismatched import left an entry")
			}
			if _, ok := ts.DockerImage(refOf(r)); ok {
				t.Error("DockerImage answers for a mismatched import")
			}
			st := ts.Status([]string{refOf(r)})
			if len(st) != 1 || st[0].State != StateFailed || st[0].Code != CodeImportMismatch {
				t.Errorf("Status = %+v", st)
			}
			if c.count("remove ") != 0 {
				t.Error("Import must never call Remove")
			}
		})
	}
}

func TestImportRefusesLayoutNotMatchingTheRequest(t *testing.T) {
	c := &calls{}
	d := newFakeDocker(c, false)
	ts := newTestStore(t, d, nil, c)
	r := ts.stage(t, ocitest.LoadableImage(t, "linux/amd64"), "job-1", "agent-codex", "1.2.0", "linux/amd64")

	bad := r
	bad.Image.ManifestDigest = "sha256:" + strings.Repeat("a", 64)
	if code := codeOf(t, ts.Import(t.Context(), bad, noPhase)); code != CodeImportMismatch {
		t.Errorf("another manifest digest: code %q", code)
	}
	bad = r
	bad.Image.IndexDigest = "sha256:" + strings.Repeat("b", 64)
	if code := codeOf(t, ts.Import(t.Context(), bad, noPhase)); code != CodeImportMismatch {
		t.Errorf("another index digest: code %q", code)
	}
	bad = r
	bad.Path = t.TempDir()
	if code := codeOf(t, ts.Import(t.Context(), bad, noPhase)); code != CodeImportFailed {
		t.Errorf("a path outside the images root: code %q", code)
	}
	if n := c.count("docker.load"); n != 0 {
		t.Errorf("%d loads for refused requests", n)
	}
}

func TestImportLayoutCorruptKeepsItsCode(t *testing.T) {
	c := &calls{}
	d := newFakeDocker(c, false)
	ts := newTestStore(t, d, nil, c)
	f := ocitest.LoadableImage(t, "linux/amd64")
	r := ts.stage(t, f, "job-1", "agent-codex", "1.2.0", "linux/amd64")
	layer := filepath.Join(r.Path, "blobs", "sha256", f.Platforms[0].LayerHexes[1])
	b, err := os.ReadFile(layer)
	if err != nil {
		t.Fatal(err)
	}
	b[len(b)/2] ^= 0xff // same size, other content
	if err := os.WriteFile(layer, b, 0o644); err != nil {
		t.Fatal(err)
	}
	if code := codeOf(t, ts.Import(t.Context(), r, noPhase)); code != ociimage.CodeDigestMismatch {
		t.Errorf("code = %q", code)
	}
	if n := c.count("docker.load"); n != 0 {
		t.Errorf("%d loads of a corrupt layout", n)
	}
}

func TestImportIsIdempotent(t *testing.T) {
	c := &calls{}
	d := newFakeDocker(c, false)
	ts := newTestStore(t, d, nil, c)
	r := ts.stage(t, ocitest.LoadableImage(t, "linux/amd64"), "job-1", "agent-codex", "1.2.0", "linux/amd64")
	if err := ts.Import(t.Context(), r, noPhase); err != nil {
		t.Fatal(err)
	}
	if err := ts.Import(t.Context(), r, noPhase); err != nil {
		t.Fatal(err)
	}
	// OnInstalled runs again after a restart while the job is in the
	// document.
	if err := ts.reopen(t).Import(t.Context(), r, noPhase); err != nil {
		t.Fatal(err)
	}
	if n := c.count("docker.load"); n != 1 {
		t.Errorf("%d loads, want 1", n)
	}

	// A pruned image is loaded again.
	d.mu.Lock()
	d.prune("sha256:" + strings.TrimPrefix(r.Image.ConfigDigest, "sha256:"))
	d.mu.Unlock()
	if err := ts.Import(t.Context(), r, noPhase); err != nil {
		t.Fatal(err)
	}
	if n := c.count("docker.load"); n != 2 {
		t.Errorf("%d loads after a prune, want 2", n)
	}
}

func TestImportTimeout(t *testing.T) {
	c := &calls{}
	d := newFakeDocker(c, false)
	d.block = true
	ts := newTestStore(t, d, nil, c)
	ts.opts.LoadTimeout = 50 * time.Millisecond
	s := ts.reopen(t)
	r := ts.stage(t, ocitest.LoadableImage(t, "linux/amd64"), "job-1", "agent-codex", "1.2.0", "linux/amd64")

	start := time.Now()
	err := s.Import(t.Context(), r, noPhase)
	if code := codeOf(t, err); code != CodeImportTimeout {
		t.Fatalf("code = %q", code)
	}
	if time.Since(start) > 5*time.Second {
		t.Error("the load timeout did not end the import")
	}
	if st := s.Status([]string{refOf(r)}); st[0].State != StateFailed || st[0].Code != CodeImportTimeout {
		t.Errorf("Status = %+v", st)
	}

	// A cancelled job is no timeout: its ctx error passes through.
	ctx, cancel := context.WithCancel(t.Context())
	ts.opts.LoadTimeout = time.Minute
	s = ts.reopen(t)
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	if err := s.Import(ctx, r, noPhase); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled import: %v", err)
	}
}

func TestImportPreparesVMAhead(t *testing.T) {
	t.Run("prepared", func(t *testing.T) {
		c := &calls{}
		vm := &fakeVM{calls: c}
		ts := newTestStore(t, nil, vm, c)
		r := ts.stage(t, ocitest.LoadableImage(t, "linux/amd64"), "job-1", "agent-codex", "1.2.0", "linux/amd64")
		var phases []string
		if err := ts.Import(t.Context(), r, func(p string) { phases = append(phases, p) }); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(phases, []string{StateImporting, StatePreparing}) {
			t.Errorf("phases %v", phases)
		}
		if got := c.all(); !slices.Equal(got, []string{"vm.prepare " + refOf(r) + " auth="}) {
			t.Errorf("calls %v, want one Prepare of the ref", got)
		}
		if e := ts.entry(refOf(r)); e == nil || !e.VMPrepared || e.Docker != nil {
			t.Errorf("entry %+v", e)
		}
		if ts.StoreKind() != "" {
			t.Errorf("StoreKind without Docker = %q", ts.StoreKind())
		}
		// Idempotent: prepared once.
		if err := ts.reopen(t).Import(t.Context(), r, noPhase); err != nil {
			t.Fatal(err)
		}
		if n := c.count("vm.prepare"); n != 1 {
			t.Errorf("%d prepares, want 1", n)
		}
	})
	t.Run("docker and vm", func(t *testing.T) {
		c := &calls{}
		ts := newTestStore(t, newFakeDocker(c, false), &fakeVM{calls: c}, c)
		r := ts.stage(t, ocitest.LoadableImage(t, "linux/amd64"), "job-1", "agent-codex", "1.2.0", "linux/amd64")
		var phases []string
		if err := ts.Import(t.Context(), r, func(p string) { phases = append(phases, p) }); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(phases, []string{StateImporting, StatePreparing}) {
			t.Errorf("phases %v", phases)
		}
		if e := ts.entry(refOf(r)); e == nil || !e.VMPrepared || e.Docker == nil {
			t.Errorf("entry %+v", e)
		}
	})
	t.Run("prepare fails", func(t *testing.T) {
		c := &calls{}
		d := newFakeDocker(c, false)
		ts := newTestStore(t, d, &fakeVM{calls: c, prepareErr: errors.New("vm: pull_failed /secret/path")}, c)
		r := ts.stage(t, ocitest.LoadableImage(t, "linux/amd64"), "job-1", "agent-codex", "1.2.0", "linux/amd64")
		err := ts.Import(t.Context(), r, noPhase)
		if code := codeOf(t, err); code != CodePrepareFailed {
			t.Fatalf("code = %q", code)
		}
		if strings.Contains(err.Error(), "secret") {
			t.Errorf("error %q carries the backend's text", err)
		}
		if ts.entry(refOf(r)) != nil {
			t.Error("a failed prepare left an entry")
		}
		// The Docker image this import loaded is removed again.
		if !slices.Contains(c.all(), "docker.remove "+r.Image.ConfigDigest) {
			t.Errorf("calls %v", c.all())
		}
	})
	t.Run("prepare times out", func(t *testing.T) {
		c := &calls{}
		ts := newTestStore(t, nil, &fakeVM{calls: c, block: true}, c)
		ts.opts.PrepareTimeout = 50 * time.Millisecond
		s := ts.reopen(t)
		r := ts.stage(t, ocitest.LoadableImage(t, "linux/amd64"), "job-1", "agent-codex", "1.2.0", "linux/amd64")
		if code := codeOf(t, s.Import(t.Context(), r, noPhase)); code != CodePrepareTimeout {
			t.Errorf("code = %q", code)
		}
	})
}

func TestCollectKeepsHeldAndUsed(t *testing.T) {
	c := &calls{}
	d := newFakeDocker(c, false)
	vm := &fakeVM{calls: c}
	ts := newTestStore(t, d, vm, c)
	var reqs []Request
	for i, name := range []string{"agent-a", "agent-b", "agent-c"} {
		r := ts.stage(t, ocitest.LoadableImageTitled(t, name, "linux/amd64", "linux/arm64"), "job-"+name, name, "1.0."+string(rune('0'+i)), "linux/amd64")
		if err := ts.Import(t.Context(), r, noPhase); err != nil {
			t.Fatal(err)
		}
		reqs = append(reqs, r)
	}
	// An image the store did not import.
	d.mu.Lock()
	d.images["sha256:foreign"] = "sha256:foreign"
	d.mu.Unlock()
	c.mu.Lock()
	c.log = nil
	c.mu.Unlock()

	keep := []string{refOf(reqs[0]), refOf(reqs[1])}
	ts.Collect(t.Context(), keep)
	third := reqs[2]
	want := []string{"docker.remove " + third.Image.ConfigDigest, "vm.remove " + refOf(third), "remove job-agent-c"}
	if got := c.all(); !slices.Equal(got, want) {
		t.Errorf("calls %v, want %v", got, want)
	}
	if ts.entry(refOf(third)) != nil {
		t.Error("the collected entry is still there")
	}
	for _, r := range reqs[:2] {
		if ts.entry(refOf(r)) == nil {
			t.Errorf("kept entry %s was dropped", r.Name)
		}
	}
	if ts.reopen(t).entry(refOf(third)) != nil {
		t.Error("the collected entry is still in the index")
	}

	t.Run("docker in use keeps the entry", func(t *testing.T) {
		c.mu.Lock()
		c.log = nil
		c.mu.Unlock()
		d.mu.Lock()
		d.removeErr[reqs[1].Image.ConfigDigest] = &docker.Error{Reason: docker.ReasonDaemonError}
		d.mu.Unlock()
		ts.Collect(t.Context(), keep[:1])
		if got := c.all(); !slices.Equal(got, []string{"docker.remove " + reqs[1].Image.ConfigDigest}) {
			t.Errorf("calls %v", got)
		}
		if ts.entry(refOf(reqs[1])) == nil {
			t.Fatal("an image in use was dropped")
		}
		if _, ok := d.images["sha256:foreign"]; !ok {
			t.Error("a foreign image was removed")
		}
	})
	t.Run("vm in use keeps the entry", func(t *testing.T) {
		c.mu.Lock()
		c.log = nil
		c.mu.Unlock()
		d.mu.Lock()
		delete(d.removeErr, reqs[1].Image.ConfigDigest)
		d.mu.Unlock()
		vm.removeErr = errors.New("vm: image_in_use")
		ts.Collect(t.Context(), keep[:1])
		if c.count("remove job-") != 0 {
			t.Errorf("calls %v: Remove despite the VM refusal", c.all())
		}
		e := ts.entry(refOf(reqs[1]))
		if e == nil || e.Docker != nil || !e.VMPrepared {
			t.Fatalf("entry %+v, want the Docker part gone and the VM part kept", e)
		}
		vm.removeErr = nil
		ts.Collect(t.Context(), keep[:1])
		if ts.entry(refOf(reqs[1])) != nil || c.count("remove job-agent-b") != 1 {
			t.Errorf("calls %v: the retry did not finish the collection", c.all())
		}
	})
	t.Run("remove failure keeps the entry", func(t *testing.T) {
		ts.opts.Remove = func(string) error { return errors.New("install.package_in_use") }
		s := ts.reopen(t)
		s.Collect(t.Context(), nil)
		if s.entry(refOf(reqs[0])) == nil {
			t.Error("the entry was dropped although Remove failed")
		}
	})
}

func TestCollectSkipsImportsInFlight(t *testing.T) {
	c := &calls{}
	vm := &fakeVM{calls: c, block: true}
	ts := newTestStore(t, nil, vm, c)
	r := ts.stage(t, ocitest.LoadableImage(t, "linux/amd64"), "job-1", "agent-codex", "1.2.0", "linux/amd64")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- ts.Import(ctx, r, noPhase) }()
	deadline := time.Now().Add(5 * time.Second)
	for c.count("vm.prepare") == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if st := ts.Status([]string{refOf(r)}); st[0].State != StatePreparing {
		t.Errorf("Status during the prepare = %+v", st)
	}
	ts.Collect(t.Context(), nil)
	if c.count("vm.remove") != 0 || c.count("remove ") != 0 {
		t.Errorf("calls %v: an import in flight was collected", c.all())
	}
	cancel()
	<-done
}

func TestReverifyMarksPrunedMissing(t *testing.T) {
	c := &calls{}
	d := newFakeDocker(c, false)
	ts := newTestStore(t, d, nil, c)
	r := ts.stage(t, ocitest.LoadableImage(t, "linux/amd64"), "job-1", "agent-codex", "1.2.0", "linux/amd64")
	if err := ts.Import(t.Context(), r, noPhase); err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	d.prune(r.Image.ConfigDigest)
	d.mu.Unlock()

	ts.Reverify(t.Context())
	unknown := ociimage.ImageRef("zz-other", "sha256:"+strings.Repeat("0", 64))
	st := ts.Status([]string{unknown, refOf(r), refOf(r)})
	want := []sample.WorkloadImageEntry{{Image: refOf(r), State: StateMissing}, {Image: unknown, State: StateMissing}}
	if !slices.Equal(st, want) {
		t.Errorf("Status = %+v, want %+v", st, want)
	}
	if _, ok := ts.DockerImage(refOf(r)); ok {
		t.Error("DockerImage answers for a pruned image")
	}
	// A restart re-verifies at New.
	if _, ok := ts.reopen(t).DockerImage(refOf(r)); ok {
		t.Error("DockerImage answers for a pruned image after a restart")
	}
	// The image coming back reads present again.
	d.mu.Lock()
	d.images[r.Image.ConfigDigest] = r.Image.ConfigDigest
	d.mu.Unlock()
	ts.Reverify(t.Context())
	if st := ts.Status([]string{refOf(r)}); st[0].State != StatePresent {
		t.Errorf("Status = %+v", st)
	}
}

func TestReverifyStoreChangeMarksMissing(t *testing.T) {
	c := &calls{}
	d := newFakeDocker(c, false)
	ts := newTestStore(t, d, nil, c)
	r := ts.stage(t, ocitest.LoadableImage(t, "linux/amd64"), "job-1", "agent-codex", "1.2.0", "linux/amd64")
	if err := ts.Import(t.Context(), r, noPhase); err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	d.containerd = true
	d.mu.Unlock()
	ts.Reverify(t.Context())
	if st := ts.Status([]string{refOf(r)}); st[0].State != StateMissing {
		t.Errorf("Status = %+v", st)
	}
	if ts.StoreKind() != "containerd" {
		t.Errorf("StoreKind = %q", ts.StoreKind())
	}
}

func TestNewReadsAnUnreadableIndexAsEmpty(t *testing.T) {
	dir := t.TempDir()
	idx := filepath.Join(dir, "server-agent-images.json")
	if err := os.WriteFile(idx, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := New(Options{Dir: dir, IndexPath: idx})
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Status([]string{"op-images.invalid/a@sha256:" + strings.Repeat("1", 64)}); got[0].State != StateMissing {
		t.Errorf("Status = %+v", got)
	}
	if _, err := New(Options{IndexPath: idx}); err == nil {
		t.Error("New without Dir must fail")
	}
}

// entry returns a copy of ref's entry, nil when there is none.
func (s *Store) entry(ref string) *Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[ref]
	if !ok {
		return nil
	}
	cp := *e
	if e.Docker != nil {
		d := *e.Docker
		cp.Docker = &d
	}
	return &cp
}
