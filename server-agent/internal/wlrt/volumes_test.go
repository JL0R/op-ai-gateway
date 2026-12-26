// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/areaclient"
	"op-ai-server-agent/internal/areastore"
	"op-ai-server-agent/internal/areasync"
	"op-ai-server-agent/internal/cacheseal"
	"op-ai-server-agent/internal/wlrt/docker"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// ---- fake Docker: pause, unpause, exec ----

func (f *fakeDocker) Pause(_ context.Context, id string) error {
	f.mu.Lock()
	f.record("pause " + id)
	err, hook := f.pauseErr, f.onPause
	f.mu.Unlock()
	if err != nil {
		return err
	}
	if hook != nil {
		hook(id, true)
	}
	return nil
}

func (f *fakeDocker) Unpause(_ context.Context, id string) error {
	f.mu.Lock()
	f.record("unpause " + id)
	err, hook := f.unpauseErr, f.onPause
	f.mu.Unlock()
	if err != nil {
		return err
	}
	if hook != nil {
		hook(id, false)
	}
	return nil
}

func (f *fakeDocker) Exec(ctx context.Context, id string, cmd []string) (string, int, error) {
	f.mu.Lock()
	f.record("exec " + id + " " + strings.Join(cmd, " "))
	if f.ctrs[id] == nil {
		f.mu.Unlock()
		return "", 0, &docker.Error{Reason: docker.ReasonNotFound}
	}
	f.execSeq++
	execID := fmt.Sprintf("exec-%d", f.execSeq)
	hang, code := f.execHang, f.execCode
	if hang {
		if f.execLive == nil {
			f.execLive = map[string]bool{}
		}
		f.execLive[execID] = true
	}
	f.mu.Unlock()
	if hang {
		<-ctx.Done()
		return execID, 0, ctx.Err()
	}
	return execID, code, nil
}

func (f *fakeDocker) ExecRunning(_ context.Context, execID string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.execRunningErr != nil {
		return false, f.execRunningErr
	}
	return f.execLive[execID], nil
}

// execDone ends every hanging exec as far as ExecRunning tells.
func (f *fakeDocker) execDone() {
	f.mu.Lock()
	defer f.mu.Unlock()
	clear(f.execLive)
}

// ---- the storage listener of a volume ----

const (
	testVolumeHolder = "srv_wl/vc"
	testVolumeMount  = "/var/lib/data"
)

// volumeListener is the real storage listener with testAreaB exclusive.
// Chunk uploads are recorded as "chunks" and journal appends as "push" in
// fd's call log; failRenew makes every lease renew answer 503.
type volumeListener struct {
	srv       *httptest.Server
	failRenew atomic.Bool
	// failPush makes every journal append answer 503.
	failPush atomic.Bool
}

func newVolumeListener(t *testing.T, fd *fakeDocker) *volumeListener {
	t.Helper()
	svc := areastore.New(t.TempDir(), time.Now)
	t.Cleanup(func() { _ = svc.Close() })
	svc.SetHeartbeat(20 * time.Millisecond)
	doc := areaGrants()
	for i := range doc.Storage.Areas {
		doc.Storage.Areas[i].Exclusive = doc.Storage.Areas[i].AreaID == testAreaB
	}
	svc.Apply(doc)
	h := svc.Handler()
	vl := &volumeListener{}
	vl.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/lease/renew") && vl.failRenew.Load():
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/journal") && vl.failPush.Load():
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/journal"):
			fd.mu.Lock()
			fd.record("push")
			fd.mu.Unlock()
		case strings.Contains(r.URL.Path, "/chunks/batch-put"), r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/chunks/"):
			fd.mu.Lock()
			fd.record("chunks")
			fd.mu.Unlock()
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(vl.srv.Close)
	return vl
}

func testVolume(srv *httptest.Server, pause bool) VolumeSpec {
	return VolumeSpec{
		Name: "data", MountPath: testVolumeMount, Pause: pause, SyncIntervalSeconds: 5,
		AreaID: testAreaB, DEK: testDEK, Secret: testAreaRW, Targets: []AreaTarget{{BaseURL: srv.URL}},
		LeaseHolder: testVolumeHolder,
	}
}

func volumeSpec(srv *httptest.Server, pause bool) ContainerSpec {
	s := wspec("vc", modePinned)
	s.Volumes = []VolumeSpec{testVolume(srv, pause)}
	return s
}

// fastVolumes shrinks a volume interval second to 10 ms.
func fastVolumes(t *testing.T) {
	t.Helper()
	prev := volumeIntervalUnit
	volumeIntervalUnit = 10 * time.Millisecond
	t.Cleanup(func() { volumeIntervalUnit = prev })
}

func volumeHarness(t *testing.T, fd *fakeDocker) (*harness, string) {
	t.Helper()
	dir := t.TempDir()
	h := newHarness(t, fd, func(o *Options) { o.AreasDir, o.AreaGrace = dir, time.Hour })
	return h, dir
}

func volDir(root, iid, area string) string { return filepath.Join(root, iid, area, "vol") }

// volumeClient is another rw client of the volume's area.
func volumeClient(t *testing.T, srv *httptest.Server) *areaclient.Client {
	t.Helper()
	return stateClient(t, srv)
}

func lastMark(t *testing.T, cl *areaclient.Client) areaclient.Snapshot {
	t.Helper()
	marks, _, err := cl.Snapshots(context.Background())
	if err != nil || len(marks) == 0 {
		t.Fatalf("marks %+v, %v", marks, err)
	}
	return marks[len(marks)-1]
}

// waitMark waits for a mark of state above seq after.
func waitMark(t *testing.T, h *harness, cl *areaclient.Client, after uint64, state string) areaclient.Snapshot {
	t.Helper()
	var got areaclient.Snapshot
	h.waitFor("a "+state+" mark", func() bool {
		marks, _, err := cl.Snapshots(context.Background())
		if err != nil {
			return false
		}
		for _, m := range marks {
			if m.Seq > after && m.State == state {
				got = m
				return true
			}
		}
		return false
	})
	return got
}

// seedVolume pushes one file into the volume's area under a lease of its
// own, released again.
func seedVolume(t *testing.T, srv *httptest.Server, name, content string) {
	t.Helper()
	ctx := context.Background()
	cl := volumeClient(t, srv)
	lease, err := cl.Acquire(ctx, "seed", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cp, err := areasync.Open(dir, areasync.Spec{
		AreaID: testAreaB, Keys: cl.Keys(), Mode: areasync.ModeInterval, IntervalSeconds: 60, Writer: "seed",
		Targets: []areaclient.Target{{BaseURL: srv.URL, Secret: testAreaRW}},
		Epoch:   func() uint64 { return lease.Epoch },
	}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "work", name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := cp.Push(ctx); err != nil {
		t.Fatal(err)
	}
	if err := cp.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := cl.Release(ctx, lease.Epoch); err != nil {
		t.Fatal(err)
	}
}

// ---- tests ----

// Another holder's live lease refuses the start before Docker is asked:
// the container is start_failed with reason volume_leased and never created.
func TestVolumeStartRefusedWhileLeased(t *testing.T) {
	shortLeasedWindow(t, 400*time.Millisecond)
	fd := newFakeDocker()
	h, _ := volumeHarness(t, fd)
	vl := newVolumeListener(t, fd)
	if _, err := volumeClient(t, vl.srv).Acquire(context.Background(), "srv_other/vc", time.Minute); err != nil {
		t.Fatal(err)
	}
	h.r.Apply(docOf(volumeSpec(vl.srv, true)))
	h.waitFor("volume_leased", func() bool {
		st, ok := h.status("vc")
		return ok && st.Reason == ReasonVolumeLeased
	})
	if got := fd.callsWith("create "); len(got) != 0 {
		t.Fatalf("Docker create despite the lease: %v", got)
	}
}

func shortLeasedWindow(t *testing.T, d time.Duration) {
	t.Helper()
	prev := volumeLeasedWindow
	volumeLeasedWindow = d
	t.Cleanup(func() { volumeLeasedWindow = prev })
}

// A container moved from another server starts while the old server is still
// making its final push: the lease is released a moment later, and the start
// waits for it instead of failing volume_leased. A holder that stays is still
// volume_leased (TestVolumeStartRefusedWhileLeased).
func TestVolumeStartWaitsForTheOldServersFinalPush(t *testing.T) {
	shortLeasedWindow(t, 10*time.Second)
	fd := newFakeDocker()
	h, _ := volumeHarness(t, fd)
	vl := newVolumeListener(t, fd)
	cl := volumeClient(t, vl.srv)
	old, err := cl.Acquire(context.Background(), "srv_old/vc", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	h.r.Apply(docOf(volumeSpec(vl.srv, true)))
	time.Sleep(600 * time.Millisecond) // past the first retries
	if st, ok := h.status("vc"); ok && st.Reason == ReasonVolumeLeased {
		t.Fatalf("the start gave up while the old holder was still pushing: %+v", st)
	}
	if err := cl.Release(context.Background(), old.Epoch); err != nil {
		t.Fatal(err)
	}
	h.waitState("vc", StateRunning)
}

// An interval snapshot pauses the container around the staging copy only:
// pause, the copy into work/, unpause -- and only then the chunk uploads
// and the append, from the staging copy; the pushed head is marked paused.
func TestIntervalSnapshotPausesAroundCopyOnly(t *testing.T) {
	fastVolumes(t)
	fd := newFakeDocker()
	h, dir := volumeHarness(t, fd)
	vl := newVolumeListener(t, fd)
	h.r.Apply(docOf(volumeSpec(vl.srv, true)))
	h.waitState("vc", StateRunning)
	c := fd.byName("op-wl-vc")
	want := docker.Mount{Type: docker.MountTypeBind, Source: volDir(dir, "vc", testAreaB), Target: testVolumeMount}
	if c == nil || len(c.mounts) != 1 || c.mounts[0] != want {
		t.Fatalf("mounts %+v, want %+v", c, want)
	}
	staged := filepath.Join(dir, "vc", testAreaB, "work", "db.dat")
	var stagedWhilePaused, stagedAtUnpause atomic.Bool
	fd.mu.Lock()
	fd.onPause = func(_ string, pausing bool) {
		if pausing {
			stagedWhilePaused.Store(exists(staged))
		} else if exists(staged) {
			stagedAtUnpause.Store(true)
		}
	}
	fd.mu.Unlock()
	if err := os.WriteFile(filepath.Join(volDir(dir, "vc", testAreaB), "db.dat"), []byte("page 1"), 0o600); err != nil {
		t.Fatal(err)
	}
	cl := volumeClient(t, vl.srv)
	m := waitMark(t, h, cl, 0, areaclient.SnapshotPaused)
	if stagedWhilePaused.Load() || !stagedAtUnpause.Load() {
		t.Fatalf("staged at pause %v, at unpause %v: want the copy between them", stagedWhilePaused.Load(), stagedAtUnpause.Load())
	}
	calls := fd.allCalls()
	first := slices.Index(calls, "push")
	chunks := slices.Index(calls, "chunks")
	if first < 0 || chunks < 0 || chunks > first {
		t.Fatalf("no chunk upload before the push: %v", calls)
	}
	// Every cycle begins with an unpause (a container an earlier cycle could
	// not thaw is thawed first); the one that counts follows the pause.
	pause := slices.Index(calls, "pause "+c.id)
	unpause := -1
	if pause >= 0 {
		if j := slices.Index(calls[pause:], "unpause "+c.id); j >= 0 {
			unpause = pause + j
		}
	}
	if pause < 0 || unpause < pause || chunks < unpause || slices.Index(calls, "unpause "+c.id) > pause {
		t.Fatalf("order %v: want unpause, pause, unpause, then chunks and push", calls)
	}
	tree, err := cl.LoadTree(context.Background())
	if err != nil || m.Seq != tree.Seq || m.Kind != areaclient.SnapshotAuto {
		t.Fatalf("mark %+v at head %v (%v)", m, tree, err)
	}
	if n, ok := tree.Nodes["/db.dat"]; !ok || n.Size != int64(len("page 1")) {
		t.Fatalf("pushed %+v (%v): %v", n, ok, tree.Paths())
	}
}

// A volume that opts out of pausing is never paused; its interval marks are
// torn.
func TestPauseFalseMarksTorn(t *testing.T) {
	fastVolumes(t)
	fd := newFakeDocker()
	h, dir := volumeHarness(t, fd)
	vl := newVolumeListener(t, fd)
	h.r.Apply(docOf(volumeSpec(vl.srv, false)))
	h.waitState("vc", StateRunning)
	if err := os.WriteFile(filepath.Join(volDir(dir, "vc", testAreaB), "log.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitMark(t, h, volumeClient(t, vl.srv), 0, areaclient.SnapshotTorn)
	if got := fd.callsWith("pause "); len(got) != 0 {
		t.Fatalf("paused although the volume opts out: %v", got)
	}
}

// A pre_snapshot command runs before the pause; its non-zero exit is logged
// and the snapshot goes on, still paused.
func TestPreSnapshotFailureStillSnapshots(t *testing.T) {
	fastVolumes(t)
	fd := newFakeDocker()
	fd.execCode = 2
	h, dir := volumeHarness(t, fd)
	vl := newVolumeListener(t, fd)
	spec := volumeSpec(vl.srv, true)
	spec.Volumes[0].PreSnapshot = []string{"pg_dump", "-f", "/var/lib/data/dump.sql"}
	h.r.Apply(docOf(spec))
	h.waitState("vc", StateRunning)
	if err := os.WriteFile(filepath.Join(volDir(dir, "vc", testAreaB), "a"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitMark(t, h, volumeClient(t, vl.srv), 0, areaclient.SnapshotPaused)
	calls := fd.allCalls()
	ex := slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, "exec ") })
	pause := slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, "pause ") })
	if ex < 0 || pause < ex || !strings.HasSuffix(calls[ex], "pg_dump -f /var/lib/data/dump.sql") {
		t.Fatalf("calls %v: want the pre_snapshot exec before the pause", calls)
	}
}

// Renewals failing past the lease's TTL (scaled: 1 s for 30 s, the
// storage server's minimum) stop the container with reason
// volume_lease_lost; the lease is never taken back.
func TestLostLeaseStopsContainer(t *testing.T) {
	prevTTL, prevRenew := areaLeaseTTL, areaLeaseRenew
	areaLeaseTTL, areaLeaseRenew = time.Second, 100*time.Millisecond
	t.Cleanup(func() { areaLeaseTTL, areaLeaseRenew = prevTTL, prevRenew })
	fd := newFakeDocker()
	h, dir := volumeHarness(t, fd)
	vl := newVolumeListener(t, fd)
	h.r.Apply(docOf(volumeSpec(vl.srv, true)))
	h.waitState("vc", StateRunning)
	id := fd.byName("op-wl-vc").id
	set := volumeSet(t, h, "vc")
	vl.failRenew.Store(true)
	start := time.Now()
	h.waitFor("the stop", func() bool { return slices.Contains(fd.allCalls(), "stop "+id) })
	// The last good renew was at most one renew interval before start.
	if d := time.Since(start); d < areaLeaseTTL-areaLeaseRenew {
		t.Fatalf("stopped after %v, before the TTL", d)
	}
	h.waitFor("volume_lease_lost", func() bool {
		st, ok := h.status("vc")
		return ok && st.Reason == ReasonVolumeLeaseLost && st.State != StateRunning
	})
	vl.failRenew.Store(false)
	time.Sleep(3 * areaLeaseRenew)
	lease, err := volumeClient(t, vl.srv).Lease(context.Background())
	if err != nil || lease.Holder != "" {
		t.Fatalf("lease %+v, %v: the lost lease was taken back", lease, err)
	}
	// Nothing was written: the given-up copy holds nothing the area lacks
	// and is not kept past the grace period.
	h.waitFor("the copy given up", set.isFinished)
	if exists(filepath.Join(dir, "vc", testAreaB, retainedMarker)) {
		t.Fatal("a volume without unpushed changes was marked retained")
	}
}

// A stop stops the container first, then stages, pushes and marks the head
// clean, releases the lease, and only then removes the container.
func TestVolumeStopPushesMarksCleanAndReleases(t *testing.T) {
	fd := newFakeDocker()
	h, dir := volumeHarness(t, fd)
	vl := newVolumeListener(t, fd)
	spec := volumeSpec(vl.srv, true)
	h.r.Apply(docOf(spec))
	h.waitState("vc", StateRunning)
	id := fd.byName("op-wl-vc").id
	if err := os.WriteFile(filepath.Join(volDir(dir, "vc", testAreaB), "last.txt"), []byte("bye"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.r.Apply(docOf())
	h.waitFor("removal", func() bool { return !fd.has(id) })
	h.settled()
	if o := order(fd.allCalls()); !strings.Contains(o, "stop,push,remove") {
		t.Fatalf("order %s, want stop,push,remove", o)
	}
	cl := volumeClient(t, vl.srv)
	if m := lastMark(t, cl); m.State != areaclient.SnapshotClean {
		t.Fatalf("last mark %+v, want clean", m)
	}
	lease, err := cl.Lease(context.Background())
	if err != nil || lease.Holder != "" {
		t.Fatalf("lease after the stop %+v, %v", lease, err)
	}
	if !exists(volDir(dir, "vc", testAreaB)) {
		t.Fatal("the volume's working copy is gone before its grace period")
	}
}

// A start restores the volume from the area into the tree the container
// sees; a numeric image user owns it (checked when the test runs as root).
func TestVolumeRestoredIntoTheMount(t *testing.T) {
	fd := newFakeDocker()
	fd.imageUser = "4242:4343"
	h, dir := volumeHarness(t, fd)
	vl := newVolumeListener(t, fd)
	seedVolume(t, vl.srv, "restored.txt", "from the area")
	h.r.Apply(docOf(volumeSpec(vl.srv, true)))
	h.waitState("vc", StateRunning)
	p := filepath.Join(volDir(dir, "vc", testAreaB), "restored.txt")
	got, err := os.ReadFile(p)
	if err != nil || string(got) != "from the area" {
		t.Fatalf("restored %q, %v", got, err)
	}
	if os.Geteuid() == 0 {
		if uid, gid := fileOwner(t, p); uid != 4242 || gid != 4343 {
			t.Fatalf("owner %d:%d, want the image's 4242:4343", uid, gid)
		}
	}
}

// A per-user instance of a definition with volumes starts only with an
// entry for each; it mounts its own volume at the declared path.
func TestPerUserInstanceNeedsItsVolumes(t *testing.T) {
	fd := newFakeDocker()
	h, dir := volumeHarness(t, fd)
	vl := newVolumeListener(t, fd)
	def := mcpSpec("mc", 3)
	def.Volumes = []VolumeSpec{{Name: "data", MountPath: testVolumeMount, Pause: true, SyncIntervalSeconds: 60}}
	h.r.Apply(docOf(def))
	key := ikey(7)
	if res := h.ensureWithAreas("mc", key, nil); !errors.Is(res.err, ErrUnavailable{Reason: ReasonVolumeUnavailable}) {
		t.Fatalf("instance without its volume: %v", res.err)
	}
	a := testVolume(vl.srv, true).area()
	a.LeaseHolder = "srv_wl/mc/" + key
	res := h.ensureWithAreas("mc", key, []InstanceArea{a})
	if res.err != nil {
		t.Fatal(res.err)
	}
	res.release()
	iid := InstanceID("mc", key)
	c := fd.byName("op-wl-" + iid)
	want := docker.Mount{Type: docker.MountTypeBind, Source: volDir(dir, iid, testAreaB), Target: testVolumeMount}
	if c == nil || len(c.mounts) != 1 || c.mounts[0] != want {
		t.Fatalf("instance mounts %+v, want %+v", c, want)
	}
	lease, err := volumeClient(t, vl.srv).Lease(context.Background())
	if err != nil || lease.Holder != "srv_wl/mc/"+key {
		t.Fatalf("lease %+v, %v", lease, err)
	}
}

// A definition with volumes never runs on an agent without an areas
// directory.
func TestVolumesNeedTheAreasDir(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	h.r.Apply(docOf(volumeSpec(srv, true)))
	st := h.waitState("vc", StateNotPermitted)
	if st.Reason != ReasonVolumesUnsupported {
		t.Fatalf("status %+v", st)
	}
}

// An agent that may not read and own the containers' files (NoVolumes)
// never runs a definition with volumes, nor an instance of one.
func TestVolumesNeedTheFileCapabilities(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, func(o *Options) { o.AreasDir, o.NoVolumes = t.TempDir(), true })
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	def := mcpSpec("mc", 3)
	def.Volumes = []VolumeSpec{{Name: "data", MountPath: testVolumeMount, Pause: true, SyncIntervalSeconds: 60}}
	h.r.Apply(docOf(volumeSpec(srv, true), def))
	if st := h.waitState("vc", StateNotPermitted); st.Reason != ReasonVolumesUnsupported {
		t.Fatalf("status %+v", st)
	}
	a := testVolume(srv, true).area()
	if res := h.ensureWithAreas("mc", ikey(1), []InstanceArea{a}); !errors.Is(res.err, ErrUnavailable{Reason: ReasonNotPermitted}) {
		t.Fatalf("instance: %v", res.err)
	}
	if got := fd.callsWith("create "); len(got) != 0 {
		t.Fatalf("created without the capabilities: %v", got)
	}
}

// A document volume the gateway could not give an area fails the start.
func TestDocumentVolumeWithoutAreaIsUnavailable(t *testing.T) {
	fd := newFakeDocker()
	h, _ := volumeHarness(t, fd)
	spec := wspec("vc", modePinned)
	spec.Volumes = []VolumeSpec{{Name: "data", MountPath: testVolumeMount, Pause: true, SyncIntervalSeconds: 60}}
	h.r.Apply(docOf(spec))
	h.waitFor("volume_unavailable", func() bool {
		st, ok := h.status("vc")
		return ok && st.Reason == ReasonVolumeUnavailable
	})
	if got := fd.callsWith("create "); len(got) != 0 {
		t.Fatalf("created without the volume: %v", got)
	}
}

func TestParseInstanceAreasVolumeKind(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	vol := testVolume(srv, true).area()
	got, ok := parseInstanceAreas(encodeAreas(t, []InstanceArea{vol}))
	if !ok || len(got) != 1 || got[0].Kind != AreaKindVolume || got[0].VolumeName != "data" || !got[0].Pause {
		t.Fatalf("a volume: %+v %v", got, ok)
	}
	bad := map[string]func(a *InstanceArea){
		"mount at /":        func(a *InstanceArea) { a.MountPath = "/" },
		"mount in /proc":    func(a *InstanceArea) { a.MountPath = "/proc/x" },
		"mount in /dev":     func(a *InstanceArea) { a.MountPath = "/dev/shm" },
		"relative mount":    func(a *InstanceArea) { a.MountPath = "data" },
		"unclean mount":     func(a *InstanceArea) { a.MountPath = "/var/../etc" },
		"bad name":          func(a *InstanceArea) { a.VolumeName = "Data!" },
		"no holder":         func(a *InstanceArea) { a.LeaseHolder = "" },
		"read-only":         func(a *InstanceArea) { a.Access = areaAccessRO },
		"with a root":       func(a *InstanceArea) { a.Root = "/data" },
		"live mode":         func(a *InstanceArea) { a.Mode = areasync.ModeLive },
		"control in a cmd":  func(a *InstanceArea) { a.PreSnapshot = []string{"sh", "-c", "a\x00b"} },
		"empty command":     func(a *InstanceArea) { a.PreSnapshot = []string{""} },
		"volume on a root":  func(a *InstanceArea) { a.Kind, a.Root, a.MountPath, a.LeaseHolder = "", "/me", "", "" },
		"too long a holder": func(a *InstanceArea) { a.LeaseHolder = strings.Repeat("h", maxLeaseHolder+1) },
	}
	for name, edit := range bad {
		a := vol
		edit(&a)
		if _, ok := parseInstanceAreas(encodeAreas(t, []InstanceArea{a})); ok {
			t.Errorf("%s: accepted", name)
		}
	}
	twin := vol
	twin.AreaID = "far_00000000000000000000000000000001"
	if _, ok := parseInstanceAreas(encodeAreas(t, []InstanceArea{vol, twin})); ok {
		t.Error("two volumes of one name were accepted")
	}
	twin.VolumeName = "other"
	if _, ok := parseInstanceAreas(encodeAreas(t, []InstanceArea{vol, twin})); ok {
		t.Error("two volumes at one mount path were accepted")
	}
	twin.MountPath = "/srv/other"
	if _, ok := parseInstanceAreas(encodeAreas(t, []InstanceArea{vol, twin})); !ok {
		t.Error("two distinct volumes were refused")
	}
	if s := (ContainerSpec{Volumes: []VolumeSpec{testVolume(srv, true)}}).String(); strings.Contains(s, testDEK) || strings.Contains(s, testAreaRW) {
		t.Fatalf("a volume's secrets in the spec's string form: %s", s)
	}
}

// The cached document seals every volume's data key and bearer, bound to
// its container and volume, and opens them again.
func TestCacheSealsVolumeSecrets(t *testing.T) {
	key := make([]byte, 32)
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	doc := docOf(volumeSpec(srv, true))
	sealed, err := sealCacheSecrets(doc, key)
	if err != nil {
		t.Fatal(err)
	}
	v := sealed.Containers[0].Volumes[0]
	if !strings.HasPrefix(v.DEK, cacheseal.Prefix) || !strings.HasPrefix(v.Secret, cacheseal.Prefix) {
		t.Fatalf("sealed volume %+v", v)
	}
	if doc.Containers[0].Volumes[0].DEK != testDEK {
		t.Fatal("sealing changed the input document")
	}
	opened, ok := openCacheSecrets(sealed, key)
	if !ok || opened.Containers[0].Volumes[0].DEK != testDEK || opened.Containers[0].Volumes[0].Secret != testAreaRW {
		t.Fatalf("opened %+v, %v", opened.Containers[0].Volumes, ok)
	}
	moved := sealed
	moved.Containers = []ContainerSpec{sealed.Containers[0]}
	moved.Containers[0].Volumes = []VolumeSpec{v}
	moved.Containers[0].Volumes[0].Name = "other"
	if _, ok := openCacheSecrets(moved, key); ok {
		t.Fatal("a sealed key moved to another volume opened")
	}
}

// mirrorTree copies only what changed, removes what the source lost, keeps
// links as links and never writes outside its destination.
func TestMirrorTreeCopiesChangesOnly(t *testing.T) {
	src, dst, outside := t.TempDir(), t.TempDir(), t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(src, "a", "b"), 0o750))
	must(os.WriteFile(filepath.Join(src, "a", "b", "f"), []byte("one"), 0o640))
	must(os.WriteFile(filepath.Join(src, "gone"), []byte("x"), 0o600))
	must(os.Symlink(outside, filepath.Join(src, "escape")))
	must(mirrorTree(src, dst, false))
	if got, err := os.ReadFile(filepath.Join(dst, "a", "b", "f")); err != nil || string(got) != "one" {
		t.Fatalf("copied %q, %v", got, err)
	}
	if fi, err := os.Lstat(filepath.Join(dst, "escape")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("link not kept as a link: %v %v", fi, err)
	}
	fi, _ := os.Stat(filepath.Join(dst, "a", "b", "f"))
	ino := inode(t, fi)
	// Unchanged: left alone (same inode). Changed or removed: followed.
	must(os.Remove(filepath.Join(src, "gone")))
	must(os.WriteFile(filepath.Join(src, "new"), []byte("n"), 0o600))
	must(mirrorTree(src, dst, false))
	fi2, _ := os.Stat(filepath.Join(dst, "a", "b", "f"))
	if inode(t, fi2) != ino {
		t.Fatal("an unchanged file was copied again")
	}
	if exists(filepath.Join(dst, "gone")) || !exists(filepath.Join(dst, "new")) {
		t.Fatal("removal or addition not mirrored")
	}
	must(os.WriteFile(filepath.Join(src, "a", "b", "f"), []byte("two!"), 0o640))
	must(mirrorTree(src, dst, false))
	if got, _ := os.ReadFile(filepath.Join(dst, "a", "b", "f")); string(got) != "two!" {
		t.Fatalf("changed file %q", got)
	}
	entries, _ := os.ReadDir(outside)
	if len(entries) != 0 {
		t.Fatalf("the mirror wrote through the link: %v", entries)
	}
}

// ---- fix round 1: what a snapshot must never lose ----

// skipAsRoot skips a test that needs an unreadable file: root reads
// everything.
func skipAsRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode-0000 directory")
	}
}

// volumeSet is the open set of instance iid (the test waits for it).
func volumeSet(t *testing.T, h *harness, iid string) *instanceAreas {
	t.Helper()
	var set *instanceAreas
	h.waitFor("the set of "+iid, func() bool {
		if sets := h.r.areas.setsOf(iid); len(sets) > 0 {
			set = sets[0]
			return true
		}
		return false
	})
	return set
}

// waitProblem waits for the set's first copy to report code as its error.
func waitProblem(t *testing.T, h *harness, set *instanceAreas, code string) {
	t.Helper()
	h.waitFor("sync state error "+code, func() bool {
		st := set.states()
		return len(st) > 0 && st[0].Error == code
	})
}

// A directory or file the mirror cannot read is kept in the staging tree as
// it was -- never pruned -- and the mirror reports the failure.
func TestMirrorTreeKeepsWhatItCannotRead(t *testing.T) {
	skipAsRoot(t)
	src, dst := t.TempDir(), t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(src, "keep", "sub"), 0o750))
	must(os.WriteFile(filepath.Join(src, "keep", "sub", "f"), []byte("deep"), 0o640))
	must(os.WriteFile(filepath.Join(src, "top"), []byte("old"), 0o640))
	must(mirrorTree(src, dst, false))
	must(os.Chmod(filepath.Join(src, "keep"), 0))
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(src, "keep"), 0o750) })
	must(os.WriteFile(filepath.Join(src, "top"), []byte("newer"), 0o640))
	must(os.Chmod(filepath.Join(src, "top"), 0))
	if err := mirrorTree(src, dst, false); err == nil {
		t.Fatal("an unreadable directory and file mirrored without an error")
	}
	if got, err := os.ReadFile(filepath.Join(dst, "keep", "sub", "f")); err != nil || string(got) != "deep" {
		t.Fatalf("below the unreadable directory: %q, %v -- pruned", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(dst, "top")); err != nil || string(got) != "old" {
		t.Fatalf("the unreadable file: %q, %v -- want its last staged copy", got, err)
	}
}

// A volume directory that cannot be read is never pushed as a deletion:
// no interval push and no final push is made from a partial staging tree,
// the area keeps the files, and the sync state says why.
func TestUnreadableVolumeDirectoryNeverPrunesTheArea(t *testing.T) {
	skipAsRoot(t)
	fastVolumes(t)
	fd := newFakeDocker()
	h, dir := volumeHarness(t, fd)
	vl := newVolumeListener(t, fd)
	h.r.Apply(docOf(volumeSpec(vl.srv, false)))
	h.waitState("vc", StateRunning)
	vol := volDir(dir, "vc", testAreaB)
	keep := filepath.Join(vol, "keep")
	if err := os.MkdirAll(keep, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keep, "f"), []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	cl := volumeClient(t, vl.srv)
	m := waitMark(t, h, cl, 0, areaclient.SnapshotTorn)
	if tree, err := cl.LoadTree(context.Background()); err != nil || tree.Nodes["/keep/f"].Size == 0 {
		t.Fatalf("not pushed before the test: %v %v", tree, err)
	}
	set := volumeSet(t, h, "vc")
	if err := os.Chmod(keep, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(keep, 0o750) })
	if err := os.WriteFile(filepath.Join(vol, "other"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitProblem(t, h, set, codeVolumeStageFailed)
	pushes := len(fd.callsWith("push"))
	time.Sleep(10 * testVolume(vl.srv, false).interval())
	if n := len(fd.callsWith("push")); n != pushes {
		t.Fatalf("%d interval pushes from a partial staging tree", n-pushes)
	}
	id := fd.byName("op-wl-vc").id
	h.r.Apply(docOf())
	h.waitFor("the stop", func() bool { return slices.Contains(fd.allCalls(), "stop "+id) })
	h.waitFor("the final push given up", set.pending)
	if n := len(fd.callsWith("push")); n != pushes {
		t.Fatalf("a final push from a partial staging tree (%d pushes)", n-pushes)
	}
	tree, err := cl.LoadTree(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n, ok := tree.Nodes["/keep/f"]; !ok || n.Size != int64(len("precious")) {
		t.Fatalf("the area lost what could not be read: %v", tree.Paths())
	}
	if lastMark(t, cl).Seq != m.Seq {
		t.Fatal("a mark was put over the failed staging")
	}
	if st := set.states(); st[0].Error != codeVolumeStageFailed {
		t.Fatalf("sync state %+v, want %s", st[0], codeVolumeStageFailed)
	}
}

// interval is the snapshot interval of v in test time.
func (v VolumeSpec) interval() time.Duration {
	return time.Duration(v.SyncIntervalSeconds) * volumeIntervalUnit
}

// A container a snapshot could not unpause is never left frozen: after the
// last try it is stopped as a crash with reason volume_unpause_failed, which
// the backoff restarts.
func TestFailedUnpauseStopsTheContainer(t *testing.T) {
	fastVolumes(t)
	prevTries, prevWait := volumeUnpauseTries, volumeUnpauseWait
	volumeUnpauseTries, volumeUnpauseWait = 2, time.Millisecond
	t.Cleanup(func() { volumeUnpauseTries, volumeUnpauseWait = prevTries, prevWait })
	fd := newFakeDocker()
	h, dir := volumeHarness(t, fd)
	vl := newVolumeListener(t, fd)
	h.r.Apply(docOf(volumeSpec(vl.srv, true)))
	h.waitState("vc", StateRunning)
	id := fd.byName("op-wl-vc").id
	set := volumeSet(t, h, "vc")
	fd.mu.Lock()
	fd.unpauseErr = &docker.Error{Reason: docker.ReasonDaemonError}
	fd.mu.Unlock()
	if err := os.WriteFile(filepath.Join(volDir(dir, "vc", testAreaB), "a"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.waitFor("the stop", func() bool { return slices.Contains(fd.allCalls(), "stop "+id) })
	h.waitFor("volume_unpause_failed", func() bool {
		st, ok := h.status("vc")
		return ok && st.Reason == ReasonVolumeUnpauseFailed && st.State != StateRunning
	})
	if got := set.vol(0).Problem(); got != ReasonVolumeUnpauseFailed {
		t.Fatalf("volume problem %q", got)
	}
	if n := len(fd.callsWith("unpause " + id)); n < volumeUnpauseTries {
		t.Fatalf("%d unpause tries, want at least %d", n, volumeUnpauseTries)
	}
}

// A pre_snapshot command that hangs is bounded by the interval: the
// snapshot goes on (paused) without it, no second command is started while
// the first still runs, the sync state says so, and once it ended the next
// cycle starts one again.
func TestHungPreSnapshotNeverPilesUp(t *testing.T) {
	fastVolumes(t)
	fd := newFakeDocker()
	fd.execHang = true
	h, dir := volumeHarness(t, fd)
	vl := newVolumeListener(t, fd)
	spec := volumeSpec(vl.srv, true)
	spec.Volumes[0].PreSnapshot = []string{"sleep", "infinity"}
	h.r.Apply(docOf(spec))
	h.waitState("vc", StateRunning)
	set := volumeSet(t, h, "vc")
	if err := os.WriteFile(filepath.Join(volDir(dir, "vc", testAreaB), "a"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The default bound is ten minutes: only the interval bound lets a
	// snapshot through here.
	waitMark(t, h, volumeClient(t, vl.srv), 0, areaclient.SnapshotPaused)
	waitProblem(t, h, set, codeVolumePreSnapshotRunning)
	time.Sleep(10 * spec.Volumes[0].interval())
	if n := len(fd.callsWith("exec ")); n != 1 {
		t.Fatalf("%d pre_snapshot commands started while the first still runs", n)
	}
	// Docker cannot tell: the command counts as still running.
	fd.mu.Lock()
	fd.execRunningErr = &docker.Error{Reason: docker.ReasonDaemonError}
	fd.mu.Unlock()
	fd.execDone()
	time.Sleep(10 * spec.Volumes[0].interval())
	if n := len(fd.callsWith("exec ")); n != 1 {
		t.Fatalf("%d pre_snapshot commands started while Docker could not tell whether the first runs", n)
	}
	fd.mu.Lock()
	fd.execRunningErr = nil
	fd.mu.Unlock()
	h.waitFor("a new pre_snapshot", func() bool { return len(fd.callsWith("exec ")) > 1 })
}

// A volume whose lease is lost keeps its working copy (marked retained);
// the grace period deletes the instance's other trees but keeps it while
// the definition is in the document, and lets it go once the definition
// left.
func TestRetainedVolumeOutlivesTheGracePeriod(t *testing.T) {
	prevTTL, prevRenew := areaLeaseTTL, areaLeaseRenew
	areaLeaseTTL, areaLeaseRenew = time.Second, 100*time.Millisecond
	t.Cleanup(func() { areaLeaseTTL, areaLeaseRenew = prevTTL, prevRenew })
	fd := newFakeDocker()
	h, dir := volumeHarness(t, fd)
	vl := newVolumeListener(t, fd)
	def := mcpSpec("mc", 3)
	def.Volumes = []VolumeSpec{{Name: "data", MountPath: testVolumeMount, Pause: true, SyncIntervalSeconds: 3600}}
	h.r.Apply(docOf(def))
	key := ikey(1)
	iid := InstanceID("mc", key)
	a := testVolume(vl.srv, true).area()
	a.LeaseHolder, a.IntervalSeconds = "srv_wl/mc/u1/"+key, 3600
	res := h.ensureWithAreas("mc", key, []InstanceArea{a})
	if res.err != nil {
		t.Fatal(res.err)
	}
	res.release()
	unpushed := filepath.Join(volDir(dir, iid, testAreaB), "unpushed")
	if err := os.WriteFile(unpushed, []byte("only here"), 0o600); err != nil {
		t.Fatal(err)
	}
	set := volumeSet(t, h, iid)
	vl.failRenew.Store(true)
	h.waitFor("the copy given up with its lease", set.isFinished)
	if !exists(filepath.Join(dir, iid, testAreaB, retainedMarker)) {
		t.Fatal("a volume given up with unpushed changes is not marked retained")
	}
	vl.failRenew.Store(false)
	if err := h.r.StopInstance(context.Background(), "mc", key); err != nil && !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	h.waitInstanceGone("mc", key)
	h.adv(61 * time.Minute)
	h.settled()
	h.r.call(func() {})
	if !exists(unpushed) {
		t.Fatal("unpushed volume changes were deleted with the grace period")
	}
	h.r.Apply(docOf())
	h.settled()
	h.adv(61 * time.Minute)
	h.waitFor("the retained volume deleted with its definition", func() bool { return !exists(filepath.Join(dir, iid)) })
}

// perUserVolumeArea is the volume entry of instance key of user u.
func perUserVolumeArea(srv *httptest.Server, u, key string) InstanceArea {
	a := testVolume(srv, true).area()
	a.LeaseHolder = "srv_wl/mc/" + u + "/" + key
	return a
}

// One user's volume follows the user across instance keys (a rotated
// credential): a start under a new key stops the instance that holds the
// volume first -- its final push, clean mark and lease release -- and then
// starts with everything the old one wrote.
func TestPerUserVolumeMovesToTheNewInstanceKey(t *testing.T) {
	fd := newFakeDocker()
	h, dir := volumeHarness(t, fd)
	vl := newVolumeListener(t, fd)
	def := mcpSpec("mc", 3)
	def.Volumes = []VolumeSpec{{Name: "data", MountPath: testVolumeMount, Pause: true, SyncIntervalSeconds: 3600}}
	h.r.Apply(docOf(def))
	k1, k2 := ikey(1), ikey(2)
	res := h.ensureWithAreas("mc", k1, []InstanceArea{perUserVolumeArea(vl.srv, "u1", k1)})
	if res.err != nil {
		t.Fatal(res.err)
	}
	res.release()
	if err := os.WriteFile(filepath.Join(volDir(dir, InstanceID("mc", k1), testAreaB), "notes"), []byte("from key 1"), 0o600); err != nil {
		t.Fatal(err)
	}
	res = h.ensureWithAreas("mc", k2, []InstanceArea{perUserVolumeArea(vl.srv, "u1", k2)})
	if !errors.Is(res.err, ErrUnavailable{Reason: ReasonInstanceStopping}) {
		t.Fatalf("start under the new key while the old one holds the volume: %v", res.err)
	}
	h.waitInstanceGone("mc", k1)
	h.waitFor("the new instance", func() bool {
		res = h.ensureWithAreas("mc", k2, []InstanceArea{perUserVolumeArea(vl.srv, "u1", k2)})
		return res.err == nil
	})
	defer res.release()
	got, err := os.ReadFile(filepath.Join(volDir(dir, InstanceID("mc", k2), testAreaB), "notes"))
	if err != nil || string(got) != "from key 1" {
		t.Fatalf("the new instance's volume: %q, %v", got, err)
	}
	lease, err := volumeClient(t, vl.srv).Lease(context.Background())
	if err != nil || lease.Holder != "srv_wl/mc/u1/"+k2 {
		t.Fatalf("lease %+v, %v", lease, err)
	}
}

// A retained working copy of another instance key (its final push never
// made) is moved over to the new instance of the same volume area, which
// pushes it.
func TestRetainedVolumeMovesToTheNewInstanceKey(t *testing.T) {
	fd := newFakeDocker()
	h, dir := volumeHarness(t, fd)
	vl := newVolumeListener(t, fd)
	def := mcpSpec("mc", 3)
	def.Volumes = []VolumeSpec{{Name: "data", MountPath: testVolumeMount, Pause: true, SyncIntervalSeconds: 3600}}
	h.r.Apply(docOf(def))
	k1, k2 := ikey(1), ikey(2)
	old := filepath.Join(dir, InstanceID("mc", k1), testAreaB)
	if err := os.MkdirAll(filepath.Join(old, "vol"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(old, "vol", "kept"), []byte("never pushed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(old, retainedMarker), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	res := h.ensureWithAreas("mc", k2, []InstanceArea{perUserVolumeArea(vl.srv, "u1", k2)})
	if res.err != nil {
		t.Fatal(res.err)
	}
	res.release()
	if got, err := os.ReadFile(filepath.Join(volDir(dir, InstanceID("mc", k2), testAreaB), "kept")); err != nil || string(got) != "never pushed" {
		t.Fatalf("moved over: %q, %v", got, err)
	}
	if exists(old) {
		t.Fatal("the retained copy is still under the old key")
	}
	if err := h.r.StopInstance(context.Background(), "mc", k2); err != nil {
		t.Fatal(err)
	}
	h.waitInstanceGone("mc", k2)
	h.waitFor("the kept change pushed", func() bool {
		tree, err := volumeClient(t, vl.srv).LoadTree(context.Background())
		return err == nil && tree.Nodes["/kept"].Size == int64(len("never pushed"))
	})
	if exists(filepath.Join(dir, InstanceID("mc", k2), testAreaB, retainedMarker)) {
		t.Fatal("the marker outlived the push")
	}
}

// A retained volume a previous process left is kept until the first
// document tells whether its definition is still wanted: then it gets the
// grace period when it is not, and stays when it is.
func TestRetainedLeftoverFollowsTheFirstDocument(t *testing.T) {
	dir := t.TempDir()
	mk := func(iid string) string {
		t.Helper()
		area := filepath.Join(dir, iid, testAreaB)
		if err := os.MkdirAll(filepath.Join(area, "vol"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(area, retainedMarker), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return area
	}
	wanted, orphan := mk(InstanceID("mc", ikey(1))), mk(InstanceID("gone", ikey(1)))
	fd := newFakeDocker()
	h := newHarness(t, fd, func(o *Options) { o.AreasDir, o.AreaGrace = dir, time.Hour })
	h.r.call(func() {})
	h.adv(61 * time.Minute)
	h.settled()
	if !exists(wanted) || !exists(orphan) {
		t.Fatal("a retained volume went before the first document")
	}
	def := mcpSpec("mc", 3)
	def.Volumes = []VolumeSpec{{Name: "data", MountPath: testVolumeMount, Pause: true, SyncIntervalSeconds: 60}}
	h.r.Apply(docOf(def))
	h.settled()
	h.adv(61 * time.Minute)
	h.waitFor("the orphan deleted", func() bool { return !exists(filepath.Dir(orphan)) })
	if !exists(wanted) {
		t.Fatal("a retained volume of a definition in the document was deleted")
	}
}

// An entry that vanished since the walk listed it is gone, not a failure;
// any other failure keeps the entry and its subtree and fails the mirror.
func TestMirrorFailKeepsAllButVanished(t *testing.T) {
	m := &mirror{}
	m.fail("tmp/journal", fs.ErrNotExist)
	if m.err != nil || m.isKept("tmp/journal") {
		t.Fatalf("a vanished entry failed the mirror (%v) or was kept", m.err)
	}
	m.fail("data", fs.ErrPermission)
	if !errors.Is(m.err, fs.ErrPermission) || !m.isKept("data") || !m.isKept("data/base/1") || m.isKept("database") {
		t.Fatalf("an unreadable entry: err %v, kept %v", m.err, m.kept)
	}
	m = &mirror{}
	if m.fail(".", fs.ErrNotExist); m.err == nil || !m.isKept("anything") {
		t.Fatal("a vanished root must keep the whole staging tree")
	}
}

// markRetained makes <dir>/<iid>/<area> a retained volume directory marked
// at marked.
func markRetained(t *testing.T, dir, iid, area string, marked time.Time) string {
	t.Helper()
	p := filepath.Join(dir, iid, area)
	if err := os.MkdirAll(filepath.Join(p, "vol"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p, "vol", "f"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := filepath.Join(p, retainedMarker)
	if err := os.WriteFile(m, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(m, marked, marked); err != nil {
		t.Fatal(err)
	}
	return p
}

// perUserVolumeDef is a per_user definition with one volume whose document
// lists ids as its live volume areas.
func perUserVolumeDef(ids []string) ContainerSpec {
	def := mcpSpec("mc", 3)
	def.Volumes = []VolumeSpec{{Name: "data", MountPath: testVolumeMount, Pause: true, SyncIntervalSeconds: 60}}
	def.VolumeAreaIDs = ids
	return def
}

// A retained volume directory stays while the document lists its area
// among the definition's live volume areas, and goes with the grace period
// once the list no longer does (the area was deleted: a deleted user's).
func TestRetainedVolumeGoesWhenItsAreaIsNoLongerListed(t *testing.T) {
	dir := t.TempDir()
	fd := newFakeDocker()
	h := newHarness(t, fd, func(o *Options) { o.AreasDir, o.AreaGrace = dir, time.Hour })
	kept := markRetained(t, dir, InstanceID("mc", ikey(1)), testAreaB, h.clk.Now())
	other := markRetained(t, dir, InstanceID("mc", ikey(2)), testAreaA, h.clk.Now())
	h.r.Apply(docOf(perUserVolumeDef([]string{testAreaA, testAreaB})))
	h.settled()
	h.adv(61 * time.Minute)
	h.settled()
	if !exists(kept) || !exists(other) {
		t.Fatal("a retained volume of a listed area was deleted")
	}
	h.r.Apply(docOf(perUserVolumeDef([]string{testAreaA})))
	h.settled()
	h.adv(59 * time.Minute)
	h.settled()
	if !exists(kept) {
		t.Fatal("deleted before the grace period")
	}
	h.adv(2 * time.Minute)
	h.waitFor("the unlisted volume deleted", func() bool { return !exists(filepath.Dir(kept)) })
	if !exists(other) {
		t.Fatal("the volume of a listed area went with it")
	}
	// Not listed at all (an older gateway): kept by age only.
	h.r.Apply(docOf(perUserVolumeDef(nil)))
	h.settled()
	h.adv(61 * time.Minute)
	h.settled()
	if !exists(other) {
		t.Fatal("a volume was deleted without a list")
	}
}

// A retained volume directory goes after volumeRetainMax (the gateway's
// purge window) even while its area is listed.
func TestRetainedVolumeAgeCap(t *testing.T) {
	dir := t.TempDir()
	fd := newFakeDocker()
	h := newHarness(t, fd, func(o *Options) { o.AreasDir, o.AreaGrace = dir, time.Hour })
	old := markRetained(t, dir, InstanceID("mc", ikey(1)), testAreaB, h.clk.Now().Add(-volumeRetainMax-time.Hour))
	young := markRetained(t, dir, InstanceID("mc", ikey(2)), testAreaA, h.clk.Now().Add(-volumeRetainMax+3*time.Hour))
	h.r.Apply(docOf(perUserVolumeDef([]string{testAreaA, testAreaB})))
	h.settled()
	h.adv(61 * time.Minute)
	h.waitFor("the old volume deleted", func() bool { return !exists(filepath.Dir(old)) })
	if !exists(young) {
		t.Fatal("a young retained volume was deleted")
	}
	// The hourly sweep finds it once it is past the cap too.
	h.adv(3 * time.Hour)
	h.adv(2 * time.Hour)
	h.waitFor("the volume deleted once past the cap", func() bool { return !exists(filepath.Dir(young)) })
}

// A start that fails part-way gives up the volumes it had opened without
// marking them: a freshly restored volume holds nothing the area lacks.
func TestPartialOpenFailureRetainsNothing(t *testing.T) {
	prev := areaPullWindow
	areaPullWindow = 200 * time.Millisecond
	t.Cleanup(func() { areaPullWindow = prev })
	fd := newFakeDocker()
	h, dir := volumeHarness(t, fd)
	vl := newVolumeListener(t, fd)
	seedVolume(t, vl.srv, "restored.txt", "from the area")
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	def := mcpSpec("mc", 3)
	def.Volumes = []VolumeSpec{
		{Name: "data", MountPath: testVolumeMount, Pause: true, SyncIntervalSeconds: 60},
		{Name: "logs", MountPath: "/var/log/app", Pause: true, SyncIntervalSeconds: 60},
	}
	h.r.Apply(docOf(def))
	key := ikey(1)
	good := perUserVolumeArea(vl.srv, "u1", key)
	bad := perUserVolumeArea(dead, "u1", key)
	bad.AreaID, bad.VolumeName, bad.MountPath, bad.Writer = testAreaA, "logs", "/var/log/app", "volume logs"
	res := h.ensureWithAreas("mc", key, []InstanceArea{good, bad})
	if res.err == nil {
		res.release()
		t.Fatal("the start with an unreachable volume succeeded")
	}
	iid := InstanceID("mc", key)
	if !exists(filepath.Join(volDir(dir, iid, testAreaB), "restored.txt")) {
		t.Fatal("the first volume was never opened: the test proves nothing")
	}
	h.settled()
	if exists(filepath.Join(dir, iid, testAreaB, retainedMarker)) {
		t.Fatal("a freshly restored volume was marked retained")
	}
}

// A retained volume is moved to another instance only under its directory
// lock, and only while still marked: a grace delete that won the lock
// leaves nothing to move.
func TestRetainedMoveWaitsForTheDirectoryLock(t *testing.T) {
	fd := newFakeDocker()
	h, dir := volumeHarness(t, fd)
	from, to := InstanceID("mc", ikey(1)), InstanceID("mc", ikey(2))
	src := markRetained(t, dir, from, testAreaB, h.clk.Now())
	unlock := h.r.areas.lockDir(from)
	moved := make(chan bool, 1)
	go func() { moved <- h.r.moveRetained(to, from, testAreaB) }()
	select {
	case <-moved:
		t.Fatal("moved while the directory was locked")
	case <-time.After(100 * time.Millisecond):
	}
	if err := os.RemoveAll(filepath.Join(dir, from)); err != nil { // the delete that held the lock
		t.Fatal(err)
	}
	unlock()
	if <-moved {
		t.Fatal("moved a directory the delete had removed")
	}
	if exists(filepath.Join(dir, to, testAreaB)) || exists(src) {
		t.Fatal("a partial directory was moved")
	}
}

// restoreVolumeArea does what an admin restore leaves behind: it takes the
// area's lease as the gateway, replaces the area's content by one file and
// puts the "restored" mark at the new head (a no-op restore, name "", only
// marks the head).
func restoreVolumeArea(t *testing.T, srv *httptest.Server, name, content string) uint64 {
	t.Helper()
	ctx := context.Background()
	cl := volumeClient(t, srv)
	var lease areaclient.Lease
	deadline := time.Now().Add(10 * time.Second)
	for {
		var err error
		if lease, err = cl.Acquire(ctx, "gateway-restore/test", time.Minute); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("acquire for the restore: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	dir := t.TempDir()
	cp, err := areasync.Open(dir, areasync.Spec{
		AreaID: testAreaB, Keys: cl.Keys(), Mode: areasync.ModeInterval, IntervalSeconds: 60, Writer: "admin restore",
		Targets: []areaclient.Target{{BaseURL: srv.URL, Secret: testAreaRW}},
		Epoch:   func() uint64 { return lease.Epoch },
	}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if err := cp.Pull(ctx); err != nil {
		t.Fatal(err)
	}
	if name != "" { // a restore that changes the area; "" is a no-op restore
		entries, _ := os.ReadDir(filepath.Join(dir, "work"))
		for _, e := range entries {
			_ = os.RemoveAll(filepath.Join(dir, "work", e.Name()))
		}
		if err := os.WriteFile(filepath.Join(dir, "work", name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := cp.Push(ctx); err != nil {
			t.Fatal(err)
		}
	}
	head, err := cp.Mark(ctx, areaclient.SnapshotNamed, areaclient.SnapshotRestored)
	if err != nil {
		t.Fatal(err)
	}
	if err := cp.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := cl.Release(ctx, lease.Epoch); err != nil {
		t.Fatal(err)
	}
	return head
}

// startRetainedVolume runs a volume instance whose lease then fails, so it
// keeps an unpushed file in its retained working copy; it returns the
// unpushed file's path and leaves the instance stopped.
func startRetainedVolume(t *testing.T, h *harness, vl *volumeListener, dir string) (key, unpushed string) {
	t.Helper()
	def := mcpSpec("mc", 3)
	def.Volumes = []VolumeSpec{{Name: "data", MountPath: testVolumeMount, Pause: true, SyncIntervalSeconds: 3600}}
	h.r.Apply(docOf(def))
	key = ikey(1)
	iid := InstanceID("mc", key)
	a := testVolume(vl.srv, true).area()
	a.LeaseHolder, a.IntervalSeconds = "srv_wl/mc/u1/"+key, 3600
	res := h.ensureWithAreas("mc", key, []InstanceArea{a})
	if res.err != nil {
		t.Fatal(res.err)
	}
	res.release()
	unpushed = filepath.Join(volDir(dir, iid, testAreaB), "unpushed")
	if err := os.WriteFile(unpushed, []byte("only here"), 0o600); err != nil {
		t.Fatal(err)
	}
	set := volumeSet(t, h, iid)
	vl.failRenew.Store(true)
	h.waitFor("the copy given up with its lease", set.isFinished)
	if !exists(filepath.Join(dir, iid, testAreaB, retainedMarker)) {
		t.Fatal("a volume given up with unpushed changes is not marked retained")
	}
	vl.failRenew.Store(false)
	if err := h.r.StopInstance(context.Background(), "mc", key); err != nil && !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	h.waitInstanceGone("mc", key)
	return key, unpushed
}

func fastLease(t *testing.T) {
	t.Helper()
	prevTTL, prevRenew := areaLeaseTTL, areaLeaseRenew
	areaLeaseTTL, areaLeaseRenew = time.Second, 100*time.Millisecond
	t.Cleanup(func() { areaLeaseTTL, areaLeaseRenew = prevTTL, prevRenew })
}

// A kept working copy that predates an admin restore of its area is dropped
// at the next start, not merged: merging would push its pre-restore changes
// on top of the restored state. The start runs the restored state and
// logs the drop (volume problem volume.retained_dropped).
func TestRetainedCopyBeforeARestoreIsDropped(t *testing.T) {
	fastLease(t)
	fd := newFakeDocker()
	h, dir := volumeHarness(t, fd)
	vl := newVolumeListener(t, fd)
	seedVolume(t, vl.srv, "before.txt", "old state")
	key, unpushed := startRetainedVolume(t, h, vl, dir)
	iid := InstanceID("mc", key)
	marker := filepath.Join(dir, iid, testAreaB, retainedMarker)
	if raw, err := os.ReadFile(marker); err != nil || strings.TrimSpace(string(raw)) == "" {
		t.Fatalf("the retained marker holds no base seq: %q, %v", raw, err)
	}
	restoreVolumeArea(t, vl.srv, "restored.txt", "restored state")

	a := testVolume(vl.srv, true).area()
	a.LeaseHolder, a.IntervalSeconds = "srv_wl/mc/u1/"+key, 3600
	res := h.ensureWithAreas("mc", key, []InstanceArea{a})
	if res.err != nil {
		t.Fatal(res.err)
	}
	defer res.release()
	vol := volDir(dir, iid, testAreaB)
	if got, err := os.ReadFile(filepath.Join(vol, "restored.txt")); err != nil || string(got) != "restored state" {
		t.Fatalf("restored file %q, %v", got, err)
	}
	if exists(unpushed) || exists(filepath.Join(vol, "before.txt")) {
		t.Fatalf("the kept copy was merged on top of the restored state: unpushed=%v before=%v", exists(unpushed), exists(filepath.Join(vol, "before.txt")))
	}
	// The new copy is marked from its open on, with the restored mark's
	// generation: the dropped copy's older generation is gone.
	if raw, err := os.ReadFile(marker); err != nil || string(raw) == "0" {
		t.Fatalf("the reopened copy's marker = %q, %v; want the restored generation", raw, err)
	}
}

// A restore the kept copy already knows about (the copy was made after it)
// does not drop it: only a "restored" mark newer than its base does.
func TestRetainedCopyAfterARestoreIsMerged(t *testing.T) {
	fastLease(t)
	fd := newFakeDocker()
	h, dir := volumeHarness(t, fd)
	vl := newVolumeListener(t, fd)
	seedVolume(t, vl.srv, "before.txt", "old state")
	restoreVolumeArea(t, vl.srv, "restored.txt", "restored state")
	key, unpushed := startRetainedVolume(t, h, vl, dir)
	iid := InstanceID("mc", key)

	a := testVolume(vl.srv, true).area()
	a.LeaseHolder, a.IntervalSeconds = "srv_wl/mc/u1/"+key, 3600
	res := h.ensureWithAreas("mc", key, []InstanceArea{a})
	if res.err != nil {
		t.Fatal(res.err)
	}
	defer res.release()
	if !exists(filepath.Join(volDir(dir, iid, testAreaB), "unpushed")) {
		t.Fatalf("a copy newer than the restore was dropped (%s)", unpushed)
	}
}

// A container that left the document while its volume still waits for the
// final push is reported as stopping, not dropped from the report: the old
// run still holds the volume's lease, and a gateway reading the container as
// gone would break the lease under the final push. The report drops it once
// the areas are closed.
func TestRemovedContainerWithOpenVolumeIsReportedStopping(t *testing.T) {
	fastAreaRetries(t)
	fd := newFakeDocker()
	h, dir := volumeHarness(t, fd)
	vl := newVolumeListener(t, fd)
	h.r.Apply(docOf(volumeSpec(vl.srv, true)))
	h.waitState("vc", StateRunning)
	if err := os.WriteFile(filepath.Join(volDir(dir, "vc", testAreaB), "late.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	vl.failPush.Store(true)

	h.r.Apply(docOf()) // the container is moved or deleted
	h.waitFor("the container to stop", func() bool { return fd.byName("op-wl-vc") == nil })
	// The final push cannot be made: the container stays in the report.
	for range 10 {
		st, ok := h.status("vc")
		if !ok || st.State != StateStopping {
			t.Fatalf("a removed container with an open volume is reported %+v (listed %v), want stopping", st, ok)
		}
		time.Sleep(30 * time.Millisecond)
	}
	if l, err := volumeClient(t, vl.srv).Lease(context.Background()); err != nil || l.Holder == "" {
		t.Fatalf("the keeper dropped the lease before the push: %+v %v", l, err)
	}
	vl.failPush.Store(false)
	h.waitFor("the final push and the report to drop the container", func() bool {
		_, ok := h.status("vc")
		return !ok
	})
	if l, err := volumeClient(t, vl.srv).Lease(context.Background()); err != nil || l.Holder != "" {
		t.Fatalf("the lease after the final push: %+v %v", l, err)
	}
}

// A restore that changes nothing (to the very state the kept copy started
// from) is still a restore: its mark is new, so the kept copy is dropped.
func TestRetainedCopyBeforeANoOpRestoreIsDropped(t *testing.T) {
	fastLease(t)
	fd := newFakeDocker()
	h, dir := volumeHarness(t, fd)
	vl := newVolumeListener(t, fd)
	seedVolume(t, vl.srv, "before.txt", "old state")
	key, unpushed := startRetainedVolume(t, h, vl, dir)
	iid := InstanceID("mc", key)
	restoreVolumeArea(t, vl.srv, "", "")

	a := testVolume(vl.srv, true).area()
	a.LeaseHolder, a.IntervalSeconds = "srv_wl/mc/u1/"+key, 3600
	res := h.ensureWithAreas("mc", key, []InstanceArea{a})
	if res.err != nil {
		t.Fatal(res.err)
	}
	defer res.release()
	vol := volDir(dir, iid, testAreaB)
	if exists(unpushed) {
		t.Fatal("the kept copy was merged after a no-op restore")
	}
	if got, err := os.ReadFile(filepath.Join(vol, "before.txt")); err != nil || string(got) != "old state" {
		t.Fatalf("the area's state %q, %v", got, err)
	}
}

// A copy opened after a restore saw its mark: its unpushed changes are kept
// (even though the restore's seq is at or below the copy's base).
func TestRetainedCopyOpenedAfterARestoreKeepsItsChangesAcrossRestarts(t *testing.T) {
	fastLease(t)
	fd := newFakeDocker()
	h, dir := volumeHarness(t, fd)
	vl := newVolumeListener(t, fd)
	seedVolume(t, vl.srv, "before.txt", "old state")
	restoreVolumeArea(t, vl.srv, "", "") // a no-op restore before the copy opens
	key, unpushed := startRetainedVolume(t, h, vl, dir)
	iid := InstanceID("mc", key)
	marker := filepath.Join(dir, iid, testAreaB, retainedMarker)
	if raw, err := os.ReadFile(marker); err != nil || strings.TrimSpace(string(raw)) == "0" || strings.TrimSpace(string(raw)) == "" {
		t.Fatalf("the marker should name the restored mark's generation: %q, %v", raw, err)
	}
	a := testVolume(vl.srv, true).area()
	a.LeaseHolder, a.IntervalSeconds = "srv_wl/mc/u1/"+key, 3600
	res := h.ensureWithAreas("mc", key, []InstanceArea{a})
	if res.err != nil {
		t.Fatal(res.err)
	}
	defer res.release()
	if !exists(unpushed) {
		t.Fatal("a copy that saw the restore lost its changes")
	}
}

// A container of a definition with volumes that outlived the previous agent
// process (a crash) is never adopted: adopted, it would run on its vol/ tree
// with no lease, no snapshots and no final push. It is stopped with grace
// and removed, and the next start stages what it wrote before the crash and
// pushes it under the volume's lease.
func TestVolumeContainerIsNeverAdopted(t *testing.T) {
	fd := newFakeDocker()
	dir := t.TempDir()
	vl := newVolumeListener(t, fd)
	spec := volumeSpec(vl.srv, true)
	fd.seed(&fakeCtr{
		id: "crashed-run", name: "op-wl-vc", image: testImage, network: "op-wl-vc", running: true, port: 41001,
		labels: map[string]string{"op.workload": "1", "op.workload.container": "vc", "op.workload.spec": spec.SpecHash},
	})
	vol := volDir(dir, "vc", testAreaB)
	if err := os.MkdirAll(vol, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vol, "before-crash.txt"), []byte("written by the old run"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, fd, func(o *Options) { o.AreasDir, o.AreaGrace = dir, time.Hour })
	h.r.Apply(docOf(spec))
	st := h.waitState("vc", StateRunning)
	if st.DockerID == "crashed-run" {
		t.Fatal("a container with volumes was adopted")
	}
	calls := fd.allCalls()
	stop, remove := slices.Index(calls, "stop crashed-run"), slices.Index(calls, "remove crashed-run")
	if stop < 0 || remove < stop {
		t.Fatalf("the old run was not stopped with grace before its removal: %v", calls)
	}
	if got, err := os.ReadFile(filepath.Join(vol, "before-crash.txt")); err != nil || string(got) != "written by the old run" {
		t.Fatalf("the new run's volume: %q, %v", got, err)
	}
	cl := volumeClient(t, vl.srv)
	h.r.Apply(docOf())
	h.waitFor("the pre-crash file pushed", func() bool {
		tree, err := cl.LoadTree(context.Background())
		return err == nil && tree.Nodes["/before-crash.txt"].Size == int64(len("written by the old run"))
	})
}

// A container that crashes while its volume's final push cannot be made yet
// is reported as stopping, never crashed, until the push lands: the gateway
// reads a crash as a lost instance and breaks the volume's lease, which would
// cut the final push short. Once the set finished, the real state shows.
func TestCrashWithPendingFinalPushIsReportedStopping(t *testing.T) {
	fastAreaRetries(t)
	fd := newFakeDocker()
	h, dir := volumeHarness(t, fd)
	vl := newVolumeListener(t, fd)
	h.r.Apply(docOf(volumeSpec(vl.srv, true)))
	st := h.waitState("vc", StateRunning)
	if err := os.WriteFile(filepath.Join(volDir(dir, "vc", testAreaB), "late.txt"), []byte("before the crash"), 0o600); err != nil {
		t.Fatal(err)
	}
	vl.failPush.Store(true)
	h.waitFor("no inspect in flight", func() bool {
		var busy bool
		h.r.call(func() { busy = h.r.ctrs["vc"].inspectBusy })
		return !busy
	})
	fd.crash(st.DockerID, 3)
	h.adv(monitorInterval)
	h.waitFor("the crash seen", func() bool { return slices.Contains(fd.allCalls(), "stop "+st.DockerID) })
	for range 10 {
		got, ok := h.status("vc")
		if !ok || got.State != StateStopping {
			t.Fatalf("a crashed container with a pending final push is reported %+v, want stopping", got)
		}
		time.Sleep(30 * time.Millisecond)
	}
	cl := volumeClient(t, vl.srv)
	if l, err := cl.Lease(context.Background()); err != nil || l.Holder != testVolumeHolder {
		t.Fatalf("the lease during the pending push: %+v %v", l, err)
	}
	vl.failPush.Store(false)
	h.waitFor("the final push", func() bool {
		tree, err := cl.LoadTree(context.Background())
		return err == nil && tree.Nodes["/late.txt"].Size == int64(len("before the crash"))
	})
	h.waitFor("the real state once the set finished", func() bool {
		got, ok := h.status("vc")
		return ok && got.State == StateBackoff
	})
}

// An agent that stops while a per-user volume's final push cannot be made
// marks the volume retained (synced to disk): the next agent process gives
// the leftover instance directory the grace period, keeps the volume past
// it, and the user's next instance merges the kept changes and pushes them.
func TestShutdownWithFailedFinalPushKeepsTheVolumeAcrossRestart(t *testing.T) {
	fd := newFakeDocker()
	dir := t.TempDir()
	vl := newVolumeListener(t, fd)
	def := mcpSpec("mc", 3)
	def.Volumes = []VolumeSpec{{Name: "data", MountPath: testVolumeMount, Pause: true, SyncIntervalSeconds: 3600}}
	key := ikey(1)
	iid := InstanceID("mc", key)
	area := func() InstanceArea {
		a := perUserVolumeArea(vl.srv, "u1", key)
		a.IntervalSeconds = 3600
		return a
	}
	h := newHarness(t, fd, func(o *Options) { o.AreasDir, o.AreaGrace = dir, time.Hour })
	h.r.Apply(docOf(def))
	res := h.ensureWithAreas("mc", key, []InstanceArea{area()})
	if res.err != nil {
		t.Fatal(res.err)
	}
	res.release()
	if err := os.WriteFile(filepath.Join(volDir(dir, iid, testAreaB), "unpushed"), []byte("only here"), 0o600); err != nil {
		t.Fatal(err)
	}
	vl.failPush.Store(true)
	h.r.Close()
	if !exists(filepath.Join(dir, iid, testAreaB, retainedMarker)) {
		t.Fatal("a volume whose final push failed at shutdown is not marked retained")
	}
	vl.failPush.Store(false)

	// The next agent process.
	h2 := newHarness(t, fd, func(o *Options) { o.AreasDir, o.AreaGrace = dir, time.Hour })
	h2.r.Apply(docOf(def))
	h2.settled()
	h2.adv(61 * time.Minute)
	h2.settled()
	h2.r.call(func() {})
	if got, err := os.ReadFile(filepath.Join(volDir(dir, iid, testAreaB), "unpushed")); err != nil || string(got) != "only here" {
		t.Fatalf("the kept volume after the restart and the grace period: %q, %v", got, err)
	}
	res = h2.ensureWithAreas("mc", key, []InstanceArea{area()})
	if res.err != nil {
		t.Fatal(res.err)
	}
	res.release()
	if err := h2.r.StopInstance(context.Background(), "mc", key); err != nil {
		t.Fatal(err)
	}
	h2.waitInstanceGone("mc", key)
	h2.waitFor("the kept change pushed", func() bool {
		tree, err := volumeClient(t, vl.srv).LoadTree(context.Background())
		return err == nil && tree.Nodes["/unpushed"].Size == int64(len("only here"))
	})
}

// crashCopy copies the tree at src to dst as it is on disk at this moment,
// modification times included: what a crash of the agent or the host would
// leave behind for the next agent process.
func crashCopy(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, name)
		if err != nil {
			return err
		}
		to := filepath.Join(dst, rel)
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(to, 0o700)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		raw, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		if err := os.WriteFile(to, raw, fi.Mode().Perm()); err != nil {
			return err
		}
		return os.Chtimes(to, fi.ModTime(), fi.ModTime())
	})
	if err != nil {
		t.Fatal(err)
	}
}

// crashedVolume runs a per-user volume instance, pushes file "pushed.txt"
// with one interval snapshot, writes "late.txt" after it and returns the
// disk as a crash right then leaves it (in a new directory), with the
// instance's key. before runs just before the interval snapshot. The first
// agent is then shut down with failing pushes, so the area never gets
// late.txt from it.
func crashedVolume(t *testing.T, vl *volumeListener, def ContainerSpec, area func(string) InstanceArea, before func(marker string)) (crashed, key string) {
	t.Helper()
	fd := newFakeDocker()
	dir := t.TempDir()
	key = ikey(1)
	iid := InstanceID("mc", key)
	h := newHarness(t, fd, func(o *Options) { o.AreasDir, o.AreaGrace = dir, time.Hour })
	h.r.Apply(docOf(def))
	res := h.ensureWithAreas("mc", key, []InstanceArea{area(key)})
	if res.err != nil {
		t.Fatal(res.err)
	}
	res.release()
	vol := volDir(dir, iid, testAreaB)
	if err := os.WriteFile(filepath.Join(vol, "pushed.txt"), []byte("in the area"), 0o600); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, iid, testAreaB, retainedMarker)
	if before != nil {
		before(marker)
	}
	set := volumeSet(t, h, iid)
	h.r.volumeSnapshot(context.Background(), set, 0) // one interval
	tree, err := volumeClient(t, vl.srv).LoadTree(context.Background())
	if err != nil || tree.Nodes["/pushed.txt"].Size != int64(len("in the area")) {
		t.Fatalf("the interval did not push: %v", err)
	}
	if err := os.WriteFile(filepath.Join(vol, "late.txt"), []byte("after the interval"), 0o600); err != nil {
		t.Fatal(err)
	}
	crashed = t.TempDir()
	crashCopy(t, dir, crashed)
	vl.failPush.Store(true)
	h.r.Close()
	vl.failPush.Store(false)
	return crashed, key
}

// A crash of the agent or the host after a volume's last interval push
// keeps what was written since: the copy is marked from its open on, so the
// next agent process keeps the per-user instance's directory past the grace
// period, and the user's next instance merges the late change and pushes it.
func TestCrashAfterTheIntervalKeepsTheLateChanges(t *testing.T) {
	fastLease(t)
	fd := newFakeDocker()
	vl := newVolumeListener(t, fd)
	def := mcpSpec("mc", 3)
	def.Volumes = []VolumeSpec{{Name: "data", MountPath: testVolumeMount, Pause: true, SyncIntervalSeconds: 3600}}
	area := func(key string) InstanceArea {
		a := perUserVolumeArea(vl.srv, "u1", key)
		a.IntervalSeconds = 3600
		return a
	}
	dir, key := crashedVolume(t, vl, def, area, nil)
	iid := InstanceID("mc", key)
	if !exists(filepath.Join(dir, iid, testAreaB, retainedMarker)) {
		t.Fatal("a running volume after a clean interval push is not marked: a crash would lose its later changes")
	}

	h2 := newHarness(t, newFakeDocker(), func(o *Options) { o.AreasDir, o.AreaGrace = dir, time.Hour })
	h2.r.Apply(docOf(def))
	h2.settled()
	h2.adv(61 * time.Minute)
	h2.settled()
	h2.r.call(func() {})
	if got, err := os.ReadFile(filepath.Join(volDir(dir, iid, testAreaB), "late.txt")); err != nil || string(got) != "after the interval" {
		t.Fatalf("the late change after the restart and the grace period: %q, %v", got, err)
	}
	res := h2.ensureWithAreas("mc", key, []InstanceArea{area(key)})
	if res.err != nil {
		t.Fatal(res.err)
	}
	res.release()
	if err := h2.r.StopInstance(context.Background(), "mc", key); err != nil {
		t.Fatal(err)
	}
	h2.waitInstanceGone("mc", key)
	h2.waitFor("the late change pushed", func() bool {
		tree, err := volumeClient(t, vl.srv).LoadTree(context.Background())
		return err == nil && tree.Nodes["/late.txt"].Size == int64(len("after the interval"))
	})
}

// The age cap of a kept volume counts from the marker's last refresh: every
// interval refreshes it, so a volume that ran for longer than the cap is
// still kept after a crash.
func TestRetainedAgeCountsFromTheLastRefresh(t *testing.T) {
	fastLease(t)
	fd := newFakeDocker()
	vl := newVolumeListener(t, fd)
	def := mcpSpec("mc", 3)
	def.Volumes = []VolumeSpec{{Name: "data", MountPath: testVolumeMount, Pause: true, SyncIntervalSeconds: 3600}}
	area := func(key string) InstanceArea {
		a := perUserVolumeArea(vl.srv, "u1", key)
		a.IntervalSeconds = 3600
		return a
	}
	// The open was long ago: older than the cap, then an interval ran.
	old := newFakeClock().Now().Add(-volumeRetainMax - 24*time.Hour)
	dir, key := crashedVolume(t, vl, def, area, func(marker string) {
		if err := os.Chtimes(marker, old, old); err != nil {
			t.Fatal(err)
		}
	})
	iid := InstanceID("mc", key)
	h2 := newHarness(t, newFakeDocker(), func(o *Options) { o.AreasDir, o.AreaGrace = dir, time.Hour })
	h2.r.Apply(docOf(def))
	h2.settled()
	h2.adv(61 * time.Minute)
	h2.settled()
	h2.r.call(func() {})
	if !exists(filepath.Join(volDir(dir, iid, testAreaB), "late.txt")) {
		t.Fatal("a volume refreshed by its last interval went with the age cap of its open")
	}
}

// A volume is marked while its copy is open and unmarked only by a clean
// final close: a successful final push with nothing pending.
func TestCleanCloseRemovesTheVolumeMarker(t *testing.T) {
	fastVolumes(t)
	fd := newFakeDocker()
	h, dir := volumeHarness(t, fd)
	vl := newVolumeListener(t, fd)
	h.r.Apply(docOf(volumeSpec(vl.srv, true)))
	h.waitState("vc", StateRunning)
	marker := filepath.Join(dir, "vc", testAreaB, retainedMarker)
	if !exists(marker) {
		t.Fatal("an open volume is not marked")
	}
	if err := os.WriteFile(filepath.Join(volDir(dir, "vc", testAreaB), "f.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cl := volumeClient(t, vl.srv)
	h.waitFor("an interval push", func() bool {
		tree, err := cl.LoadTree(context.Background())
		return err == nil && tree.Nodes["/f.txt"].Size == 1
	})
	time.Sleep(50 * time.Millisecond) // a few more clean intervals
	if !exists(marker) {
		t.Fatal("a clean interval push removed the marker of a running volume")
	}
	set := volumeSet(t, h, "vc")
	h.r.Apply(docOf())
	h.waitFor("the clean close", set.isFinished)
	if exists(marker) {
		t.Fatal("a clean final close left the volume marked")
	}
}

// A restore that runs while a start waits for the volume's lease (the
// restore holds it) is seen under the lease: the kept copy that predates it
// is dropped, not merged on top of the restored state.
func TestRestoreWhileTheStartWaitsForTheLeaseDropsTheKeptCopy(t *testing.T) {
	fastLease(t)
	shortLeasedWindow(t, 10*time.Second)
	fd := newFakeDocker()
	h, dir := volumeHarness(t, fd)
	vl := newVolumeListener(t, fd)
	seedVolume(t, vl.srv, "before.txt", "old state")
	key, unpushed := startRetainedVolume(t, h, vl, dir)
	iid := InstanceID("mc", key)
	cl := volumeClient(t, vl.srv)
	var restoreLease areaclient.Lease
	h.waitFor("the restore's lease", func() bool {
		l, err := cl.Acquire(context.Background(), "gateway-restore/test", time.Minute)
		restoreLease = l
		return err == nil
	})

	a := testVolume(vl.srv, true).area()
	a.LeaseHolder, a.IntervalSeconds = "srv_wl/mc/u1/"+key, 3600
	started := make(chan instRes, 1)
	go func() { started <- h.ensureWithAreas("mc", key, []InstanceArea{a}) }()
	time.Sleep(400 * time.Millisecond) // the start is past its first lease tries
	if err := cl.Release(context.Background(), restoreLease.Epoch); err != nil {
		t.Fatal(err)
	}
	restoreVolumeArea(t, vl.srv, "restored.txt", "restored state")
	res := <-started
	if res.err != nil {
		t.Fatal(res.err)
	}
	defer res.release()
	vol := volDir(dir, iid, testAreaB)
	if got, err := os.ReadFile(filepath.Join(vol, "restored.txt")); err != nil || string(got) != "restored state" {
		t.Fatalf("restored file %q, %v", got, err)
	}
	if exists(unpushed) {
		t.Fatal("the kept copy was merged on top of a restore that ran while the start waited for the lease")
	}
	// The new copy is marked from its open on, with the restored mark's
	// generation: a crash now keeps it, and only a later restore drops it.
	if got, err := os.ReadFile(filepath.Join(dir, iid, testAreaB, retainedMarker)); err != nil || string(got) == "0" {
		t.Fatalf("the reopened copy's marker = %q, %v; want the restored generation", got, err)
	}
}

// The gateway sends no volume keys for an admin-stopped container. A
// running container switched to force_stop with such a document still makes
// its final push: the open set keeps the keys it opened with. The same
// key-less entry refuses a start with volume_unavailable.
func TestForceStopWithKeylessDocumentStillPushes(t *testing.T) {
	fd := newFakeDocker()
	h, dir := volumeHarness(t, fd)
	vl := newVolumeListener(t, fd)
	spec := volumeSpec(vl.srv, true)
	h.r.Apply(docOf(spec))
	h.waitState("vc", StateRunning)
	id := fd.byName("op-wl-vc").id
	if err := os.WriteFile(filepath.Join(volDir(dir, "vc", testAreaB), "last.txt"), []byte("bye"), 0o600); err != nil {
		t.Fatal(err)
	}
	stopped := spec
	stopped.AdminState = adminForceStop
	stopped.Volumes = []VolumeSpec{testVolume(vl.srv, true)}
	stopped.Volumes[0].DEK, stopped.Volumes[0].Secret, stopped.Volumes[0].Targets, stopped.Volumes[0].LeaseHolder = "", "", nil, ""
	h.r.Apply(docOf(stopped))
	h.waitFor("stop", func() bool { return !fd.has(id) })
	h.settled()
	if o := order(fd.allCalls()); !strings.Contains(o, "stop,push") {
		t.Fatalf("order %s, want stop,push", o)
	}
	if m := lastMark(t, volumeClient(t, vl.srv)); m.State != areaclient.SnapshotClean {
		t.Fatalf("last mark %+v, want clean", m)
	}
	// A start without keys is refused with volume_unavailable.
	started := stopped
	started.AdminState = ""
	h.r.Apply(docOf(started))
	h.waitFor("volume_unavailable", func() bool {
		st, ok := h.status("vc")
		return ok && st.Reason == ReasonVolumeUnavailable
	})
}
