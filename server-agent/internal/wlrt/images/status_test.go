package images

import (
	"context"
	"encoding/json"
	"errors"
	"op-ai-server-agent/internal/ociimage"
	"op-ai-server-agent/internal/ociimage/ocitest"
	"op-ai-server-agent/internal/sample"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestReverifyMarksPrunedMissing(t *testing.T) {
	c := &calls{}
	d := newFakeDocker(c, false)
	ts := newTestStore(t, d, nil, c)
	r := ts.stage(t, ocitest.LoadableImage(t, "linux/amd64"), "job-1", "agent-codex", "1.2.0", "linux/amd64")
	ts.mustImport(t, r)
	d.with(func() { d.prune(r.Image.ConfigDigest) })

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
	d.with(func() { d.ids[r.Image.ConfigDigest] = true })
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
	ts.mustImport(t, r)
	d.with(func() { d.containerd = true })
	ts.Reverify(t.Context())
	if st := ts.Status([]string{refOf(r)}); st[0].State != StateMissing {
		t.Errorf("Status = %+v", st)
	}
	if ts.StoreKind() != "containerd" {
		t.Errorf("StoreKind = %q", ts.StoreKind())
	}
}

// TestReverifyConcurrentWithImport (fix round 1, points 4 and 14): Reverify
// and Status run while the image flips between pruned and present and
// Imports adopt new jobs or load again; go test -race checks the shared
// entries.
func TestReverifyConcurrentWithImport(t *testing.T) {
	c := &calls{}
	d := newFakeDocker(c, false)
	ts := newTestStore(t, d, nil, c)
	r := ts.stage(t, ocitest.LoadableImage(t, "linux/amd64"), "job-0", "agent-codex", "1.2.0", "linux/amd64")
	ts.mustImport(t, r)
	const rounds = 200
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for range rounds {
			ts.Reverify(t.Context())
			_ = ts.Status([]string{refOf(r)})
			_, _ = ts.DockerImage(refOf(r))
		}
	}()
	go func() {
		defer wg.Done()
		for i := range rounds {
			d.with(func() {
				if i%2 == 0 {
					delete(d.ids, r.Image.ConfigDigest)
				} else {
					d.ids[r.Image.ConfigDigest] = true
				}
			})
		}
	}()
	go func() {
		defer wg.Done()
		for i := range rounds {
			ri := r
			ri.JobID = "job-" + strconv.Itoa(i)
			_ = ts.Import(t.Context(), ri, noPhase)
		}
	}()
	wg.Wait()
	d.with(func() { d.ids[r.Image.ConfigDigest] = true })
	ts.Reverify(t.Context())
	if st := ts.Status([]string{refOf(r)}); st[0].State != StatePresent {
		t.Errorf("Status = %+v", st)
	}
}

// TestNewSetsAnUnusableIndexAside (fix round 1, point 11): an index that
// cannot be decoded, or that holds a malformed entry, is moved to
// <path>.corrupt-<unix> before the store goes on, so no write overwrites it.
func TestNewSetsAnUnusableIndexAside(t *testing.T) {
	t.Run("undecodable", func(t *testing.T) {
		dir := t.TempDir()
		idx := filepath.Join(dir, "server-agent-images.json")
		if err := os.WriteFile(idx, []byte("{not json"), 0o600); err != nil {
			t.Fatal(err)
		}
		s, err := New(t.Context(), Options{Dir: dir, IndexPath: idx, Now: func() time.Time { return fixedNow }})
		if err != nil {
			t.Fatal(err)
		}
		if got := s.Status([]string{"op-images.invalid/a@sha256:" + strings.Repeat("1", 64)}); got[0].State != StateMissing {
			t.Errorf("Status = %+v", got)
		}
		aside := idx + ".corrupt-" + strconv.FormatInt(fixedNow.Unix(), 10)
		if b, err := os.ReadFile(aside); err != nil || string(b) != "{not json" {
			t.Errorf("set aside: %q %v", b, err)
		}
		if _, err := os.Stat(idx); !os.IsNotExist(err) {
			t.Errorf("the unusable index is still in place: %v", err)
		}
	})
	t.Run("malformed entry", func(t *testing.T) {
		c := &calls{}
		ts := newTestStore(t, newFakeDocker(c, false), nil, c)
		r := ts.stage(t, ocitest.LoadableImage(t, "linux/amd64"), "job-1", "agent-codex", "1.2.0", "linux/amd64")
		ts.mustImport(t, r)
		b, err := os.ReadFile(ts.opts.IndexPath)
		if err != nil {
			t.Fatal(err)
		}
		var f indexFile
		if err := json.Unmarshal(b, &f); err != nil {
			t.Fatal(err)
		}
		bad := f.Entries[0]
		bad.Ref, bad.Name = "op-images.invalid/other@sha256:"+strings.Repeat("2", 64), "mismatching-name"
		f.Entries = append(f.Entries, bad)
		b, _ = json.Marshal(f)
		if err := os.WriteFile(ts.opts.IndexPath, b, 0o600); err != nil {
			t.Fatal(err)
		}
		s := ts.reopen(t)
		if s.entry(refOf(r)) == nil {
			t.Error("the well-formed entry was dropped")
		}
		matches, _ := filepath.Glob(ts.opts.IndexPath + ".corrupt-*")
		if len(matches) != 1 {
			t.Errorf("set-aside copies %v", matches)
		}
		// The kept entry is written back at once: a restart before the
		// next Import or Collect still knows it.
		b, err = os.ReadFile(ts.opts.IndexPath)
		if err != nil {
			t.Fatalf("no index after the set-aside: %v", err)
		}
		f = indexFile{}
		if err := json.Unmarshal(b, &f); err != nil || len(f.Entries) != 1 || f.Entries[0].Ref != refOf(r) {
			t.Fatalf("index after the set-aside %s, %v; want only the well-formed entry", b, err)
		}
		if s := ts.reopen(t); s.entry(refOf(r)) == nil {
			t.Error("a second restart lost the kept entry")
		}
		if matches, _ := filepath.Glob(ts.opts.IndexPath + ".corrupt-*"); len(matches) != 1 {
			t.Errorf("set-aside copies after the second restart %v", matches)
		}
	})
	if _, err := New(t.Context(), Options{IndexPath: "x"}); err == nil {
		t.Error("New without Dir must fail")
	}
}

// TestVMPreparedAndJobs: VMPrepared answers for an entry whose image the VM
// prepared (Docker's state does not matter to a VM), never for one without
// the VM or an unknown reference; Jobs lists the jobs whose records the
// entries hold.
func TestVMPreparedAndJobs(t *testing.T) {
	c := &calls{}
	d := newFakeDocker(c, false)
	ts := newTestStore(t, d, &fakeVM{calls: c}, c)
	r := ts.stage(t, ocitest.LoadableImage(t, "linux/amd64"), "job-2", "agent-codex", "1.2.0", "linux/amd64")
	if ts.VMPrepared(refOf(r)) {
		t.Fatal("VMPrepared before the import")
	}
	ts.mustImport(t, r)
	r.JobID = "job-1"
	ts.mustImport(t, r)
	if !ts.VMPrepared(refOf(r)) {
		t.Fatal("VMPrepared false for a prepared image")
	}
	d.with(func() { d.prune(r.Image.ConfigDigest) })
	ts.Reverify(t.Context())
	if !ts.VMPrepared(refOf(r)) {
		t.Error("a Docker prune made the VM image undelivered")
	}
	if ts.VMPrepared(ociimage.ImageRef("zz-other", "sha256:"+strings.Repeat("0", 64))) {
		t.Error("VMPrepared for an unknown reference")
	}
	if got := ts.Jobs(); !slices.Equal(got, []string{"job-1", "job-2"}) {
		t.Errorf("Jobs = %v", got)
	}

	dockerOnly := newTestStore(t, newFakeDocker(c, false), nil, c)
	r2 := dockerOnly.stage(t, ocitest.LoadableImage(t, "linux/amd64"), "job-3", "agent-codex", "1.2.0", "linux/amd64")
	dockerOnly.mustImport(t, r2)
	if dockerOnly.VMPrepared(refOf(r2)) {
		t.Error("VMPrepared without a VM backend")
	}
}

// TestReverifyRecordsDockerRootDir: the daemon's data root is what the
// last Info reported, "" without Docker.
func TestReverifyRecordsDockerRootDir(t *testing.T) {
	c := &calls{}
	ts := newTestStore(t, newFakeDocker(c, false), nil, c)
	if got := ts.DockerRootDir(); got != "/var/lib/docker" {
		t.Errorf("DockerRootDir = %q", got)
	}
	if got := newTestStore(t, nil, &fakeVM{calls: c}, c).DockerRootDir(); got != "" {
		t.Errorf("DockerRootDir without Docker = %q", got)
	}
}

// TestHoldsJob: the store holds a delivered job's image while the entry that
// names the job reads present, or an import in flight names it; an entry
// found missing, a failed last import and a job no entry names do not.
func TestHoldsJob(t *testing.T) {
	c := &calls{}
	d := newFakeDocker(c, false)
	ts := newTestStore(t, d, nil, c)
	r := ts.stage(t, ocitest.LoadableImage(t, "linux/amd64"), "job-1", "agent-codex", "1.2.0", "linux/amd64")
	ts.mustImport(t, r)
	if !ts.HoldsJob("job-1") || ts.HoldsJob("job-other") {
		t.Fatalf("present: holds job-1 %v, job-other %v", ts.HoldsJob("job-1"), ts.HoldsJob("job-other"))
	}

	// The last import of the reference failed.
	ts.mu.Lock()
	ts.failed[refOf(r)] = CodeImportFailed
	ts.mu.Unlock()
	if ts.HoldsJob("job-1") {
		t.Fatal("holds a job whose reference's last import failed")
	}
	ts.mu.Lock()
	delete(ts.failed, refOf(r))
	ts.mu.Unlock()

	// Docker pruned the image.
	d.with(func() { d.prune(r.Image.ConfigDigest) })
	ts.Reverify(t.Context())
	if ts.HoldsJob("job-1") {
		t.Fatal("holds a job whose image was pruned")
	}

	// A new import of the reference is in flight: it names both jobs.
	d.with(func() { d.block = true })
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	r2 := r
	r2.JobID = "job-2"
	go func() { done <- ts.Import(ctx, r2, noPhase) }()
	deadline := time.Now().Add(5 * time.Second)
	for ts.Status([]string{refOf(r)})[0].State != StateImporting {
		if time.Now().After(deadline) {
			t.Fatal("the import never started")
		}
		time.Sleep(time.Millisecond)
	}
	if !ts.HoldsJob("job-1") || !ts.HoldsJob("job-2") {
		t.Fatalf("in flight: holds job-1 %v, job-2 %v", ts.HoldsJob("job-1"), ts.HoldsJob("job-2"))
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled import: %v", err)
	}
	if ts.HoldsJob("job-1") || ts.HoldsJob("job-2") {
		t.Fatal("holds a job after the import was cancelled and the image is still missing")
	}
}

// TestReverifyVMLayoutLossReadsMissing: an entry the VM prepared needs its staged
// layout. A lost layer file (or index.json) reads missing, with and without Docker,
// and the entry reads present again once the file is back; an entry no VM
// prepared does not care about the layout.
func TestReverifyVMLayoutLossReadsMissing(t *testing.T) {
	for _, withDocker := range []bool{false, true} {
		t.Run("docker="+strconv.FormatBool(withDocker), func(t *testing.T) {
			c := &calls{}
			var d Docker
			if withDocker {
				d = newFakeDocker(c, false)
			}
			ts := newTestStore(t, d, &fakeVM{calls: c}, c)
			r := ts.stage(t, ocitest.LoadableImage(t, "linux/amd64"), "job-1", "agent-codex", "1.2.0", "linux/amd64")
			ts.mustImport(t, r)
			ts.Reverify(t.Context())
			state := func() string { return ts.Status([]string{refOf(r)})[0].State }
			if got := state(); got != StatePresent {
				t.Fatalf("intact layout: state = %s", got)
			}
			layout := filepath.Join(ts.opts.Dir, "agent-codex", "1.2.0")
			for _, victim := range []string{
				filepath.Join("blobs", "sha256", strings.TrimPrefix(r.Image.ConfigDigest, "sha256:")),
				"index.json",
			} {
				path := filepath.Join(layout, victim)
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				ts.Reverify(t.Context())
				if got := state(); got != StateMissing {
					t.Errorf("%s lost: state = %s, want missing", victim, got)
				}
				if err := os.WriteFile(path, raw, 0o644); err != nil {
					t.Fatal(err)
				}
				ts.Reverify(t.Context())
				if got := state(); got != StatePresent {
					t.Errorf("%s back: state = %s, want present", victim, got)
				}
			}
		})
	}

	t.Run("docker only ignores the layout", func(t *testing.T) {
		c := &calls{}
		ts := newTestStore(t, newFakeDocker(c, false), nil, c)
		r := ts.stage(t, ocitest.LoadableImage(t, "linux/amd64"), "job-1", "agent-codex", "1.2.0", "linux/amd64")
		ts.mustImport(t, r)
		if err := os.Remove(filepath.Join(ts.opts.Dir, "agent-codex", "1.2.0", "index.json")); err != nil {
			t.Fatal(err)
		}
		ts.Reverify(t.Context())
		if got := ts.Status([]string{refOf(r)})[0].State; got != StatePresent {
			t.Errorf("state = %s, want present", got)
		}
	})
}
