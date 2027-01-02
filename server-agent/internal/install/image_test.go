// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/diskspace"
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
	"sync/atomic"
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
			var called atomic.Bool
			in := e.installer(t, e.ledger(t), func(context.Context, Record, transfer.ImageCopy, func(string)) error {
				called.Store(true)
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
			if called.Load() || exists(e.final()) {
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
	in2 := e.installer(t, led2, func(ctx context.Context, rec Record, img transfer.ImageCopy, _ func(string)) error {
		hooks.add(rec, img)
		entered2 <- struct{}{}
		select {
		case <-release:
			return nil
		case <-ctx.Done(): // a failed test closes the installer
			return ctx.Err()
		}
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

// withoutFile returns job with the package file rel removed (and the source
// serving the rest in the same order).
func withoutFile(t *testing.T, src *recordingSource, job transfer.CopyJob, l imageLayout, rel string) transfer.CopyJob {
	t.Helper()
	var specs []transfer.FileSpec
	var data [][]byte
	for _, f := range l.files {
		if f.rel == rel {
			continue
		}
		specs = append(specs, transfer.FileSpec{RelPath: f.rel, Size: int64(len(f.data)), SHA256: sha(f.data)})
		data = append(data, f.data)
	}
	src.set(job.JobID, data...)
	job.Package.Files = specs
	return job
}

// TestImageCopySpecInvalid: validateImageSpec refuses every malformed image
// copy with copy.invalid_job before the source sees a request.
func TestImageCopySpecInvalid(t *testing.T) {
	src, srv := newRecordingSource(t)
	l := newImageLayout(t, "linux/amd64", "linux/arm64")
	arm := l.fix.Platforms[1]
	cases := []struct {
		name   string
		mutate func(j *transfer.CopyJob)
	}{
		{"no image fields", func(j *transfer.CopyJob) { j.Image = nil }},
		{"platform differs from the package's", func(j *transfer.CopyJob) { j.Package.Platform = "linux/amd64" }},
		{"platform not accepted", func(j *transfer.CopyJob) { j.Package.Platform, j.Image.Platform = "linux/arm/v7", "linux/arm/v7" }},
		{"invalid name", func(j *transfer.CopyJob) { j.Package.Name = "Agent" }},
		{"invalid version", func(j *transfer.CopyJob) { j.Package.Version = ".." }},
		{"invalid index digest", func(j *transfer.CopyJob) { j.Image.IndexDigest = "md5:" + l.indexHex }},
		{"invalid manifest digest", func(j *transfer.CopyJob) { j.Image.ManifestDigest = "sha256:" + strings.ToUpper(arm.ManifestHex) }},
		{"index equals manifest", func(j *transfer.CopyJob) { j.Image.ManifestDigest = j.Image.IndexDigest }},
		{"negative bytes", func(j *transfer.CopyJob) { j.Image.Bytes = -1 }},
		{"bytes above the image limit", func(j *transfer.CopyJob) { j.Image.Bytes = ociimage.DefaultLimits.MaxTotalBytes + 1 }},
		{"bytes that would overflow", func(j *transfer.CopyJob) { j.Image.Bytes = 1 << 62 }},
		{"category", func(j *transfer.CopyJob) { j.Package.Category = "chat" }},
		{"variant", func(j *transfer.CopyJob) { j.Package.Variant = "cuda" }},
		{"shared", func(j *transfer.CopyJob) { j.Package.Shared = true }},
		{"dependencies", func(j *transfer.CopyJob) {
			j.Dependencies = []transfer.DependencyRef{{Kind: "binary", Name: "x", Version: "1", Digest: strings.Repeat("a", 64)}}
		}},
		{"WSL target", func(j *transfer.CopyJob) { j.Target = "wsl:Ubuntu" }},
		{"file outside the layout", func(j *transfer.CopyJob) {
			j.Package.Files = append(j.Package.Files, transfer.FileSpec{RelPath: "manifest.json", Size: 2, SHA256: sha([]byte("[]"))})
		}},
		{"blob checksum is not its name", func(j *transfer.CopyJob) {
			for i, f := range j.Package.Files {
				if f.RelPath == "blobs/sha256/"+arm.LayerHex {
					j.Package.Files[i].SHA256 = strings.Repeat("0", 64)
				}
			}
		}},
		{"config blob missing", func(j *transfer.CopyJob) {
			*j = withoutFile(t, src, *j, l, "blobs/sha256/"+arm.ConfigHex)
		}},
		{"oci-layout missing", func(j *transfer.CopyJob) { *j = withoutFile(t, src, *j, l, "oci-layout") }},
		{"image fields on a model", func(j *transfer.CopyJob) {
			m := modelCopy(t, srv, j.JobID, "qwen", tfile{"m.gguf", []byte("x")})
			m.Image = j.Image
			*j = m
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			job := imageCopy(t, src, srv, "job-bad", l, 1)
			job.Package.Files = slices.Clone(job.Package.Files)
			c.mutate(&job)
			e := newImageEnv(t)
			in := e.installer(t, e.ledger(t), func(context.Context, Record, transfer.ImageCopy, func(string)) error { return nil }, func(o *Options) {
				o.ModelsDir = filepath.Join(filepath.Dir(e.images), "models")
			})
			before := len(src.requests())
			in.Apply(docOf(job))
			if r := waitPhase(t, in, "job-bad", transfer.PhaseFailed); r.ErrorCode != CodeInvalidJob {
				t.Fatalf("code = %q, want %s", r.ErrorCode, CodeInvalidJob)
			}
			if got := len(src.requests()); got != before {
				t.Fatalf("the source saw %d requests for an invalid copy", got-before)
			}
		})
	}
}

// TestImageCopyIndexMustListManifest: the pulled index blob must list the
// copy's ManifestDigest for the copy's platform, before the manifest is
// pulled; otherwise image.manifest_invalid, and no blob of the named
// manifest moves.
func TestImageCopyIndexMustListManifest(t *testing.T) {
	for _, c := range []struct {
		name      string
		platforms []string
	}{
		{"another platform's manifest", []string{"linux/amd64", "linux/arm64"}},
		{"platform not in the index", []string{"linux/amd64"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			src, srv := newRecordingSource(t)
			l := newImageLayout(t, c.platforms...)
			amd := l.fix.Platforms[0]
			// An arm64 copy that names the amd64 manifest and config.
			job := imageCopy(t, src, srv, "job-img", l, 0)
			job.Package.Platform, job.Image.Platform = "linux/arm64", "linux/arm64"
			e := newImageEnv(t)
			led := e.ledger(t)
			in := e.installer(t, led, func(context.Context, Record, transfer.ImageCopy, func(string)) error { return nil }, nil)
			in.Apply(docOf(job))
			if r := waitPhase(t, in, "job-img", transfer.PhaseFailed); r.ErrorCode != ociimage.CodeManifestInvalid {
				t.Fatalf("code = %q, want %s", r.ErrorCode, ociimage.CodeManifestInvalid)
			}
			named := []string{"blobs/sha256/" + amd.ManifestHex, "blobs/sha256/" + amd.ConfigHex, "blobs/sha256/" + amd.LayerHex}
			for _, i := range src.requests() {
				if slices.Contains(named, l.files[i].rel) {
					t.Errorf("a blob of the unlisted manifest was pulled: %s", l.files[i].rel)
				}
			}
			if exists(e.final()) || len(led.Records()) != 0 {
				t.Fatal("a copy with an unlisted manifest was installed")
			}
		})
	}
}

// TestImageCopyManifestBlobChecks: a layer of the manifest that is not a
// file of the package is image.blob_missing; a blob whose package size is
// not the manifest's is image.manifest_invalid. Neither is pulled.
func TestImageCopyManifestBlobChecks(t *testing.T) {
	for _, c := range []struct {
		name   string
		mutate func(t *testing.T, src *recordingSource, job transfer.CopyJob, l imageLayout) transfer.CopyJob
		want   string
	}{
		{"layer not in the package", func(t *testing.T, src *recordingSource, job transfer.CopyJob, l imageLayout) transfer.CopyJob {
			return withoutFile(t, src, job, l, "blobs/sha256/"+l.fix.Platforms[1].LayerHex)
		}, ociimage.CodeBlobMissing},
		{"layer size differs from the manifest", func(_ *testing.T, _ *recordingSource, job transfer.CopyJob, l imageLayout) transfer.CopyJob {
			job.Package.Files = slices.Clone(job.Package.Files)
			for i, f := range job.Package.Files {
				if f.RelPath == "blobs/sha256/"+l.fix.Platforms[1].LayerHex {
					job.Package.Files[i].Size++
				}
			}
			return job
		}, ociimage.CodeManifestInvalid},
	} {
		t.Run(c.name, func(t *testing.T) {
			src, srv := newRecordingSource(t)
			l := newImageLayout(t, "linux/amd64", "linux/arm64")
			job := c.mutate(t, src, imageCopy(t, src, srv, "job-img", l, 1), l)
			e := newImageEnv(t)
			led := e.ledger(t)
			in := e.installer(t, led, func(context.Context, Record, transfer.ImageCopy, func(string)) error { return nil }, nil)
			in.Apply(docOf(job))
			if r := waitPhase(t, in, "job-img", transfer.PhaseFailed); r.ErrorCode != c.want {
				t.Fatalf("code = %q, want %s", r.ErrorCode, c.want)
			}
			for _, i := range src.requests() {
				if job.Package.Files[i].RelPath == "blobs/sha256/"+l.fix.Platforms[1].LayerHex {
					t.Fatal("the refused layer was pulled")
				}
			}
			if exists(e.final()) || len(led.Records()) != 0 || exists(filepath.Join(e.images, stagingDir, "job-img")) {
				t.Fatal("a refused manifest left an install or staging behind")
			}
		})
	}
}

// TestImageCopyLeftDocumentDuringHandOverRemovesImage: a job that leaves the
// document while its hand-over runs has its committed image removed, files
// and record: no later run would hand it over, and no image store knows it.
func TestImageCopyLeftDocumentDuringHandOverRemovesImage(t *testing.T) {
	src, srv := newRecordingSource(t)
	l := newImageLayout(t, "linux/amd64")
	job := imageCopy(t, src, srv, "job-img", l, 0)
	e := newImageEnv(t)
	led := e.ledger(t)
	entered := make(chan struct{}, 1)
	in := e.installer(t, led, func(ctx context.Context, _ Record, _ transfer.ImageCopy, _ func(string)) error {
		entered <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}, nil)
	in.Apply(docOf(job))
	<-entered
	if _, ok := led.Committed("job-img"); !ok || !exists(e.final()) {
		t.Fatal("the image was not installed before its hand-over")
	}
	in.Apply(docOf())
	waitFor(t, "the image removal", func() bool {
		_, ok := led.Committed("job-img")
		return !ok && !exists(e.final())
	})
	if exists(filepath.Join(e.images, testImageName)) {
		t.Fatal("the removal left the image's name directory behind")
	}
}

// TestImageResumedHandOverReservesImportSpace: a hand-over resumed after a
// restart holds the import's unpacked estimate as the first run does, and
// releases it when it ends; without the space it fails install.no_space and
// removes the image, so no record is stranded.
func TestImageResumedHandOverReservesImportSpace(t *testing.T) {
	// stopMidHandOver installs the copy and stops the installer while its
	// hand-over runs, leaving the committed record.
	stopMidHandOver := func(t *testing.T) (imageEnv, transfer.CopyJob) {
		t.Helper()
		src, srv := newRecordingSource(t)
		l := newImageLayout(t, "linux/amd64")
		job := imageCopy(t, src, srv, "job-img", l, 0)
		e := newImageEnv(t)
		entered := make(chan struct{}, 1)
		in := e.installer(t, e.ledger(t), func(ctx context.Context, _ Record, _ transfer.ImageCopy, _ func(string)) error {
			entered <- struct{}{}
			<-ctx.Done()
			return ctx.Err()
		}, nil)
		in.Apply(docOf(job))
		<-entered
		in.Close()
		return e, job
	}
	withFree := func(free uint64) func(*Options) {
		return func(o *Options) {
			o.Reservations = diskspace.NewReservations(func(string) (uint64, error) { return free, nil }, func(string) string { return "vol" })
		}
	}

	t.Run("holds the space", func(t *testing.T) {
		e, job := stopMidHandOver(t)
		// 2 GiB free: a 0-byte probe fits (1 GiB margin) unless the import
		// holds its padded estimate (at least 1 GiB more).
		mutate := withFree(2 << 30)
		var opts Options
		mutate(&opts)
		entered, release := make(chan struct{}, 1), make(chan struct{})
		in := e.installer(t, e.ledger(t), func(ctx context.Context, _ Record, _ transfer.ImageCopy, _ func(string)) error {
			entered <- struct{}{}
			select {
			case <-release:
				return nil
			case <-ctx.Done(): // a failed test closes the installer
				return ctx.Err()
			}
		}, func(o *Options) { o.Reservations = opts.Reservations })
		in.Apply(docOf(job))
		<-entered
		if err := opts.Reservations.Reserve("probe", e.images, 0); err == nil {
			t.Fatal("the resumed hand-over holds no space for its import")
		}
		close(release)
		waitPhase(t, in, "job-img", transfer.PhaseDone)
		waitFor(t, "the import reservation's release", func() bool {
			return opts.Reservations.Reserve("probe", e.images, 0) == nil
		})
	})
	t.Run("no space removes the image", func(t *testing.T) {
		e, job := stopMidHandOver(t)
		led := e.ledger(t)
		var called atomic.Bool
		in := e.installer(t, led, func(context.Context, Record, transfer.ImageCopy, func(string)) error {
			called.Store(true)
			return nil
		}, withFree(1<<10))
		in.Apply(docOf(job))
		if r := waitPhase(t, in, "job-img", transfer.PhaseFailed); r.ErrorCode != CodeNoSpace {
			t.Fatalf("code = %q, want %s", r.ErrorCode, CodeNoSpace)
		}
		if called.Load() {
			t.Fatal("the hand-over ran without its space")
		}
		if _, ok := led.Committed("job-img"); ok || exists(e.final()) {
			t.Fatal("a refused resume left the image behind")
		}
	})
	// The restart came after the import: the store holds the image, the
	// hand-over only adopts it, and a full disk must not destroy it.
	t.Run("a held image needs no space and stays", func(t *testing.T) {
		e, job := stopMidHandOver(t)
		led := e.ledger(t)
		var called atomic.Bool
		in := e.installer(t, led, func(context.Context, Record, transfer.ImageCopy, func(string)) error {
			called.Store(true)
			return nil
		}, func(o *Options) {
			withFree(1 << 10)(o)
			o.ImageHeld = func(jobID string) bool { return jobID == "job-img" }
		})
		in.Apply(docOf(job))
		waitPhase(t, in, "job-img", transfer.PhaseDone)
		if !called.Load() {
			t.Fatal("the hand-over did not run")
		}
		if _, ok := led.Committed("job-img"); !ok || !exists(e.final()) {
			t.Fatal("a held image was removed")
		}
	})
}

// TestValidateImageFields: the ledger keeps only well-formed image records:
// native, named by name and version, layout files whose blobs carry their
// checksum as name, and none of the fields other kinds use.
func TestValidateImageFields(t *testing.T) {
	blob := []byte("layer")
	good := func() Record {
		return Record{JobID: "j", Kind: pkgfmt.KindImage, Name: "img", Version: "v1", Files: []RecordFile{
			{RelPath: "oci-layout", Size: 1, SHA256: sha([]byte("x"))},
			{RelPath: "index.json", Size: 1, SHA256: sha([]byte("y"))},
			{RelPath: "blobs/sha256/" + sha(blob), Size: int64(len(blob)), SHA256: sha(blob)},
		}}
	}
	if err := validateImageFields(good()); err != nil {
		t.Fatalf("a well-formed image record is refused: %v", err)
	}
	other := good()
	other.Kind, other.Category = pkgfmt.KindModel, "chat"
	if err := validateImageFields(other); err != nil {
		t.Fatalf("a model record is checked as an image: %v", err)
	}
	for _, c := range []struct {
		name   string
		mutate func(r *Record)
	}{
		{"WSL target", func(r *Record) { r.Target = "wsl:Ubuntu" }},
		{"category", func(r *Record) { r.Category = "chat" }},
		{"variant", func(r *Record) { r.Variant = "cuda" }},
		{"descriptor", func(r *Record) { r.Descriptor = &pkgfmt.Descriptor{} }},
		{"pending phase", func(r *Record) { r.Phase = PhaseScripting }},
		{"snapshot", func(r *Record) { r.SnapshotDigest = strings.Repeat("a", 64) }},
		{"shared", func(r *Record) { r.Shared = true }},
		{"as dependency", func(r *Record) { r.AsDependency = true }},
		{"dependencies", func(r *Record) { r.Dependencies = []DependencyRef{{Kind: "binary", Name: "x"}} }},
		{"file outside the layout", func(r *Record) { r.Files[0].RelPath = "manifest.json" }},
		{"blob checksum is not its name", func(r *Record) { r.Files[2].SHA256 = strings.Repeat("0", 64) }},
		{"linked file", func(r *Record) { r.Files[2].Linked = true }},
	} {
		r := good()
		c.mutate(&r)
		if err := validateImageFields(r); !errors.Is(err, ErrLedgerRecordInvalid) {
			t.Errorf("%s: err = %v, want ErrLedgerRecordInvalid", c.name, err)
		}
	}
	// The ledger refuses such a record at Begin, and accepts the good one
	// only at <images>/<name>/<version>.
	e := newImageEnv(t)
	led := e.ledger(t)
	bad := good()
	bad.Path, bad.Category = filepath.Join(e.images, "img", "v1"), "chat"
	if err := led.Begin(bad); err == nil {
		t.Fatal("the ledger began a malformed image record")
	}
	deep := good()
	deep.Path = filepath.Join(e.images, "img", "v1", "extra")
	if err := led.Begin(deep); err == nil {
		t.Fatal("the ledger began an image record off the <name>/<version> shape")
	}
	ok := good()
	ok.Path = filepath.Join(e.images, "img", "v1")
	if err := led.Begin(ok); err != nil {
		t.Fatalf("the ledger refused a well-formed image record: %v", err)
	}
}

// TestImageRecopyReplacesOnlyAGoneRecord: a new copy of an installed image
// package replaces the earlier job's record and layout only when the image
// store no longer holds that job's image (ImageHeld false) and the document
// does not name the earlier job; otherwise it fails install.target_exists
// and the record stays, as without ImageHeld.
func TestImageRecopyReplacesOnlyAGoneRecord(t *testing.T) {
	never := func(string) bool { return false }
	cases := []struct {
		name     string
		held     func(string) bool
		keepA    bool // the document still names job-a
		replaced bool
	}{
		{"without ImageHeld", nil, false, false},
		{"image held", func(string) bool { return true }, false, false},
		{"earlier job named by the document", never, true, false},
		{"image gone", never, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src, srv := newRecordingSource(t)
			l := newImageLayout(t, "linux/amd64")
			a, b := imageCopy(t, src, srv, "job-a", l, 0), imageCopy(t, src, srv, "job-b", l, 0)
			e := newImageEnv(t)
			led := e.ledger(t)
			var hooks hookLog
			in := e.installer(t, led, func(_ context.Context, rec Record, img transfer.ImageCopy, _ func(string)) error {
				hooks.add(rec, img)
				return nil
			}, func(o *Options) { o.ImageHeld = c.held })
			in.Apply(docOf(a))
			waitPhase(t, in, "job-a", transfer.PhaseDone)

			doc := docOf(b)
			if c.keepA {
				doc = docOf(a, b)
			}
			in.Apply(doc)
			if !c.replaced {
				if r := waitPhase(t, in, "job-b", transfer.PhaseFailed); r.ErrorCode != CodeTargetExists {
					t.Fatalf("code = %q, want %q", r.ErrorCode, CodeTargetExists)
				}
				if rec, ok := led.Committed("job-a"); !ok || rec.Path != e.final() {
					t.Fatalf("the earlier record was not kept: %+v, %v", rec, ok)
				}
				return
			}
			if r := waitPhase(t, in, "job-b", transfer.PhaseDone); r.Result == nil || r.Result.Path != e.final() {
				t.Fatalf("recopy = %+v", r)
			}
			if _, ok := led.Committed("job-a"); ok {
				t.Fatal("the earlier record is still committed")
			}
			if rec, ok := led.Committed("job-b"); !ok || rec.Path != e.final() {
				t.Fatalf("new record = %+v, %v", rec, ok)
			}
			if calls := hooks.list(); len(calls) != 2 || calls[1].rec.JobID != "job-b" {
				t.Fatalf("OnInstalled calls = %+v", calls)
			}
		})
	}
}
