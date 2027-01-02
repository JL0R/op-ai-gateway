package images

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"op-ai-server-agent/internal/ociimage"
	"op-ai-server-agent/internal/ociimage/ocitest"
	"op-ai-server-agent/internal/ocipull"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestImportClassicStreamsDockerArchive(t *testing.T) {
	c := &calls{}
	d := newFakeDocker(c, false)
	ts := newTestStore(t, d, nil, c)
	f := ocitest.LoadableImage(t, "linux/amd64")
	r := ts.stage(t, f, "job-1", "agent-codex", "1.2.0", "linux/amd64")

	ts.mustImport(t, r)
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
	got := ts.entry(refOf(r))
	if got == nil || got.Docker.Store != "classic" || got.Docker.Tag != "op-images.invalid/agent-codex:1.2.0" ||
		!slices.Equal(got.JobIDs, []string{"job-1"}) || !got.ImportedAt.Equal(fixedNow) {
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

	ts.mustImport(t, r)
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

// TestImportVersionNotADockerTag (fix round 1, point 10): a version Docker's
// tag grammar refuses gets the deterministic tag idx-<index digest hex>; a
// VM-only store never checks the grammar.
func TestImportVersionNotADockerTag(t *testing.T) {
	c := &calls{}
	d := newFakeDocker(c, false)
	ts := newTestStore(t, d, nil, c)
	r := ts.stage(t, ocitest.LoadableImage(t, "linux/amd64"), "job-1", "agent-codex", "-rc1", "linux/amd64")
	ts.mustImport(t, r)
	want := "op-images.invalid/agent-codex:idx-" + strings.TrimPrefix(r.Image.IndexDigest, "sha256:")
	var dm []struct{ RepoTags []string }
	if err := json.Unmarshal(d.archive(t, 0)["manifest.json"], &dm); err != nil || !slices.Equal(dm[0].RepoTags, []string{want}) {
		t.Errorf("RepoTags %+v (%v), want %s", dm, err, want)
	}
	if e := ts.entry(refOf(r)); e == nil || e.Docker.Tag != want {
		t.Errorf("entry %+v", e)
	}

	vmOnly := newTestStore(t, nil, &fakeVM{calls: c}, c)
	if err := vmOnly.Import(t.Context(), vmOnly.stage(t, ocitest.LoadableImage(t, "linux/amd64"), "job-2", "agent-codex", "-rc1", "linux/amd64"), noPhase); err != nil {
		t.Errorf("VM-only import of a version that is no Docker tag: %v", err)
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
			if d.has(d.loadedID) || d.tag(tagOf(r)) != "" {
				t.Errorf("calls %v: the loaded image or its tag is still there", c.all())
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

// TestImportMismatchSparesAnotherEntrysImage (fix round 1, point 5): when a
// mismatched load turns out to be an image another entry holds, only the
// new tag goes; the image and the other entry's tag stay.
func TestImportMismatchSparesAnotherEntrysImage(t *testing.T) {
	c := &calls{}
	d := newFakeDocker(c, true)
	ts := newTestStore(t, d, nil, c)
	a := ts.stage(t, ocitest.LoadableImageTitled(t, "a", "linux/amd64"), "job-a", "agent-a", "1.0.0", "linux/amd64")
	ts.mustImport(t, a)
	d.with(func() { d.loadedID = a.Image.ManifestDigest })
	b := ts.stage(t, ocitest.LoadableImageTitled(t, "b", "linux/amd64"), "job-b", "agent-b", "1.0.0", "linux/amd64")
	if code := codeOf(t, ts.Import(t.Context(), b, noPhase)); code != CodeImportMismatch {
		t.Fatalf("code = %q", code)
	}
	if !d.has(a.Image.ManifestDigest) || d.tag(tagOf(a)) != a.Image.ManifestDigest {
		t.Errorf("calls %v: the other entry's image or tag was removed", c.changes())
	}
	if slices.Contains(c.all(), "docker.remove "+a.Image.ManifestDigest) {
		t.Errorf("calls %v: removal by the other entry's ID", c.all())
	}
	if d.tag(tagOf(b)) != "" {
		t.Error("the mismatched load's own tag is still there")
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
	ts.mustImport(t, r)
	ts.mustImport(t, r)
	// OnInstalled runs again after a restart while the job is in the
	// document.
	if err := ts.reopen(t).Import(t.Context(), r, noPhase); err != nil {
		t.Fatal(err)
	}
	if n := c.count("docker.load"); n != 1 {
		t.Errorf("%d loads, want 1", n)
	}

	// A pruned image is loaded again.
	d.with(func() { d.prune(r.Image.ConfigDigest) })
	ts.mustImport(t, r)
	if n := c.count("docker.load"); n != 2 {
		t.Errorf("%d loads after a prune, want 2", n)
	}
}

// TestImportSecondJobJoinsTheEntry (fix round 1, point 3): a second job
// delivering the same reference makes no load and joins the entry's jobs,
// also across a restart.
func TestImportSecondJobJoinsTheEntry(t *testing.T) {
	c := &calls{}
	ts := newTestStore(t, newFakeDocker(c, false), nil, c)
	r := ts.stage(t, ocitest.LoadableImage(t, "linux/amd64"), "job-1", "agent-codex", "1.2.0", "linux/amd64")
	ts.mustImport(t, r)
	r2 := r
	r2.JobID = "job-0"
	ts.mustImport(t, r2)
	if n := c.count("docker.load"); n != 1 {
		t.Errorf("%d loads, want 1", n)
	}
	if e := ts.reopen(t).entry(refOf(r)); e == nil || !slices.Equal(e.JobIDs, []string{"job-0", "job-1"}) {
		t.Errorf("entry after a restart %+v", e)
	}
}

// TestImportManifestChangeRemovesEarlierImage (fix round 1, point 12): the
// reference's platform manifest changed; once the new image is in, the
// earlier one is removed (its tag moved with the new load, so by its ID).
func TestImportManifestChangeRemovesEarlierImage(t *testing.T) {
	c := &calls{}
	d := newFakeDocker(c, false)
	ts := newTestStore(t, d, nil, c)
	f := ocitest.LoadableImage(t, "linux/amd64", "linux/arm64")
	amd := ts.stage(t, f, "job-1", "agent-codex", "1.2.0", "linux/amd64")
	ts.mustImport(t, amd)
	arm := amd
	arm.JobID = "job-2"
	arm.Image = ts.stage(t, f, "job-2", "agent-codex", "1.2.1", "linux/arm64").Image
	arm.Image.IndexDigest = amd.Image.IndexDigest
	ts.mustImport(t, arm)
	if d.has(amd.Image.ConfigDigest) || !d.has(arm.Image.ConfigDigest) {
		t.Errorf("calls %v: the earlier image is still there or the new one is gone", c.changes())
	}
	e := ts.entry(refOf(amd))
	if e == nil || e.Docker.ImageID != arm.Image.ConfigDigest || !slices.Equal(e.JobIDs, []string{"job-1", "job-2"}) {
		t.Errorf("entry %+v", e)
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

// TestImportFailedLoadRemovesALateTag (fix round 1, point 6): a load that
// failed but tagged the image anyway leaves neither the tag nor the image.
func TestImportFailedLoadRemovesALateTag(t *testing.T) {
	c := &calls{}
	d := newFakeDocker(c, false)
	d.failAfterTag = true
	ts := newTestStore(t, d, nil, c)
	r := ts.stage(t, ocitest.LoadableImage(t, "linux/amd64"), "job-1", "agent-codex", "1.2.0", "linux/amd64")
	if code := codeOf(t, ts.Import(t.Context(), r, noPhase)); code != CodeImportFailed {
		t.Fatalf("code = %q", code)
	}
	if d.tag(tagOf(r)) != "" || d.has(r.Image.ConfigDigest) {
		t.Errorf("calls %v: the late tag or image is still there", c.changes())
	}

	// A late tag on an image another entry holds: only the tag goes.
	d.with(func() { d.failAfterTag = false })
	other := ts.stage(t, ocitest.LoadableImage(t, "linux/amd64"), "job-o", "agent-other", "1.0.0", "linux/amd64")
	ts.mustImport(t, other) // same content: the same image ID
	d.with(func() { d.failAfterTag = true })
	if code := codeOf(t, ts.Import(t.Context(), r, noPhase)); code != CodeImportFailed {
		t.Fatalf("code = %q", code)
	}
	if d.tag(tagOf(r)) != "" || !d.has(other.Image.ConfigDigest) || d.tag(tagOf(other)) != other.Image.ConfigDigest {
		t.Errorf("calls %v: the other entry's image was touched", c.changes())
	}
}

// TestImportLoadAnsweredBeforeTheArchiveEnded (fix round 1, point 14): the
// daemon answered success while the archive writer had not finished.
func TestImportLoadAnsweredBeforeTheArchiveEnded(t *testing.T) {
	c := &calls{}
	d := newFakeDocker(c, false)
	d.shortRead = true
	ts := newTestStore(t, d, nil, c)
	r := ts.stage(t, ocitest.LoadableImage(t, "linux/amd64"), "job-1", "agent-codex", "1.2.0", "linux/amd64")
	if code := codeOf(t, ts.Import(t.Context(), r, noPhase)); code != CodeImportFailed {
		t.Fatalf("code = %q", code)
	}
	if ts.entry(refOf(r)) != nil || c.count("docker.inspect sha256:") != 0 {
		t.Errorf("calls %v: a cut archive went on to the identity check", c.all())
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
		if d.has(r.Image.ConfigDigest) {
			t.Errorf("calls %v: the loaded image is still there", c.changes())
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

// TestImportRollbackFailureKeepsVerifiedImage (fix round 1, point 14): the
// VM failed, and the verified Docker image could not be removed; it stays
// in the index as failed, and a later Collect removes it.
func TestImportRollbackFailureKeepsVerifiedImage(t *testing.T) {
	c := &calls{}
	d := newFakeDocker(c, false)
	ts := newTestStore(t, d, &fakeVM{calls: c, prepareErr: errors.New("vm: failed")}, c)
	r := ts.stage(t, ocitest.LoadableImage(t, "linux/amd64"), "job-1", "agent-codex", "1.2.0", "linux/amd64")
	d.with(func() { d.removeErr[tagOf(r)] = errConflict })
	if code := codeOf(t, ts.Import(t.Context(), r, noPhase)); code != CodePrepareFailed {
		t.Fatalf("code = %q", code)
	}
	e := ts.reopen(t).entry(refOf(r))
	if e == nil || e.Docker == nil || e.Docker.ImageID != r.Image.ConfigDigest || e.VMPrepared {
		t.Fatalf("persisted entry %+v, want the verified Docker image only", e)
	}
	if st := ts.Status([]string{refOf(r)}); st[0].State != StateFailed || st[0].Code != CodePrepareFailed {
		t.Errorf("Status = %+v", st)
	}
	d.with(func() { delete(d.removeErr, tagOf(r)) })
	ts.Collect(t.Context(), nil)
	if ts.entry(refOf(r)) != nil || d.has(r.Image.ConfigDigest) || c.count("remove job-1") != 1 {
		t.Errorf("calls %v: the kept image was not collected", c.changes())
	}
}

// TestStoreLocalImage pins what the VM backend's disk source gets: the
// entry's platform image under the index digest, with the config and the
// layers read from the layout, and the verified layer blobs by path below
// the images root. It answers while the import prepares the VM (the entry
// is still in flight) and after it finished.
func TestStoreLocalImage(t *testing.T) {
	f := ocitest.LoadableImage(t, "linux/amd64", "linux/arm64")
	setup := func(t *testing.T) (testStore, Request) {
		t.Helper()
		c := &calls{}
		vm := &fakeVM{calls: c}
		ts := newTestStore(t, nil, vm, c)
		r := ts.stage(t, f, "job-1", "agent-codex", "1.2.0", "linux/arm64")
		type answer struct {
			img    ocipull.Image
			layers map[string]string
			ok     bool
		}
		var during answer
		vm.onPrepare = func(ctx context.Context, image string) {
			during.img, during.layers, during.ok = ts.LocalImage(ctx, image)
		}
		ts.mustImport(t, r)
		if !during.ok {
			t.Fatal("LocalImage found nothing while the import prepared the VM")
		}
		after := answer{}
		after.img, after.layers, after.ok = ts.LocalImage(t.Context(), refOf(r))
		if !after.ok || !reflect.DeepEqual(after, during) {
			t.Fatalf("LocalImage after the import = %+v, during = %+v", after, during)
		}
		return ts, r
	}

	t.Run("the platform image from the layout", func(t *testing.T) {
		ts, r := setup(t)
		img, layers, ok := ts.LocalImage(t.Context(), refOf(r))
		if !ok {
			t.Fatal("LocalImage found nothing")
		}
		p := f.Platforms[1]
		if img.Digest != r.Image.IndexDigest {
			t.Errorf("Digest = %s, want the index digest", img.Digest)
		}
		if !bytes.Equal(img.RawConfig, f.Blobs[p.ConfigHex]) {
			t.Errorf("RawConfig = %s, want the config blob", img.RawConfig)
		}
		if !slices.Equal(img.Config.Cmd, []string{"/op-fixture"}) {
			t.Errorf("Config = %+v", img.Config)
		}
		var digests []string
		for _, l := range img.Layers {
			digests = append(digests, l.Digest)
			h := strings.TrimPrefix(l.Digest, "sha256:")
			if l.Size != int64(len(f.Blobs[h])) || l.MediaType != ocipull.MediaTypeOCILayerGzip {
				t.Errorf("layer %+v", l)
			}
			path := layers[l.Digest]
			if !filepath.IsAbs(path) || !strings.HasPrefix(path, ts.opts.Dir+string(filepath.Separator)) {
				t.Errorf("layer path %q is not below the images root", path)
			}
			if b, err := os.ReadFile(path); err != nil || !bytes.Equal(b, f.Blobs[h]) {
				t.Errorf("layer %s at its path: %v", l.Digest, err)
			}
		}
		var want []string
		for _, h := range p.LayerHexes {
			want = append(want, "sha256:"+h)
		}
		if !slices.Equal(digests, want) || len(layers) != len(want) {
			t.Errorf("layers %v (paths %v), want %v in manifest order", digests, layers, want)
		}
	})
	t.Run("unknown refs", func(t *testing.T) {
		ts, r := setup(t)
		for _, ref := range []string{
			ociimage.ImageRef("agent-codex", "sha256:"+strings.Repeat("e", 64)),
			"registry.example/agent-codex@" + r.Image.IndexDigest,
			"",
		} {
			if _, _, ok := ts.LocalImage(t.Context(), ref); ok {
				t.Errorf("LocalImage(%q) found an image", ref)
			}
		}
	})
	t.Run("a tampered layer", func(t *testing.T) {
		ts, r := setup(t)
		path := filepath.Join(r.Path, "blobs", "sha256", f.Platforms[1].LayerHexes[0])
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("tampered"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, ok := ts.LocalImage(t.Context(), refOf(r)); ok {
			t.Error("LocalImage gave a layout whose layer fails its digest")
		}
	})
	t.Run("a layer behind a symlink", func(t *testing.T) {
		ts, r := setup(t)
		h := f.Platforms[1].LayerHexes[0]
		path := filepath.Join(r.Path, "blobs", "sha256", h)
		moved := filepath.Join(r.Path, "moved-layer")
		if err := os.Rename(path, moved); err != nil {
			t.Fatal(err)
		}
		// Relative, so the root's own rule (no escape) lets it through.
		if err := os.Symlink(filepath.Join("..", "..", "moved-layer"), path); err != nil {
			t.Fatal(err)
		}
		if _, _, ok := ts.LocalImage(t.Context(), refOf(r)); ok {
			t.Error("LocalImage gave a layer that is a symlink")
		}
	})
	t.Run("a cancelled verification", func(t *testing.T) {
		ts, r := setup(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, _, ok := ts.LocalImage(ctx, refOf(r)); ok {
			t.Error("LocalImage gave an image its cancelled verification never finished")
		}
		if _, _, ok := ts.LocalImage(t.Context(), refOf(r)); !ok {
			t.Error("LocalImage found nothing once the ctx was live again")
		}
	})
	t.Run("the layout gone", func(t *testing.T) {
		ts, r := setup(t)
		if err := os.RemoveAll(r.Path); err != nil {
			t.Fatal(err)
		}
		if _, _, ok := ts.LocalImage(t.Context(), refOf(r)); ok {
			t.Error("LocalImage gave an image whose layout is gone")
		}
	})
}
