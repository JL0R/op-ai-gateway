// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"op-ai-server-agent/internal/ocipull"
	"op-ai-server-agent/internal/vmproto"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type prepHarness struct {
	dir    string
	c      *rootfsCache
	l      *fakeLauncher
	g      *fakeGuest
	clk    *fakeClock
	cids   *cidAlloc
	puller *ocipull.Puller
}

func newPrepHarness(t *testing.T) *prepHarness {
	t.Helper()
	dir := t.TempDir()
	g := newFakeGuest()
	h := &prepHarness{dir: dir, g: g, l: &fakeLauncher{guest: g}, clk: newFakeClock(), cids: &cidAlloc{}}
	h.puller = ocipull.New(ocipull.Options{Dir: dir})
	h.c = newRootfsCache(dir, 64, rootfsDeps{
		puller: h.puller, launch: h.l, dial: g.dial, cids: h.cids,
		tools: func(context.Context) (Tools, string) { return fakeTools(), "" }, clk: h.clk,
	})
	return h
}

func (g *fakeGuest) setOnPrepare(f func(*guestSession, vmproto.PrepareConfig)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.onPrepare = f
}

func testDigest(n int) string { return fmt.Sprintf("sha256:%064x", n) }

func testImage(n int) ocipull.Image {
	return ocipull.Image{
		Digest: testDigest(0xa000 + n),
		Layers: []ocipull.Layer{
			{Digest: testDigest(0xb000 + n), MediaType: ocipull.MediaTypeOCILayerGzip, Size: 10},
			{Digest: testDigest(0xc000 + n), MediaType: ocipull.MediaTypeOCILayer, Size: 20},
		},
		Config:    ocipull.Config{Env: []string{fmt.Sprintf("N=%d", n)}, Cmd: []string{"/bin/app"}},
		RawConfig: []byte(fmt.Sprintf(`{"architecture":"amd64","config":{"Env":["N=%d"],"Cmd":["/bin/app"]}}`, n)),
	}
}

func hexOf(digest string) string { return strings.TrimPrefix(digest, "sha256:") }

func configDigest(img ocipull.Image) string {
	sum := sha256.Sum256(img.RawConfig)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (h *prepHarness) rootfsFile(img ocipull.Image, suffix string) string {
	return filepath.Join(h.dir, "rootfs", hexOf(img.Digest)+suffix)
}

type ensureResult struct {
	r   Rootfs
	err error
}

func (h *prepHarness) ensureAsync(ctx context.Context, img ocipull.Image) <-chan ensureResult {
	ch := make(chan ensureResult, 1)
	go func() {
		r, err := h.c.Ensure(ctx, img)
		ch <- ensureResult{r, err}
	}()
	return ch
}

func waitResult(t *testing.T, ch <-chan ensureResult) ensureResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(testWait):
		t.Fatal("Ensure never returned")
		return ensureResult{}
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// assertNoPrepLeftovers checks that a failed preparation left no image, no
// tmp, no run/prep-* dir and no sock dir.
func assertNoPrepLeftovers(t *testing.T, h *prepHarness, img ocipull.Image) {
	t.Helper()
	for _, suffix := range []string{".img", ".img.tmp", ".json", ".json.tmp"} {
		if p := h.rootfsFile(img, suffix); exists(p) {
			t.Errorf("%s left behind", filepath.Base(p))
		}
	}
	if m, _ := filepath.Glob(filepath.Join(h.dir, "run", "prep-*")); len(m) != 0 {
		t.Errorf("prep run dirs left: %v", m)
	}
	if m := sockDirsOf(t, h.dir); len(m) != 0 {
		t.Errorf("sock dirs left: %v", m)
	}
	if mb := h.c.PreparingMB(); mb != 0 {
		t.Errorf("PreparingMB = %d after the preparation", mb)
	}
}

func assertReason(t *testing.T, err error, reason string) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Reason != reason {
		t.Fatalf("err = %v, want reason %s", err, reason)
	}
}

func assertKilled(t *testing.T, procs ...*fakeProc) {
	t.Helper()
	for _, p := range procs {
		if !p.killed() || !p.exited() {
			t.Errorf("%s (pid %d) not SIGKILLed", p.cmd.Path, p.pid)
		}
	}
}

func TestEnsureConcurrentSameDigestPreparesOnce(t *testing.T) {
	h := newPrepHarness(t)
	release := make(chan struct{})
	h.g.setOnPrepare(answerAfter(release))
	joined := make(chan struct{}, 8)
	h.c.onJoin = func() { joined <- struct{}{} }
	img := testImage(1)
	var results []<-chan ensureResult
	for range 5 {
		results = append(results, h.ensureAsync(context.Background(), img))
	}
	h.g.waitPrepare(t)
	for range 4 {
		select {
		case <-joined:
		case <-time.After(testWait):
			t.Fatal("not every caller joined the preparation")
		}
	}
	close(release)
	want := h.rootfsFile(img, ".img")
	for _, ch := range results {
		res := waitResult(t, ch)
		if res.err != nil || res.r.Path != want || res.r.Digest != img.Digest {
			t.Fatalf("Ensure = %+v, %v; want path %s", res.r, res.err, want)
		}
	}
	if n := len(h.l.started("qemu")); n != 1 {
		t.Fatalf("%d prepare qemus, want 1", n)
	}
}

func TestEnsureFailureLeavesNoImage(t *testing.T) {
	h := newPrepHarness(t)
	h.g.setOnPrepare(answerError("enospc"))
	img := testImage(1)
	_, err := h.c.Ensure(context.Background(), img)
	assertReason(t, err, ReasonRootfsPrepareFailed)
	if err.Error() != "vm: rootfs_prepare_failed" {
		t.Fatalf("error text %q carries more than the reason", err.Error())
	}
	assertNoPrepLeftovers(t, h, img)
	assertKilled(t, h.l.started("qemu")[0], h.l.started("virtiofsd")[0])
	if cid, err := h.cids.Reserve(nil); err != nil || cid != cidBase {
		t.Fatalf("Reserve = %d, %v; the prep CID %d was not released", cid, err, cidBase)
	}
}

func TestEnsureCancelledDuringPrepRemovesTmp(t *testing.T) {
	h := newPrepHarness(t)
	h.g.setOnPrepare(answerNever)
	img := testImage(1)
	ctx, cancel := context.WithCancel(context.Background())
	ch := h.ensureAsync(ctx, img)
	h.g.waitPrepare(t)
	if !exists(h.rootfsFile(img, ".img.tmp")) {
		t.Fatal("no tmp image while preparing")
	}
	cancel()
	res := waitResult(t, ch)
	assertReason(t, res.err, ReasonRootfsPrepareFailed)
	assertKilled(t, h.l.started("qemu")[0], h.l.started("virtiofsd")[0])
	assertNoPrepLeftovers(t, h, img)

	h.g.setOnPrepare(nil)
	r, err := h.c.Ensure(context.Background(), img)
	if err != nil || !exists(r.Path) {
		t.Fatalf("fresh Ensure = %+v, %v", r, err)
	}
	if n := len(h.l.started("qemu")); n != 2 {
		t.Fatalf("%d prepare qemus, want 2 (the fresh Ensure prepares again)", n)
	}
}

func TestEnsureTimeoutOnFakeClock(t *testing.T) {
	h := newPrepHarness(t)
	h.g.setOnPrepare(answerNever)
	img := testImage(1)
	ch := h.ensureAsync(context.Background(), img)
	h.g.waitPrepare(t)
	h.clk.Advance(PrepTimeout - time.Second)
	select {
	case res := <-ch:
		t.Fatalf("Ensure returned before PrepTimeout: %v", res.err)
	default:
	}
	h.clk.Advance(time.Second)
	res := waitResult(t, ch)
	assertReason(t, res.err, ReasonRootfsPrepareFailed)
	assertKilled(t, h.l.started("qemu")[0], h.l.started("virtiofsd")[0])
	assertNoPrepLeftovers(t, h, img)
}

// waitJoined waits for one onJoin call.
func waitJoined(t *testing.T, joined <-chan struct{}) {
	t.Helper()
	select {
	case <-joined:
	case <-time.After(testWait):
		t.Fatal("the waiter never joined the preparation")
	}
}

func TestEnsureLeaderCancelledWaiterRetries(t *testing.T) {
	h := newPrepHarness(t)
	h.g.setOnPrepare(answerNever)
	joined := make(chan struct{}, 4)
	h.c.onJoin = func() { joined <- struct{}{} }
	img := testImage(1)
	leaderCtx, cancel := context.WithCancel(context.Background())
	leader := h.ensureAsync(leaderCtx, img)
	h.g.waitPrepare(t)
	waiter := h.ensureAsync(context.Background(), img)
	waitJoined(t, joined)
	h.g.setOnPrepare(nil) // the retry's guest answers prepared
	cancel()
	assertReason(t, waitResult(t, leader).err, ReasonRootfsPrepareFailed)
	res := waitResult(t, waiter)
	if res.err != nil || res.r.Path != h.rootfsFile(img, ".img") || !exists(res.r.Path) {
		t.Fatalf("waiter Ensure = %+v, %v; want the rootfs (its ctx is live)", res.r, res.err)
	}
	qemus := h.l.started("qemu")
	if len(qemus) != 2 {
		t.Fatalf("%d prepare qemus, want 2 (the waiter leads a second attempt)", len(qemus))
	}
	assertKilled(t, qemus[0])
}

func TestEnsureTimeoutFailsWaitersWithoutRetry(t *testing.T) {
	h := newPrepHarness(t)
	h.g.setOnPrepare(answerNever)
	joined := make(chan struct{}, 4)
	h.c.onJoin = func() { joined <- struct{}{} }
	img := testImage(1)
	leader := h.ensureAsync(context.Background(), img)
	h.g.waitPrepare(t)
	waiter := h.ensureAsync(context.Background(), img)
	waitJoined(t, joined)
	h.clk.Advance(PrepTimeout)
	assertReason(t, waitResult(t, leader).err, ReasonRootfsPrepareFailed)
	assertReason(t, waitResult(t, waiter).err, ReasonRootfsPrepareFailed)
	if n := len(h.l.started("qemu")); n != 1 {
		t.Fatalf("%d prepare qemus, want 1 (a timeout is not retried)", n)
	}
	assertNoPrepLeftovers(t, h, img)
}

func TestEnsureWritesPrepState(t *testing.T) {
	h := newPrepHarness(t)
	release := make(chan struct{})
	h.g.setOnPrepare(answerAfter(release))
	img := testImage(1)
	ch := h.ensureAsync(context.Background(), img)
	ev := h.g.waitPrepare(t)
	dirs, _ := filepath.Glob(filepath.Join(h.dir, "run", "prep-*"))
	if len(dirs) != 1 || !regexp.MustCompile(`^prep-[0-9a-f]{16}$`).MatchString(filepath.Base(dirs[0])) {
		t.Fatalf("prep run dirs = %v", dirs)
	}
	st, err := readState(dirs[0])
	if err != nil {
		t.Fatal(err)
	}
	qemu, vfs := h.l.started("qemu")[0], h.l.started("virtiofsd")[0]
	if st.Kind != KindPrep || st.RuntimeID != filepath.Base(dirs[0]) || st.CID != ev.cid ||
		st.PIDs.QEMU != qemu.Pid() || !slices.Equal(st.PIDs.Virtiofsd, []int{vfs.Pid()}) ||
		st.QMPSocket != qmpSocket(h.dir, ev.cid) || !st.StartedAt.Equal(h.clk.Now()) {
		t.Fatalf("state = %+v (cid %d, qemu %d, virtiofsd %d)", st, ev.cid, qemu.Pid(), vfs.Pid())
	}
	close(release)
	if res := waitResult(t, ch); res.err != nil {
		t.Fatal(res.err)
	}
	if m, _ := filepath.Glob(filepath.Join(h.dir, "run", "prep-*")); len(m) != 0 {
		t.Fatalf("prep run dir left after success: %v", m)
	}
	if m := sockDirsOf(t, h.dir); len(m) != 0 {
		t.Fatalf("sock dir left after success: %v", m)
	}
	assertKilled(t, vfs)
	if qemu.ExitCode() != 0 {
		t.Fatalf("qemu exit %d, want the guest's power-off", qemu.ExitCode())
	}
}

func TestEnsurePrepCIDHeld(t *testing.T) {
	h := newPrepHarness(t)
	release := make(chan struct{})
	h.g.setOnPrepare(answerAfter(release))
	ch := h.ensureAsync(context.Background(), testImage(1))
	ev := h.g.waitPrepare(t)
	empty := func() map[uint32]bool { return map[uint32]bool{} }
	var got []uint32
	for range 3 {
		cid, err := h.cids.Reserve(empty)
		if err != nil {
			t.Fatal(err)
		}
		if cid == ev.cid {
			t.Fatalf("Reserve returned the prep's CID %d", cid)
		}
		got = append(got, cid)
	}
	for _, cid := range got {
		h.cids.Release(cid)
	}
	close(release)
	if res := waitResult(t, ch); res.err != nil {
		t.Fatal(res.err)
	}
}

func TestEnsureRetriesCIDInUse(t *testing.T) {
	h := newPrepHarness(t)
	first := true
	h.l.onQEMU = func(p *fakeProc) bool {
		if !first {
			return true
		}
		first = false
		_, _ = io.WriteString(p.cmd.Stderr, fmt.Sprintf("qemu: -device vhost-vsock-pci,guest-cid=%d: vhost-vsock: unable to set guest cid: Address already in use\n", qemuCID(p.cmd.Args)))
		p.exit(1)
		return false
	}
	if _, err := h.c.Ensure(context.Background(), testImage(1)); err != nil {
		t.Fatal(err)
	}
	qemus, vfs := h.l.started("qemu"), h.l.started("virtiofsd")
	if len(qemus) != 2 || len(vfs) != 2 {
		t.Fatalf("%d qemus, %d virtiofsds; want 2 each", len(qemus), len(vfs))
	}
	taboo := qemuCID(qemus[0].cmd.Args)
	if qemuCID(qemus[1].cmd.Args) == taboo {
		t.Fatal("the retry reused the CID qemu reported in use")
	}
	assertKilled(t, vfs[0])
	for range 3 {
		if cid, _ := h.cids.Reserve(nil); cid == taboo {
			t.Fatalf("Reserve returned the taboo CID %d", cid)
		}
	}
}

func TestEnsureQEMUEarlyExitFails(t *testing.T) {
	h := newPrepHarness(t)
	h.l.onQEMU = func(p *fakeProc) bool {
		_, _ = io.WriteString(p.cmd.Stderr, "qemu: could not access KVM kernel module: Permission denied\n")
		p.exit(1)
		return false
	}
	img := testImage(1)
	_, err := h.c.Ensure(context.Background(), img)
	assertReason(t, err, ReasonRootfsPrepareFailed)
	if n := len(h.l.started("qemu")); n != 1 {
		t.Fatalf("%d qemus, want 1 (no retry without a CID collision)", n)
	}
	assertNoPrepLeftovers(t, h, img)
}

func TestEnsureGuestMismatch(t *testing.T) {
	for name, set := range map[string]func(*fakeGuest){
		"hello_ok version": func(g *fakeGuest) { g.helloProto = vmproto.Version + 1 },
		"guest refuses": func(g *fakeGuest) {
			g.helloReply = &vmproto.Msg{Type: "error", Error: &vmproto.Error{Code: "guest_mismatch"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newPrepHarness(t)
			set(h.g)
			img := testImage(1)
			_, err := h.c.Ensure(context.Background(), img)
			assertReason(t, err, ReasonGuestMismatch)
			assertKilled(t, h.l.started("qemu")[0], h.l.started("virtiofsd")[0])
			assertNoPrepLeftovers(t, h, img)
		})
	}
}

func TestEnsureRejectsInvalidGuestMessages(t *testing.T) {
	for name, m := range map[string]vmproto.Msg{
		"prepared without payload": {Type: "prepared"},
		"two payloads":             {Type: "prepared", Prepared: &vmproto.Prepared{}, Log: &vmproto.Log{}},
		"error code with a path":   {Type: "error", Error: &vmproto.Error{Code: "/var/lib/x"}},
		"unexpected type":          {Type: "started"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newPrepHarness(t)
			h.g.setOnPrepare(func(s *guestSession, _ vmproto.PrepareConfig) {
				s.send(m)
				s.awaitClose()
			})
			img := testImage(1)
			_, err := h.c.Ensure(context.Background(), img)
			assertReason(t, err, ReasonRootfsPrepareFailed)
			if err.Error() != "vm: rootfs_prepare_failed" {
				t.Fatalf("error text %q", err.Error())
			}
			assertNoPrepLeftovers(t, h, img)
		})
	}
}

func TestEnsureToolsUnusable(t *testing.T) {
	h := newPrepHarness(t)
	h.c.tools = func(context.Context) (Tools, string) { return Tools{}, "virtiofsd_missing" }
	img := testImage(1)
	_, err := h.c.Ensure(context.Background(), img)
	assertReason(t, err, ReasonRootfsPrepareFailed)
	if n := len(h.l.started("qemu")) + len(h.l.started("virtiofsd")); n != 0 {
		t.Fatalf("%d processes started", n)
	}
	assertNoPrepLeftovers(t, h, img)
}

func TestEnsureRejectsBadDigest(t *testing.T) {
	h := newPrepHarness(t)
	img := testImage(1)
	img.Digest = "sha256:../../etc"
	_, err := h.c.Ensure(context.Background(), img)
	assertReason(t, err, ReasonRootfsPrepareFailed)
	if n := len(h.l.started("qemu")); n != 0 {
		t.Fatalf("%d qemus started for a bad digest", n)
	}
}

func TestEnsureImageReadOnly(t *testing.T) {
	h := newPrepHarness(t)
	img := testImage(1)
	r, err := h.c.Ensure(context.Background(), img)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{r.Path, h.rootfsFile(img, ".json")} {
		fi, err := os.Stat(p)
		if err != nil || fi.Mode().Perm() != 0o444 {
			t.Fatalf("%s: %v mode %v, want 0444", filepath.Base(p), err, fi.Mode())
		}
	}
	fi, _ := os.Stat(r.Path)
	if fi.Size() != 64<<20 {
		t.Fatalf("image size %d, want RootfsMaxMB (64 MiB)", fi.Size())
	}
	args := h.l.started("qemu")[0].cmd.Args
	argv := strings.Join(args, " ")
	tmp := h.rootfsFile(img, ".img.tmp")
	if !slices.Contains(args, "file="+tmp+",format=raw,if=none,id=d0") || strings.Contains(argv, "readonly=on") ||
		strings.Count(argv, "-drive ") != 1 {
		t.Fatalf("prepare qemu argv must have the tmp disk read-write as its only disk: %s", argv)
	}
	for _, want := range []string{"op.mode=prepare", "-m 512 ", "-smp 1 ", ",tag=blobs"} {
		if !strings.Contains(argv, want) {
			t.Fatalf("prepare qemu argv lacks %q: %s", want, argv)
		}
	}
	if strings.Contains(argv, "-netdev") {
		t.Fatalf("prepare qemu has a network: %s", argv)
	}
	vfs := h.l.started("virtiofsd")[0].cmd.Args
	share := argValue(vfs, "--shared-dir=")
	if filepath.Dir(filepath.Dir(share)) != filepath.Join(h.dir, "run") || filepath.Base(share) != "blobs" || !slices.Contains(vfs, "--readonly") {
		t.Fatalf("virtiofsd argv = %v, want the preparation's own blobs dir read-only", vfs)
	}
}

// TestPrepShareCopiesAcrossFilesystems pins the fallback for a blob store on
// another filesystem than the run dir: when the hard link fails (EXDEV), each
// layer blob is copied, read-only, with the same bytes.
func TestPrepShareCopiesAcrossFilesystems(t *testing.T) {
	h := newPrepHarness(t)
	var links atomic.Int32
	h.c.link = func(_, _ string) error {
		links.Add(1)
		return &os.LinkError{Op: "link", Err: syscall.EXDEV}
	}
	img := testImage(1)
	writeBlobs(t, h.puller, blobsOf(img)...)
	release := make(chan struct{})
	h.g.setOnPrepare(answerAfter(release))
	done := make(chan error, 1)
	go func() {
		_, err := h.c.Ensure(context.Background(), img)
		done <- err
	}()
	h.g.waitPrepare(t)
	share := argValue(h.l.started("virtiofsd")[0].cmd.Args, "--shared-dir=")
	for _, l := range img.Layers {
		p := filepath.Join(share, "sha256", strings.TrimPrefix(l.Digest, "sha256:"))
		a, errA := os.ReadFile(p)
		b, errB := os.ReadFile(h.puller.BlobPath(l.Digest))
		if errA != nil || errB != nil || !bytes.Equal(a, b) {
			t.Fatalf("copied layer %s differs from the blob (%v, %v)", l.Digest, errA, errB)
		}
		fa, errA := os.Stat(p)
		fb, errB := os.Stat(h.puller.BlobPath(l.Digest))
		if errA != nil || errB != nil || os.SameFile(fa, fb) || fa.Mode().Perm() != 0o400 {
			t.Fatalf("layer %s: mode %v, same file %v (%v, %v); want a read-only copy", l.Digest, fa.Mode(), os.SameFile(fa, fb), errA, errB)
		}
	}
	if int(links.Load()) != len(img.Layers) {
		t.Fatalf("%d link attempts, want one per layer (%d)", links.Load(), len(img.Layers))
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// TestPrepShareHoldsOnlyTheImagesBlobs pins that the preparation VM, which
// parses untrusted layers, sees only the layer blobs of the image it
// prepares, never the rest of the blob store; the share is gone afterwards.
func TestPrepShareHoldsOnlyTheImagesBlobs(t *testing.T) {
	h := newPrepHarness(t)
	img := testImage(1)
	foreign := testDigest(0xf00)
	writeBlobs(t, h.puller, blobsOf(img)...)
	writeBlobs(t, h.puller, foreign)
	release := make(chan struct{})
	h.g.setOnPrepare(answerAfter(release))
	done := make(chan error, 1)
	go func() {
		_, err := h.c.Ensure(context.Background(), img)
		done <- err
	}()
	h.g.waitPrepare(t)
	share := argValue(h.l.started("virtiofsd")[0].cmd.Args, "--shared-dir=")
	entries, err := os.ReadDir(filepath.Join(share, "sha256"))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, "sha256:"+e.Name())
	}
	var want []string
	for _, l := range img.Layers {
		want = append(want, l.Digest)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("share holds %v, want only the layers %v", got, want)
	}
	for _, l := range img.Layers {
		a, errA := os.ReadFile(filepath.Join(share, "sha256", strings.TrimPrefix(l.Digest, "sha256:")))
		b, errB := os.ReadFile(h.puller.BlobPath(l.Digest))
		if errA != nil || errB != nil || !bytes.Equal(a, b) {
			t.Fatalf("shared layer %s differs from the blob (%v, %v)", l.Digest, errA, errB)
		}
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(share); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the preparation's share outlived it: %v", err)
	}
	if !exists(h.puller.BlobPath(foreign)) {
		t.Fatal("the foreign blob was touched")
	}
}

func TestEnsurePrepareMessage(t *testing.T) {
	h := newPrepHarness(t)
	img := testImage(1)
	r, err := h.c.Ensure(context.Background(), img)
	if err != nil {
		t.Fatal(err)
	}
	ev := h.g.waitPrepare(t)
	if !bytes.Equal(ev.cfg.Config, img.RawConfig) {
		t.Fatalf("prepare config = %s, want RawConfig verbatim", ev.cfg.Config)
	}
	want := []vmproto.PrepLayer{
		{Digest: img.Layers[0].Digest, MediaType: img.Layers[0].MediaType},
		{Digest: img.Layers[1].Digest, MediaType: img.Layers[1].MediaType},
	}
	if !slices.Equal(ev.cfg.Layers, want) {
		t.Fatalf("prepare layers = %+v", ev.cfg.Layers)
	}
	if r.Digest != img.Digest || !slices.Equal(r.Config.Env, img.Config.Env) || !slices.Equal(r.Config.Cmd, img.Config.Cmd) {
		t.Fatalf("Rootfs = %+v", r)
	}
}

func TestEnsureExistingImageSkipsPrep(t *testing.T) {
	h := newPrepHarness(t)
	img := testImage(1)
	r1, err := h.c.Ensure(context.Background(), img)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := h.c.Ensure(context.Background(), img)
	if err != nil || r2.Path != r1.Path || !slices.Equal(r2.Config.Env, img.Config.Env) {
		t.Fatalf("second Ensure = %+v, %v", r2, err)
	}
	if n := len(h.l.started("qemu")); n != 1 {
		t.Fatalf("%d qemus, want 1", n)
	}
}

func TestPreparingMBCountsWhileRunning(t *testing.T) {
	h := newPrepHarness(t)
	release := make(chan struct{})
	h.g.setOnPrepare(answerAfter(release))
	if mb := h.c.PreparingMB(); mb != 0 {
		t.Fatalf("PreparingMB = %d before", mb)
	}
	ch := h.ensureAsync(context.Background(), testImage(1))
	h.g.waitPrepare(t)
	if mb := h.c.PreparingMB(); mb != prepMemoryMB {
		t.Fatalf("PreparingMB = %d during the prep, want %d", mb, prepMemoryMB)
	}
	close(release)
	if res := waitResult(t, ch); res.err != nil {
		t.Fatal(res.err)
	}
	if mb := h.c.PreparingMB(); mb != 0 {
		t.Fatalf("PreparingMB = %d after", mb)
	}
}

func TestStartupSweepRemovesStaleTmp(t *testing.T) {
	h := newPrepHarness(t)
	release := make(chan struct{})
	h.g.setOnPrepare(answerAfter(release))
	inflight := testImage(9)
	ch := h.ensureAsync(context.Background(), inflight)
	h.g.waitPrepare(t)

	kept := testImage(1)
	release1 := make(chan struct{})
	close(release1)
	h.g.setOnPrepare(answerAfter(release1))
	if _, err := h.c.Ensure(context.Background(), kept); err != nil {
		t.Fatal(err)
	}
	stale, noJSON, noImg := testImage(2), testImage(3), testImage(4)
	write := func(p string) {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(h.rootfsFile(stale, ".img.tmp"))
	write(h.rootfsFile(stale, ".json.tmp"))
	write(h.rootfsFile(noJSON, ".img"))
	write(h.rootfsFile(noImg, ".json"))
	other := filepath.Join(h.dir, "rootfs", "README")
	write(other)

	if err := h.c.Sweep(); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{h.rootfsFile(stale, ".img.tmp"), h.rootfsFile(stale, ".json.tmp"), h.rootfsFile(noJSON, ".img"), h.rootfsFile(noImg, ".json")} {
		if exists(p) {
			t.Errorf("Sweep left %s", filepath.Base(p))
		}
	}
	for _, p := range []string{h.rootfsFile(kept, ".img"), h.rootfsFile(kept, ".json"), h.rootfsFile(inflight, ".img.tmp"), other} {
		if !exists(p) {
			t.Errorf("Sweep removed %s", filepath.Base(p))
		}
	}
	close(release)
	if res := waitResult(t, ch); res.err != nil {
		t.Fatal(res.err)
	}
	if err := (&rootfsCache{dir: t.TempDir()}).Sweep(); err != nil {
		t.Fatalf("Sweep without a rootfs dir: %v", err)
	}
}

// writeBlobs puts a file at the blob path of every digest.
func writeBlobs(t *testing.T, p *ocipull.Puller, digests ...string) {
	t.Helper()
	for _, d := range digests {
		path := p.BlobPath(d)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(d), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func blobsOf(img ocipull.Image) []string {
	return []string{img.Layers[0].Digest, img.Layers[1].Digest, configDigest(img)}
}

func TestGCRemovesUnreferenced(t *testing.T) {
	h := newPrepHarness(t)
	a, b, c := testImage(1), testImage(2), testImage(3)
	for _, img := range []ocipull.Image{a, b, c} {
		if _, err := h.c.Ensure(context.Background(), img); err != nil {
			t.Fatal(err)
		}
		writeBlobs(t, h.puller, blobsOf(img)...)
	}
	orphan := testDigest(0xdead)
	writeBlobs(t, h.puller, orphan)

	if err := h.c.GC(map[string]bool{a.Digest: true}, map[string]bool{b.Digest: true}); err != nil {
		t.Fatal(err)
	}
	for _, img := range []ocipull.Image{a, b} {
		for _, p := range []string{h.rootfsFile(img, ".img"), h.rootfsFile(img, ".json")} {
			if !exists(p) {
				t.Errorf("GC removed %s of a kept image", filepath.Base(p))
			}
		}
		for _, d := range blobsOf(img) {
			if !exists(h.puller.BlobPath(d)) {
				t.Errorf("GC removed blob %s of a kept image", d)
			}
		}
	}
	for _, p := range []string{h.rootfsFile(c, ".img"), h.rootfsFile(c, ".json")} {
		if exists(p) {
			t.Errorf("GC left %s of an unreferenced image", filepath.Base(p))
		}
	}
	for _, d := range append(blobsOf(c), orphan) {
		if exists(h.puller.BlobPath(d)) {
			t.Errorf("GC left blob %s", d)
		}
	}
	if _, ok := h.c.lookup(c.Digest); ok {
		t.Error("Lookup still finds the collected image")
	}
}

func TestGCKeepsBlobsOfInFlightPreparation(t *testing.T) {
	h := newPrepHarness(t)
	release := make(chan struct{})
	h.g.setOnPrepare(answerAfter(release))
	img := testImage(1)
	writeBlobs(t, h.puller, blobsOf(img)...)
	ch := h.ensureAsync(context.Background(), img)
	h.g.waitPrepare(t)
	if err := h.c.GC(nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, d := range blobsOf(img) {
		if !exists(h.puller.BlobPath(d)) {
			t.Fatalf("GC removed blob %s while its preparation ran", d)
		}
	}
	close(release)
	if res := waitResult(t, ch); res.err != nil {
		t.Fatal(res.err)
	}
}

func TestGCKeepsBlobsWhileResolving(t *testing.T) {
	h := newPrepHarness(t)
	blob := testDigest(0xbeef)
	writeBlobs(t, h.puller, blob)
	done := h.c.beginResolve()
	if err := h.c.GC(nil, nil); err != nil {
		t.Fatal(err)
	}
	if !exists(h.puller.BlobPath(blob)) {
		t.Fatal("GC removed a blob between a pull and its preparation")
	}
	done()
	done() // idempotent
	if err := h.c.GC(nil, nil); err != nil {
		t.Fatal(err)
	}
	if exists(h.puller.BlobPath(blob)) {
		t.Fatal("GC kept an unreferenced blob once nothing resolved")
	}
}

func TestOCISourceUnpinnedRef(t *testing.T) {
	h := newPrepHarness(t)
	var src ImageSource = newOCISource(h.puller, h.c)
	_, err := src.Resolve(context.Background(), "nginx:1", "")
	assertReason(t, err, ReasonImageDigestRequired)
	if err.Error() != "vm: image_digest_required" {
		t.Fatalf("error text %q", err.Error())
	}
	if n := len(h.l.started("qemu")); n != 0 {
		t.Fatalf("%d preparations started", n)
	}
	if _, ok := src.Lookup("nginx:1"); ok {
		t.Fatal("Lookup of an unpinned ref succeeded")
	}
}

func TestOCISourcePullFailureCarriesOnlyTheReason(t *testing.T) {
	h := newPrepHarness(t)
	src := newOCISource(h.puller, h.c)
	_, err := src.Resolve(context.Background(), "127.0.0.1:1/app@"+testDigest(1), "")
	assertReason(t, err, ReasonImagePullFailed)
	if err.Error() != "vm: image_pull_failed" {
		t.Fatalf("error text %q leaks the pull error", err.Error())
	}
	if h.c.resolving != 0 {
		t.Fatalf("resolving = %d after a failed pull", h.c.resolving)
	}
}

func TestOCISourceLookup(t *testing.T) {
	h := newPrepHarness(t)
	src := newOCISource(h.puller, h.c)
	img := testImage(1)
	ref := "registry.example/app@" + img.Digest
	if _, ok := src.Lookup(ref); ok {
		t.Fatal("Lookup found an image before its preparation")
	}
	want, err := h.c.Ensure(context.Background(), img)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := src.Lookup(ref)
	if !ok || got.Path != want.Path || got.Digest != img.Digest || !slices.Equal(got.Config.Env, img.Config.Env) ||
		!slices.Equal(got.Config.Cmd, img.Config.Cmd) {
		t.Fatalf("Lookup = %+v, %v", got, ok)
	}
}

func TestStateCIDs(t *testing.T) {
	dir := t.TempDir()
	if got := stateCIDs(dir); len(got) != 0 {
		t.Fatalf("stateCIDs of an empty dir = %v", got)
	}
	for i, id := range []string{"vm-a", "prep-b"} {
		if err := writeState(runDir(dir, id), InstanceState{RuntimeID: id, CID: cidBase + uint32(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(runDir(dir, "broken"), 0o700); err != nil {
		t.Fatal(err)
	}
	got := stateCIDs(dir)
	if len(got) != 2 || !got[cidBase] || !got[cidBase+1] {
		t.Fatalf("stateCIDs = %v", got)
	}
}

// TestGCImagesCollectsEarlierProcessesImages pins the backend's GC: an image
// no kept reference names and no created instance uses goes, also when an
// earlier agent process prepared it; kept and in-use images stay.
func TestGCImagesCollectsEarlierProcessesImages(t *testing.T) {
	h := newPrepHarness(t)
	a, b, c := testImage(1), testImage(2), testImage(3)
	for _, img := range []ocipull.Image{a, b, c} {
		if _, err := h.c.Ensure(context.Background(), img); err != nil {
			t.Fatal(err)
		}
		writeBlobs(t, h.puller, blobsOf(img)...)
	}
	// A new process: a fresh cache over the same dir, one instance on b.
	cache := newRootfsCache(h.dir, 64, rootfsDeps{
		puller: h.puller, launch: h.l, dial: h.g.dial, cids: h.cids,
		tools: func(context.Context) (Tools, string) { return fakeTools(), "" }, clk: h.clk,
	})
	be := &Backend{cache: cache, instances: map[string]*instance{
		"vm-1": {id: "vm-1", rootfs: Rootfs{Digest: b.Digest}},
	}}
	keep := []string{"registry.example/app@" + a.Digest, "not a reference"}
	if err := be.GCImages(context.Background(), keep); err != nil {
		t.Fatal(err)
	}
	for _, img := range []ocipull.Image{a, b} {
		if !exists(h.rootfsFile(img, ".img")) {
			t.Errorf("GCImages removed the kept or in-use image %s", img.Digest)
		}
	}
	if exists(h.rootfsFile(c, ".img")) || exists(h.puller.BlobPath(c.Layers[0].Digest)) {
		t.Error("GCImages left an image no definition names")
	}
}
