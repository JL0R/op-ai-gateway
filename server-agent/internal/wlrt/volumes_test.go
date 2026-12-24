// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"context"
	"errors"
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
	hook := f.onPause
	f.mu.Unlock()
	if hook != nil {
		hook(id, false)
	}
	return nil
}

func (f *fakeDocker) Exec(_ context.Context, id string, cmd []string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("exec " + id + " " + strings.Join(cmd, " "))
	if f.ctrs[id] == nil {
		return 0, &docker.Error{Reason: docker.ReasonNotFound}
	}
	return f.execCode, nil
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
	pause := slices.Index(calls, "pause "+c.id)
	unpause := slices.Index(calls, "unpause "+c.id)
	if pause < 0 || unpause < pause || chunks < unpause {
		t.Fatalf("order %v: want pause, unpause, then chunks and push", calls)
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
	h, _ := volumeHarness(t, fd)
	vl := newVolumeListener(t, fd)
	h.r.Apply(docOf(volumeSpec(vl.srv, true)))
	h.waitState("vc", StateRunning)
	id := fd.byName("op-wl-vc").id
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
	must(mirrorTree(src, dst, nil))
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
	must(mirrorTree(src, dst, nil))
	fi2, _ := os.Stat(filepath.Join(dst, "a", "b", "f"))
	if inode(t, fi2) != ino {
		t.Fatal("an unchanged file was copied again")
	}
	if exists(filepath.Join(dst, "gone")) || !exists(filepath.Join(dst, "new")) {
		t.Fatal("removal or addition not mirrored")
	}
	must(os.WriteFile(filepath.Join(src, "a", "b", "f"), []byte("two!"), 0o640))
	must(mirrorTree(src, dst, nil))
	if got, _ := os.ReadFile(filepath.Join(dst, "a", "b", "f")); string(got) != "two!" {
		t.Fatalf("changed file %q", got)
	}
	entries, _ := os.ReadDir(outside)
	if len(entries) != 0 {
		t.Fatalf("the mirror wrote through the link: %v", entries)
	}
}
