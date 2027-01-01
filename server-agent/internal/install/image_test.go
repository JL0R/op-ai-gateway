// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/ociimage"
	"op-ai-server-agent/internal/ociimage/ocitest"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const testImageName = "agent-codex"

// recordingSource is a fakeSource that records the file index of every
// request, so a test can tell which files of a package were pulled.
type recordingSource struct {
	*fakeSource
	mu   sync.Mutex
	seen []int
}

func newRecordingSource(t *testing.T) (*recordingSource, *httptest.Server) {
	t.Helper()
	rs := &recordingSource{fakeSource: &fakeSource{data: map[string][][]byte{}, held: map[string]chan struct{}{}}}
	srv := httptest.NewServer(rs)
	t.Cleanup(srv.Close)
	return rs, srv
}

func (rs *recordingSource) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(r.URL.Path, "/")
	if i, err := strconv.Atoi(parts[len(parts)-1]); err == nil {
		rs.mu.Lock()
		rs.seen = append(rs.seen, i)
		rs.mu.Unlock()
	}
	rs.fakeSource.ServeHTTP(w, r)
}

func (rs *recordingSource) requests() []int {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return slices.Clone(rs.seen)
}

// imageLayout is a multi-platform OCI layout as a storage server keeps an
// image package: oci-layout, index.json and blobs/sha256/<hex>, in rel_path
// order.
type imageLayout struct {
	fix      ocitest.Fixture
	indexHex string
	files    []tfile
}

func newImageLayout(t *testing.T, platforms ...string) imageLayout {
	t.Helper()
	fix := ocitest.Image(t, platforms...)
	var ps []ociimage.PlatformImage
	for _, p := range fix.Platforms {
		osName, arch, _ := strings.Cut(p.Name, "/")
		ps = append(ps, ociimage.PlatformImage{
			Platform: ociimage.Platform{OS: osName, Architecture: arch},
			Manifest: ociimage.Descriptor{MediaType: "application/vnd.oci.image.manifest.v1+json", Digest: "sha256:" + p.ManifestHex, Size: int64(len(p.ManifestData))},
		})
	}
	raw, digest := ociimage.CanonicalIndex(ps)
	data := map[string][]byte{
		"oci-layout":                       []byte(ociimage.OCILayoutJSON),
		"index.json":                       ociimage.LayoutIndexJSON(digest, int64(len(raw))),
		"blobs/sha256/" + ocitest.Hex(raw): raw,
	}
	for h, b := range fix.Blobs {
		data["blobs/sha256/"+h] = b
	}
	l := imageLayout{fix: fix, indexHex: ocitest.Hex(raw)}
	for rel, b := range data {
		l.files = append(l.files, tfile{rel, b})
	}
	sort.Slice(l.files, func(i, k int) bool { return l.files[i].rel < l.files[k].rel })
	return l
}

// rels returns the layout files' rel_paths that platform i pulls: the layout
// files, the index blob and the platform's manifest, config and layer.
func (l imageLayout) rels(i int) []string {
	p := l.fix.Platforms[i]
	out := []string{
		"oci-layout", "index.json", "blobs/sha256/" + l.indexHex,
		"blobs/sha256/" + p.ManifestHex, "blobs/sha256/" + p.ConfigHex, "blobs/sha256/" + p.LayerHex,
	}
	sort.Strings(out)
	return out
}

func (l imageLayout) data(rel string) []byte {
	for _, f := range l.files {
		if f.rel == rel {
			return f.data
		}
	}
	return nil
}

// imageCopy is the copy of layout's platform i as job id, served by src.
func imageCopy(t *testing.T, src *recordingSource, srv *httptest.Server, id string, l imageLayout, i int) transfer.CopyJob {
	t.Helper()
	h, port := hostPort(t, srv.URL)
	p := l.fix.Platforms[i]
	specs := make([]transfer.FileSpec, len(l.files))
	var data [][]byte
	for k, f := range l.files {
		specs[k] = transfer.FileSpec{RelPath: f.rel, Size: int64(len(f.data)), SHA256: sha(f.data)}
		data = append(data, f.data)
	}
	src.set(id, data...)
	bytes := int64(len(p.ManifestData) + len(l.fix.Blobs[p.ConfigHex]) + len(l.fix.Blobs[p.LayerHex]))
	return transfer.CopyJob{
		JobID: id,
		Package: transfer.PackageSpec{
			ID: "pkg-" + id, Kind: pkgfmt.KindImage, Name: testImageName, Version: "v1", Platform: p.Name,
			ArchiveFormat: pkgfmt.FormatOCI, Files: specs,
		},
		Source: transfer.SourceEndpoint{Host: h, Port: port},
		Secret: testSecret,
		Image: &transfer.ImageCopy{
			IndexDigest: "sha256:" + l.indexHex, Platform: p.Name, ManifestDigest: "sha256:" + p.ManifestHex,
			ConfigDigest: "sha256:" + p.ConfigHex, Bytes: bytes,
		},
	}
}

// imageEnv is an images root and an install ledger beside it.
type imageEnv struct {
	images, state string
}

func newImageEnv(t *testing.T) imageEnv {
	t.Helper()
	base := t.TempDir()
	e := imageEnv{images: filepath.Join(base, "images"), state: filepath.Join(base, "state")}
	if err := os.MkdirAll(e.state, 0o700); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e imageEnv) ledger(t *testing.T) *Ledger {
	t.Helper()
	return OpenLedger(filepath.Join(e.state, "ledger.json"), LedgerDirs{Images: e.images}, t.Logf)
}

func (e imageEnv) final() string { return filepath.Join(e.images, testImageName, "v1") }

// installer opens an installer on the images root with led and hook;
// mutate adjusts the options first (nil: none).
func (e imageEnv) installer(t *testing.T, led *Ledger, hook OnInstalledFunc, mutate func(*Options)) *Installer {
	t.Helper()
	opts := Options{ImagesDir: e.images, Ledger: led, OnInstalled: hook}
	if mutate != nil {
		mutate(&opts)
	}
	in, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(in.Close)
	return in
}

// hookCall is one OnInstalled call.
type hookCall struct {
	rec Record
	img transfer.ImageCopy
}

type hookLog struct {
	mu    sync.Mutex
	calls []hookCall
}

func (h *hookLog) add(rec Record, img transfer.ImageCopy) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, hookCall{rec, img})
}

func (h *hookLog) list() []hookCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.calls)
}

// codedErr is a hook error carrying a stable code, as the image store's are.
type codedErr struct{ code string }

func (e codedErr) Error() string     { return "import refused: " + e.code }
func (e codedErr) ErrorCode() string { return e.code }

// TestImageCopyPullsOnlyThePlatform (Review Focus 9): of a two-platform
// layout, an arm64 copy pulls the layout files, the index blob and the arm64
// manifest, config and layer, never an amd64 blob; it installs them below
// <images>/<name>/<version> as a ledger record of kind image and hands that
// record to OnInstalled once, before it reports done.
func TestImageCopyPullsOnlyThePlatform(t *testing.T) {
	src, srv := newRecordingSource(t)
	l := newImageLayout(t, "linux/amd64", "linux/arm64")
	job := imageCopy(t, src, srv, "job-img", l, 1)
	e := newImageEnv(t)
	led := e.ledger(t)
	var hooks hookLog
	in := e.installer(t, led, func(_ context.Context, rec Record, img transfer.ImageCopy, phase func(string)) error {
		hooks.add(rec, img)
		return nil
	}, nil)
	in.Apply(docOf(job))
	r := waitPhase(t, in, "job-img", transfer.PhaseDone)

	want := l.rels(1)
	var got []string
	var total int64
	for _, f := range r.Result.Files {
		got = append(got, f.RelPath)
		if data := l.data(f.RelPath); f.Size != int64(len(data)) || f.SHA256 != sha(data) {
			t.Errorf("result file %+v does not match the layout", f)
		}
		total += f.Size
	}
	sort.Strings(got)
	if !slices.Equal(got, want) {
		t.Fatalf("result files = %v, want %v", got, want)
	}
	if r.Result.Path != e.final() || r.BytesTotal != total || r.BytesDone != total {
		t.Fatalf("result path %q bytes %d/%d, want %q %d", r.Result.Path, r.BytesDone, r.BytesTotal, e.final(), total)
	}
	amd := l.fix.Platforms[0]
	foreign := []string{"blobs/sha256/" + amd.ManifestHex, "blobs/sha256/" + amd.ConfigHex, "blobs/sha256/" + amd.LayerHex}
	for _, i := range src.requests() {
		if slices.Contains(foreign, l.files[i].rel) {
			t.Errorf("the copy requested the amd64 blob %s", l.files[i].rel)
		}
	}
	for _, rel := range want {
		if b, err := os.ReadFile(filepath.Join(e.final(), filepath.FromSlash(rel))); err != nil || string(b) != string(l.data(rel)) {
			t.Errorf("%s not installed: %v", rel, err)
		}
	}
	for _, rel := range foreign {
		if exists(filepath.Join(e.final(), filepath.FromSlash(rel))) {
			t.Errorf("amd64 blob %s installed", rel)
		}
	}
	calls := hooks.list()
	if len(calls) != 1 || calls[0].rec.Kind != pkgfmt.KindImage || calls[0].rec.JobID != "job-img" ||
		calls[0].rec.Path != e.final() || calls[0].img != *job.Image || len(calls[0].rec.Files) != len(want) {
		t.Fatalf("OnInstalled calls = %+v", calls)
	}
	if rec, ok := led.Committed("job-img"); !ok || rec.Kind != pkgfmt.KindImage || len(rec.Files) != len(want) {
		t.Fatalf("ledger record = %+v, %v", rec, ok)
	}
	if !in.Caps().ImagesDir {
		t.Error("Caps().ImagesDir = false with an open images root")
	}
}

// TestImageCopyPreChecks: every admission refusal of an image copy comes
// before any byte moves: the source sees no request.
func TestImageCopyPreChecks(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Options)
		want   string
	}{
		{"not allowed", func(o *Options) {
			o.ImageCheck = func(transfer.CopyJob) error { return &Error{Code: CodeImageNotAllowed} }
		}, CodeImageNotAllowed},
		{"no platform", func(o *Options) {
			o.ImageCheck = func(transfer.CopyJob) error { return &Error{Code: CodeImageNoPlatform} }
		}, CodeImageNoPlatform},
		{"no images dir", func(o *Options) { o.ImagesDir = "" }, CodeKindNotConfigured},
		{"no space", func(o *Options) {
			o.Free = func(string) (uint64, error) { return 1 << 10, nil }
			o.VolumeOf = func(string) string { return "vol" }
		}, CodeNoSpace},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src, srv := newRecordingSource(t)
			l := newImageLayout(t, "linux/amd64", "linux/arm64")
			job := imageCopy(t, src, srv, "job-img", l, 1)
			e := newImageEnv(t)
			called := false
			in := e.installer(t, e.ledger(t), func(context.Context, Record, transfer.ImageCopy, func(string)) error {
				called = true
				return nil
			}, c.mutate)
			in.Apply(docOf(job))
			r := waitPhase(t, in, "job-img", transfer.PhaseFailed)
			if r.ErrorCode != c.want {
				t.Fatalf("code = %q, want %q", r.ErrorCode, c.want)
			}
			if reqs := src.requests(); len(reqs) != 0 {
				t.Fatalf("the source saw requests %v before the refusal", reqs)
			}
			if called || exists(e.final()) {
				t.Fatal("a refused copy installed or handed over")
			}
		})
	}
}

// TestImageCopyConfigMismatch: a manifest whose config is not the copy's
// ConfigDigest fails image.manifest_invalid; nothing is installed and the
// staging directory is gone.
func TestImageCopyConfigMismatch(t *testing.T) {
	src, srv := newRecordingSource(t)
	l := newImageLayout(t, "linux/amd64", "linux/arm64")
	job := imageCopy(t, src, srv, "job-img", l, 1)
	job.Image.ConfigDigest = "sha256:" + l.fix.Platforms[0].ConfigHex // a file of the package, not arm64's config
	e := newImageEnv(t)
	led := e.ledger(t)
	in := e.installer(t, led, func(context.Context, Record, transfer.ImageCopy, func(string)) error {
		t.Error("OnInstalled ran for a refused manifest")
		return nil
	}, nil)
	in.Apply(docOf(job))
	if r := waitPhase(t, in, "job-img", transfer.PhaseFailed); r.ErrorCode != ociimage.CodeManifestInvalid {
		t.Fatalf("code = %q, want %s", r.ErrorCode, ociimage.CodeManifestInvalid)
	}
	if exists(filepath.Join(e.images, stagingDir, "job-img")) {
		t.Fatal("the staging directory survived the failure")
	}
	if exists(e.final()) || len(led.Records()) != 0 {
		t.Fatal("a refused manifest was installed")
	}
}

// TestImageCopyHookFailureRemovesInstall: a failed hand-over removes the
// installed layout and its record again; the job fails with the hook's code,
// or image.import_failed when the error carries none.
func TestImageCopyHookFailureRemovesInstall(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{codedErr{"image.import_mismatch"}, "image.import_mismatch"},
		{errors.New("daemon said no"), CodeImageImportFailed},
	} {
		t.Run(c.want, func(t *testing.T) {
			src, srv := newRecordingSource(t)
			l := newImageLayout(t, "linux/amd64", "linux/arm64")
			job := imageCopy(t, src, srv, "job-img", l, 0)
			e := newImageEnv(t)
			led := e.ledger(t)
			in := e.installer(t, led, func(context.Context, Record, transfer.ImageCopy, func(string)) error { return c.err }, nil)
			in.Apply(docOf(job))
			r := waitPhase(t, in, "job-img", transfer.PhaseFailed)
			if r.ErrorCode != c.want || strings.Contains(r.ErrorMessage, "daemon") {
				t.Fatalf("report = %+v, want code %s and a fixed message", r, c.want)
			}
			if exists(e.final()) {
				t.Fatal("the installed layout survived the failed hand-over")
			}
			if _, ok := led.Committed("job-img"); ok || len(led.Records()) != 0 {
				t.Fatal("the ledger still holds the image record")
			}
		})
	}
}

// TestImageCopyResumesImportAfterRestart (Review Focus 8): the agent stops
// between the commit and the end of the hand-over. The next installer finds
// the committed record of the job, skips the pull, runs OnInstalled again and
// reports done only once it returned, never from the ledger alone.
func TestImageCopyResumesImportAfterRestart(t *testing.T) {
	src, srv := newRecordingSource(t)
	l := newImageLayout(t, "linux/amd64", "linux/arm64")
	job := imageCopy(t, src, srv, "job-img", l, 1)
	e := newImageEnv(t)
	entered := make(chan struct{}, 1)
	in := e.installer(t, e.ledger(t), func(ctx context.Context, _ Record, _ transfer.ImageCopy, _ func(string)) error {
		entered <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}, nil)
	in.Apply(docOf(job))
	<-entered
	if r, _ := jobReport(in, "job-img"); r.Phase != transfer.PhaseImporting {
		t.Fatalf("phase during the hand-over = %q, want importing", r.Phase)
	}
	in.Close()
	pulled := len(src.requests())

	led2 := e.ledger(t)
	if rec, ok := led2.Committed("job-img"); !ok || rec.Kind != pkgfmt.KindImage {
		t.Fatal("the committed image record did not survive the stop")
	}
	var hooks hookLog
	entered2, release := make(chan struct{}, 1), make(chan struct{})
	in2 := e.installer(t, led2, func(_ context.Context, rec Record, img transfer.ImageCopy, _ func(string)) error {
		hooks.add(rec, img)
		entered2 <- struct{}{}
		<-release
		return nil
	}, nil)
	in2.Apply(docOf(job))
	select {
	case <-entered2:
	case <-time.After(10 * time.Second):
		t.Fatal("OnInstalled did not run again after the restart")
	}
	for range 5 {
		if r, _ := jobReport(in2, "job-img"); r.Phase == transfer.PhaseDone {
			t.Fatal("done reported before the hand-over returned")
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(release)
	r := waitPhase(t, in2, "job-img", transfer.PhaseDone)
	if got := len(src.requests()); got != pulled {
		t.Fatalf("the restarted job pulled again: %d requests, want %d", got, pulled)
	}
	calls := hooks.list()
	if len(calls) != 1 || calls[0].rec.Kind != pkgfmt.KindImage || calls[0].img != *job.Image {
		t.Fatalf("OnInstalled calls after the restart = %+v", calls)
	}
	if r.Result == nil || r.Result.Path != e.final() || len(r.Result.Files) != len(l.rels(1)) {
		t.Fatalf("done report = %+v", r)
	}
}

// TestImageRecordsHiddenFromInventoryAndDelete: an image record is no
// installed package: the inventory leaves it out and a document delete naming
// it fails install.image_not_deletable. Only RemoveImage removes it, files and
// record.
func TestImageRecordsHiddenFromInventoryAndDelete(t *testing.T) {
	src, srv := newRecordingSource(t)
	l := newImageLayout(t, "linux/amd64")
	job := imageCopy(t, src, srv, "job-img", l, 0)
	e := newImageEnv(t)
	led := e.ledger(t)
	in := e.installer(t, led, func(context.Context, Record, transfer.ImageCopy, func(string)) error { return nil }, nil)
	in.Apply(docOf(job))
	waitPhase(t, in, "job-img", transfer.PhaseDone)
	if inv, _ := in.PendingInstalledPackages(); inv == nil || len(*inv) != 0 {
		t.Fatalf("inventory = %v, want an empty list", inv)
	}
	in.Apply(deleteDoc(transfer.InstalledDelete{JobID: "del-1", InstallJobID: "job-img"}))
	if r := waitPhase(t, in, "del-1", transfer.PhaseFailed); r.ErrorCode != CodeImageNotDeletable {
		t.Fatalf("delete = %+v, want %s", r, CodeImageNotDeletable)
	}
	if !exists(e.final()) {
		t.Fatal("a refused delete removed the image")
	}
	if err := in.RemoveImage("job-img"); err != nil {
		t.Fatalf("RemoveImage: %v", err)
	}
	if exists(e.final()) || exists(filepath.Join(e.images, testImageName)) {
		t.Fatal("RemoveImage left the layout behind")
	}
	if _, ok := led.Committed("job-img"); ok {
		t.Fatal("RemoveImage left the record behind")
	}
	if err := in.RemoveImage("job-img"); err != nil {
		t.Fatalf("RemoveImage of an absent record: %v", err)
	}
}
