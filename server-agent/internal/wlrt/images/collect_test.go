package images

import (
	"context"
	"errors"
	"log/slog"
	"op-ai-server-agent/internal/ociimage/ocitest"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestCollectKeepsHeldAndUsed(t *testing.T) {
	c := &calls{}
	d := newFakeDocker(c, false)
	vm := &fakeVM{calls: c}
	ts := newTestStore(t, d, vm, c)
	var reqs []Request
	for i, name := range []string{"agent-a", "agent-b", "agent-c"} {
		r := ts.stage(t, ocitest.LoadableImageTitled(t, name, "linux/amd64", "linux/arm64"), "job-"+name, name, "1.0."+string(rune('0'+i)), "linux/amd64")
		ts.mustImport(t, r)
		reqs = append(reqs, r)
	}
	// An image the store did not import.
	d.with(func() { d.ids["sha256:foreign"] = true })
	c.reset()

	keep := []string{refOf(reqs[0]), refOf(reqs[1])}
	ts.Collect(t.Context(), keep)
	third := reqs[2]
	want := []string{"docker.remove " + tagOf(third), "vm.remove " + refOf(third), "remove job-agent-c"}
	if got := c.changes(); !slices.Equal(got, want) {
		t.Errorf("calls %v, want %v", got, want)
	}
	if d.has(third.Image.ConfigDigest) {
		t.Error("the collected image is still in Docker")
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
		c.reset()
		d.with(func() { d.used[reqs[1].Image.ConfigDigest] = true })
		ts.Collect(t.Context(), keep[:1])
		if got := c.changes(); !slices.Equal(got, []string{"docker.remove " + tagOf(reqs[1])}) {
			t.Errorf("calls %v", got)
		}
		if ts.entry(refOf(reqs[1])) == nil || !d.has(reqs[1].Image.ConfigDigest) {
			t.Fatal("an image in use was dropped")
		}
		if !d.has("sha256:foreign") {
			t.Error("a foreign image was removed")
		}
	})
	t.Run("vm in use keeps the entry", func(t *testing.T) {
		c.reset()
		d.with(func() { delete(d.used, reqs[1].Image.ConfigDigest) })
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

// TestCollectSharedImageID (fix round 1, point 2): two references whose
// images share one ID both collect: the first removal only untags, the
// second deletes the image. Nothing is forced.
func TestCollectSharedImageID(t *testing.T) {
	for _, containerd := range []bool{false, true} {
		t.Run(map[bool]string{false: "classic", true: "containerd"}[containerd], func(t *testing.T) {
			c := &calls{}
			d := newFakeDocker(c, containerd)
			ts := newTestStore(t, d, nil, c)
			f := ocitest.LoadableImage(t, "linux/amd64")
			a := ts.stage(t, f, "job-a", "agent-a", "1.0.0", "linux/amd64")
			b := ts.stage(t, f, "job-b", "agent-b", "1.0.0", "linux/amd64")
			ts.mustImport(t, a)
			ts.mustImport(t, b)
			idA, _ := ts.DockerImage(refOf(a))
			idB, _ := ts.DockerImage(refOf(b))
			if idA != idB || refOf(a) == refOf(b) {
				t.Fatalf("the fixture does not share an ID: %s %s", idA, idB)
			}
			ts.Collect(t.Context(), nil)
			if ts.entry(refOf(a)) != nil || ts.entry(refOf(b)) != nil {
				t.Errorf("calls %v: an entry was kept", c.changes())
			}
			if d.has(idA) {
				t.Error("the shared image is still there")
			}
			if c.count("remove job-") != 2 {
				t.Errorf("calls %v", c.changes())
			}
		})
	}
}

// TestCollectKeepsForeignTag (fix round 1, point 2): a classic-store image
// whose config equals an image a user pulled only loses the agent's tag.
func TestCollectKeepsForeignTag(t *testing.T) {
	c := &calls{}
	d := newFakeDocker(c, false)
	ts := newTestStore(t, d, nil, c)
	r := ts.stage(t, ocitest.LoadableImage(t, "linux/amd64"), "job-1", "agent-codex", "1.2.0", "linux/amd64")
	ts.mustImport(t, r)
	d.with(func() { d.tags["docker.io/library/tool:1"] = r.Image.ConfigDigest })
	ts.Collect(t.Context(), nil)
	if ts.entry(refOf(r)) != nil {
		t.Errorf("calls %v: the entry was kept", c.changes())
	}
	if !d.has(r.Image.ConfigDigest) || d.tag("docker.io/library/tool:1") != r.Image.ConfigDigest || d.tag(tagOf(r)) != "" {
		t.Errorf("calls %v: the foreign tag or image was touched, or the agent's tag stayed", c.changes())
	}
}

// TestCollectTagGone (fix round 1, point 2): without the agent's tag, the
// image is removed by its ID, unless other tags hold it now.
func TestCollectTagGone(t *testing.T) {
	c := &calls{}
	d := newFakeDocker(c, false)
	ts := newTestStore(t, d, nil, c)
	a := ts.stage(t, ocitest.LoadableImageTitled(t, "a", "linux/amd64"), "job-a", "agent-a", "1.0.0", "linux/amd64")
	b := ts.stage(t, ocitest.LoadableImageTitled(t, "b", "linux/amd64"), "job-b", "agent-b", "1.0.0", "linux/amd64")
	ts.mustImport(t, a)
	ts.mustImport(t, b)
	d.with(func() {
		delete(d.tags, tagOf(a)) // untagged by hand: a dangling image
		delete(d.tags, tagOf(b))
		d.tags["docker.io/user/b:1"] = b.Image.ConfigDigest // retagged by a user
	})
	ts.Collect(t.Context(), nil)
	if d.has(a.Image.ConfigDigest) || !slices.Contains(c.all(), "docker.remove "+a.Image.ConfigDigest) {
		t.Errorf("calls %v: the dangling image was not removed by its ID", c.changes())
	}
	if !d.has(b.Image.ConfigDigest) || slices.Contains(c.all(), "docker.remove "+b.Image.ConfigDigest) {
		t.Errorf("calls %v: the user's image was touched", c.changes())
	}
	if ts.entry(refOf(a)) != nil || ts.entry(refOf(b)) != nil {
		t.Error("an entry was kept")
	}
}

// TestCollectTagGoneSparesASharedImage (fix round 1, point 5): two entries
// share one image whose tags are both gone; collecting one must not remove
// the image the kept entry still holds.
func TestCollectTagGoneSparesASharedImage(t *testing.T) {
	c := &calls{}
	d := newFakeDocker(c, false)
	ts := newTestStore(t, d, nil, c)
	f := ocitest.LoadableImage(t, "linux/amd64")
	a := ts.stage(t, f, "job-a", "agent-a", "1.0.0", "linux/amd64")
	b := ts.stage(t, f, "job-b", "agent-b", "1.0.0", "linux/amd64")
	ts.mustImport(t, a)
	ts.mustImport(t, b)
	d.with(func() {
		delete(d.tags, tagOf(a))
		delete(d.tags, tagOf(b))
	})
	ts.Collect(t.Context(), []string{refOf(b)})
	if ts.entry(refOf(a)) != nil {
		t.Error("the unkept entry was kept")
	}
	if !d.has(b.Image.ConfigDigest) || c.count("docker.remove ") != 0 {
		t.Errorf("calls %v: the image the kept entry holds was removed", c.changes())
	}
}

// TestCollectRemovesEveryJob (fix round 1, point 3): two jobs delivered the
// same reference; Collect removes both records, and one that fails is
// retried alone on the next run.
func TestCollectRemovesEveryJob(t *testing.T) {
	c := &calls{}
	ts := newTestStore(t, newFakeDocker(c, false), nil, c)
	r := ts.stage(t, ocitest.LoadableImage(t, "linux/amd64"), "job-1", "agent-codex", "1.2.0", "linux/amd64")
	ts.mustImport(t, r)
	r.JobID = "job-2"
	ts.mustImport(t, r)

	fail := true
	ts.opts.Remove = func(job string) error {
		c.add("remove " + job)
		if job == "job-2" && fail {
			return errors.New("install.package_in_use")
		}
		return nil
	}
	s := ts.reopen(t)
	s.Collect(t.Context(), nil)
	e := s.entry(refOf(r))
	if e == nil || !slices.Equal(e.JobIDs, []string{"job-2"}) {
		t.Fatalf("entry %+v, want only the job whose removal failed", e)
	}
	fail = false
	c.reset()
	s.Collect(t.Context(), nil)
	if got := c.changes(); !slices.Equal(got, []string{"remove job-2"}) || s.entry(refOf(r)) != nil {
		t.Errorf("calls %v, entry %+v", got, s.entry(refOf(r)))
	}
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

// levelRecorder is a slog handler that records the level and the "code"
// attribute of every "kept" state line.
type levelRecorder struct {
	mu    sync.Mutex
	lines []string
}

func (h *levelRecorder) Enabled(context.Context, slog.Level) bool { return true }

func (h *levelRecorder) Handle(_ context.Context, r slog.Record) error {
	var state, code string
	r.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case "state":
			state = a.Value.String()
		case "code":
			code = a.Value.String()
		}
		return true
	})
	if state == "kept" {
		h.mu.Lock()
		h.lines = append(h.lines, r.Level.String()+" "+code)
		h.mu.Unlock()
	}
	return nil
}

func (h *levelRecorder) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *levelRecorder) WithGroup(string) slog.Handler      { return h }

func (h *levelRecorder) take() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := h.lines
	h.lines = nil
	return out
}

// TestCollectLogsAStuckEntryOnce: an entry a collection keeps is logged at
// Warn once per reason, and at Debug while every later collection (after
// each apply, stop and forget) keeps it for the same reason; a new reason
// warns again, and so does a new import of the reference, once collected,
// that gets stuck.
func TestCollectLogsAStuckEntryOnce(t *testing.T) {
	rec := &levelRecorder{}
	prev := slog.Default()
	slog.SetDefault(slog.New(rec))
	t.Cleanup(func() { slog.SetDefault(prev) })

	c := &calls{}
	d := newFakeDocker(c, false)
	vm := &fakeVM{calls: c}
	ts := newTestStore(t, d, vm, c)
	r := ts.stage(t, ocitest.LoadableImage(t, "linux/amd64"), "job-1", "agent-codex", "1.2.0", "linux/amd64")
	ts.mustImport(t, r)
	rec.take()

	d.with(func() { d.used[r.Image.ConfigDigest] = true })
	for range 3 {
		ts.Collect(t.Context(), nil)
	}
	want := []string{"WARN docker:docker_error", "DEBUG docker:docker_error", "DEBUG docker:docker_error"}
	if got := rec.take(); !slices.Equal(got, want) {
		t.Fatalf("stuck on Docker: lines %v, want %v", got, want)
	}

	// The Docker part goes; the VM refuses: a new reason warns again.
	d.with(func() { delete(d.used, r.Image.ConfigDigest) })
	vm.removeErr = errors.New("vm: image_in_use")
	ts.Collect(t.Context(), nil)
	ts.Collect(t.Context(), nil)
	if got, want := rec.take(), []string{"WARN vm", "DEBUG vm"}; !slices.Equal(got, want) {
		t.Fatalf("stuck on the VM: lines %v, want %v", got, want)
	}

	// The VM part goes; the record's removal fails, per job.
	vm.removeErr = nil
	fail := true
	ts.Store.opts.Remove = func(job string) error {
		if fail {
			return &Error{Code: "install.package_in_use"}
		}
		c.add("remove " + job)
		return nil
	}
	ts.Collect(t.Context(), nil)
	ts.Collect(t.Context(), nil)
	if got, want := rec.take(), []string{"WARN install.package_in_use", "DEBUG install.package_in_use"}; !slices.Equal(got, want) {
		t.Fatalf("stuck on the record: lines %v, want %v", got, want)
	}

	// Collected: a new import of the reference that gets stuck warns again.
	fail = false
	ts.Collect(t.Context(), nil)
	if ts.entry(refOf(r)) != nil {
		t.Fatal("the entry was not collected")
	}
	ts.mustImport(t, r)
	d.with(func() { d.used[r.Image.ConfigDigest] = true })
	rec.take()
	ts.Collect(t.Context(), nil)
	if got, want := rec.take(), []string{"WARN docker:docker_error"}; !slices.Equal(got, want) {
		t.Fatalf("stuck again after a new import: lines %v, want %v", got, want)
	}
}
