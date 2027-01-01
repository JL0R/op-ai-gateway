package images

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/install"
	"op-ai-server-agent/internal/ociimage"
	"op-ai-server-agent/internal/ociimage/ocitest"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const recopySecret = "recopy-secret"

// layoutSource serves one image layout to every copy job as a storage
// server's copy listener does: GET /v1/copies/<job>/files/<index> with the
// job's bearer secret, the files in rel_path order.
type layoutSource struct {
	files []transfer.FileSpec
	data  [][]byte
}

func (s *layoutSource) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/copies/"), "/")
	if r.Header.Get("Authorization") != "Bearer "+recopySecret || len(parts) != 3 || parts[1] != "files" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	i, err := strconv.Atoi(parts[2])
	if err != nil || i < 0 || i >= len(s.data) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(s.data[i]))
}

// recopyEnv is a real installer and a real image store over one images
// root, with Docker faked: the installer hands each image record to the
// store, as the agent wires them (OnInstalled, ImageHeld, Remove).
type recopyEnv struct {
	ts   testStore
	d    *fakeDocker
	led  *install.Ledger
	in   *install.Installer
	src  *layoutSource
	host string
	port int
	img  ociimage.Image
}

func newRecopyEnv(t *testing.T) *recopyEnv {
	t.Helper()
	c := &calls{}
	d := newFakeDocker(c, false)
	ts := newTestStore(t, d, nil, c)
	e := &recopyEnv{ts: ts, d: d, src: &layoutSource{}}

	// The storage server's copy of the package: a canonical layout.
	srcDir := t.TempDir()
	root, err := os.OpenRoot(srcDir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	e.img, err = ociimage.ReadArchive(t.Context(), bytes.NewReader(ocitest.Image(t, "linux/amd64").BuildxTar()), root, "layout", ociimage.DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	layout := filepath.Join(srcDir, "layout")
	var rels []string
	if err := filepath.WalkDir(layout, func(p string, de os.DirEntry, err error) error {
		if err != nil || de.IsDir() {
			return err
		}
		rel, err := filepath.Rel(layout, p)
		rels = append(rels, filepath.ToSlash(rel))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	slices.Sort(rels)
	for _, rel := range rels {
		b, err := os.ReadFile(filepath.Join(layout, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(b)
		e.src.files = append(e.src.files, transfer.FileSpec{RelPath: rel, Size: int64(len(b)), SHA256: hex.EncodeToString(sum[:])})
		e.src.data = append(e.src.data, b)
	}
	srv := httptest.NewServer(e.src)
	t.Cleanup(srv.Close)
	h, p, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	e.host = h
	if e.port, err = strconv.Atoi(p); err != nil {
		t.Fatal(err)
	}

	e.led = install.OpenLedger(filepath.Join(t.TempDir(), "ledger.json"), install.LedgerDirs{Images: ts.opts.Dir}, t.Logf)
	e.in, err = install.New(install.Options{
		ImagesDir: ts.opts.Dir, Ledger: e.led, ImageHeld: ts.HoldsJob,
		OnInstalled: func(ctx context.Context, rec install.Record, img transfer.ImageCopy, phase func(string)) error {
			return ts.Import(ctx, Request{JobID: rec.JobID, Name: rec.Name, Version: rec.Version, Path: rec.Path, Image: img}, phase)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.in.Close)
	return e
}

// copyJob is the copy job id of the layout's linux/amd64 platform.
func (e *recopyEnv) copyJob(id string) transfer.CopyJob {
	p := e.img.Platforms[0]
	return transfer.CopyJob{
		JobID: id,
		Package: transfer.PackageSpec{
			ID: "pkg-img", Kind: pkgfmt.KindImage, Name: "agent-codex", Version: "1.0.0", Platform: "linux/amd64",
			ArchiveFormat: pkgfmt.FormatOCI, Files: e.src.files,
		},
		Source: transfer.SourceEndpoint{Host: e.host, Port: e.port},
		Secret: recopySecret,
		Image: &transfer.ImageCopy{
			IndexDigest: e.img.IndexDigest, Platform: "linux/amd64", ManifestDigest: p.Manifest.Digest,
			ConfigDigest: p.Config.Digest, Bytes: p.Bytes(),
		},
	}
}

// apply hands the installer a document naming exactly job and waits for
// its terminal report.
func (e *recopyEnv) apply(t *testing.T, job transfer.CopyJob) transfer.JobReport {
	t.Helper()
	e.in.Apply(transfer.Document{ETag: job.JobID, Target: &transfer.TargetSection{Copies: []transfer.CopyJob{job}}})
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, r := range e.in.Report().Jobs {
			if r.JobID == job.JobID && (r.Phase == transfer.PhaseDone || r.Phase == transfer.PhaseFailed) {
				return r
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("job %s did not finish", job.JobID)
	return transfer.JobReport{}
}

func (e *recopyEnv) state(t *testing.T) string {
	t.Helper()
	ref := ociimage.ImageRef("agent-codex", e.img.IndexDigest)
	st := e.ts.Status([]string{ref})
	if len(st) != 1 {
		t.Fatalf("status = %+v", st)
	}
	return st[0].State
}

// TestRecopyReplacesARecordWhoseImageIsGone: Docker pruned a delivered
// image, so the store reads it missing while its install record and layout
// stay. A second copy of the same package removes the old record and
// layout and installs afresh; its import makes the image present again.
// A copy while the image is present is refused install.target_exists, as
// before, and keeps the record.
func TestRecopyReplacesARecordWhoseImageIsGone(t *testing.T) {
	e := newRecopyEnv(t)
	if r := e.apply(t, e.copyJob("job-a")); r.Phase != transfer.PhaseDone {
		t.Fatalf("first copy = %+v", r)
	}
	if got := e.state(t); got != StatePresent || !e.ts.HoldsJob("job-a") {
		t.Fatalf("after the first copy: %s, holds %v", got, e.ts.HoldsJob("job-a"))
	}
	final := filepath.Join(e.ts.opts.Dir, "agent-codex", "1.0.0")

	// A copy while the image is present is refused, the record kept.
	if r := e.apply(t, e.copyJob("job-p")); r.Phase != transfer.PhaseFailed || r.ErrorCode != install.CodeTargetExists {
		t.Fatalf("copy over a present image = %s %s, want failed %s", r.Phase, r.ErrorCode, install.CodeTargetExists)
	}
	if _, ok := e.led.Committed("job-a"); !ok {
		t.Fatal("the refused copy removed the present image's record")
	}

	// Docker prunes the image; the store finds it missing.
	id := e.img.Platforms[0].Config.Digest
	e.d.with(func() { e.d.prune(id) })
	e.ts.Reverify(t.Context())
	if got := e.state(t); got != StateMissing {
		t.Fatalf("after the prune: %s", got)
	}
	// Mark the old layout: a fresh install writes the file anew.
	marked := filepath.Join(final, "oci-layout")
	if err := os.WriteFile(marked, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}

	r := e.apply(t, e.copyJob("job-b"))
	if r.Phase != transfer.PhaseDone || r.Result == nil || r.Result.Path != final {
		t.Fatalf("recopy = %+v", r)
	}
	if _, ok := e.led.Committed("job-a"); ok {
		t.Fatal("the old record is still committed")
	}
	if rec, ok := e.led.Committed("job-b"); !ok || rec.Path != final {
		t.Fatalf("new record = %+v, %v", rec, ok)
	}
	if b, err := os.ReadFile(marked); err != nil || string(b) == "stale" {
		t.Fatalf("the old layout was not replaced: %q, %v", b, err)
	}
	if got := e.state(t); got != StatePresent || !e.d.has(id) || !e.ts.HoldsJob("job-b") {
		t.Fatalf("after the recopy: %s, docker has %v, holds %v", got, e.d.has(id), e.ts.HoldsJob("job-b"))
	}
}
