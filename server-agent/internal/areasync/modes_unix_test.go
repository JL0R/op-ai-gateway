// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build unix

package areasync

import (
	"context"
	"fmt"
	"io/fs"
	"op-ai-server-agent/internal/areaclient"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func keepModes(s *Spec) { s.KeepModes = true }

func workPath(dir, p string) string { return filepath.Join(dir, workDir, filepath.FromSlash(p[1:])) }

// modeOf is the mode bits of the working-tree path p (permissions, setuid,
// setgid, sticky) in the area's numbering.
func modeOf(t *testing.T, dir, p string) uint32 {
	t.Helper()
	fi, err := os.Lstat(workPath(dir, p))
	if err != nil {
		t.Fatal(err)
	}
	return unixMode(fi.Mode())
}

func chmodLocal(t *testing.T, dir, p string, mode fs.FileMode) {
	t.Helper()
	if err := os.Chmod(workPath(dir, p), mode); err != nil {
		t.Fatal(err)
	}
}

func idPtr(v int) *int { return &v }

func modePtr(m uint32) *uint32 { return &m }

func modeIs(m *uint32, want uint32) bool { return m != nil && *m == want }

func modeStr(m *uint32) string {
	if m == nil {
		return "none"
	}
	return fmt.Sprintf("%04o", *m)
}

func sameID(a, b *int) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

// A KeepModes copy (a workload volume's) pushes the modes of its files and
// directories, and a chmod alone is a change it pushes.
func TestKeepModesPushesAChmod(t *testing.T) {
	st := newStore(t)
	c, dir := openCopy(t, st, keepModes)
	writeLocal(t, dir, "/pg/key", "secret")
	chmodLocal(t, dir, "/pg/key", 0o644)
	chmodLocal(t, dir, "/pg", 0o755)
	mustPush(t, c)
	tr := st.tree(t)
	if m := tr.Nodes["/pg/key"].Mode; !modeIs(m, 0o644) {
		t.Fatalf("pushed file mode %s, want 0644", modeStr(m))
	}
	if m := tr.Nodes["/pg"].Mode; !modeIs(m, 0o755) {
		t.Fatalf("pushed directory mode %s, want 0755", modeStr(m))
	}

	chmodLocal(t, dir, "/pg/key", 0o600)
	chmodLocal(t, dir, "/pg", 0o700)
	if res := mustPush(t, c); res.Pushed != 2 {
		t.Fatalf("a chmod of a file and a directory pushed %d entries, want 2", res.Pushed)
	}
	tr = st.tree(t)
	if m := tr.Nodes["/pg/key"].Mode; !modeIs(m, 0o600) {
		t.Fatalf("file mode after the chmod %s, want 0600", modeStr(m))
	}
	if m := tr.Nodes["/pg"].Mode; !modeIs(m, 0o700) {
		t.Fatalf("directory mode after the chmod %s, want 0700", modeStr(m))
	}
	if got, _ := st.read(t, "/pg/key"); got != "secret" {
		t.Fatalf("content after the chmod %q", got)
	}
	if res := mustPush(t, c); res.Pushed != 0 {
		t.Fatalf("an unchanged tree pushed %d entries", res.Pushed)
	}
}

// A fresh KeepModes copy materializes the modes the area holds, setuid,
// setgid and sticky included; an entry without a mode gets the defaults.
func TestKeepModesMaterializesModes(t *testing.T) {
	st := newStore(t)
	st.appendNode(t, "/pg", areaclient.Node{Type: areaclient.TypeDir, MTime: time.Now().UTC(), Mode: modePtr(0o700)})
	st.putWith(t, "/pg/key", []byte("secret"), func(n *areaclient.Node) { n.Mode = modePtr(0o600) })
	st.putWith(t, "/bin/tool", []byte("#!/bin/sh\n"), func(n *areaclient.Node) { n.Exec, n.Mode = true, modePtr(0o4750) })
	st.appendNode(t, "/shared", areaclient.Node{Type: areaclient.TypeDir, MTime: time.Now().UTC(), Mode: modePtr(0o3770)})
	st.put(t, "/plain.txt", []byte("plain"))
	c, dir := openCopy(t, st, keepModes)
	mustPull(t, c)
	for p, want := range map[string]uint32{
		"/pg": 0o700, "/pg/key": 0o600, "/bin/tool": 0o4750, "/shared": 0o3770, "/plain.txt": 0o644, "/bin": 0o755,
	} {
		if got := modeOf(t, dir, p); got != want {
			t.Errorf("%s materialized as %o, want %o", p, got, want)
		}
	}
	if res := mustPush(t, c); res.Pushed != 0 {
		t.Fatalf("a freshly pulled copy pushed %d entries", res.Pushed)
	}
}

// A remote change of only a mode (a restore) reaches an unchanged local
// file and directory.
func TestKeepModesAppliesARemoteModeChange(t *testing.T) {
	st := newStore(t)
	st.appendNode(t, "/pg", areaclient.Node{Type: areaclient.TypeDir, MTime: time.Now().UTC(), Mode: modePtr(0o755)})
	st.putWith(t, "/pg/key", []byte("secret"), func(n *areaclient.Node) { n.Mode = modePtr(0o644) })
	c, dir := openCopy(t, st, keepModes)
	mustPull(t, c)
	tr := st.tree(t)
	d, f := tr.Nodes["/pg"], tr.Nodes["/pg/key"]
	dBase, fBase := d.VersionID, f.VersionID
	d.Mode, f.Mode, d.VersionID, f.VersionID = modePtr(0o700), modePtr(0o600), "", ""
	de, err := st.other.PutEntry("/pg", d, dBase, gwWriter)
	if err != nil {
		t.Fatal(err)
	}
	fe, err := st.other.PutEntry("/pg/key", f, fBase, gwWriter)
	if err != nil {
		t.Fatal(err)
	}
	st.mustAppend(t, de, fe)
	mustPull(t, c)
	if got := modeOf(t, dir, "/pg"); got != 0o700 {
		t.Errorf("directory mode after the remote change %o, want 0700", got)
	}
	if got := modeOf(t, dir, "/pg/key"); got != 0o600 {
		t.Errorf("file mode after the remote change %o, want 0600", got)
	}
	if res := mustPush(t, c); res.Pushed != 0 {
		t.Fatalf("applying a remote mode pushed %d entries back", res.Pushed)
	}
}

// openCopyIn opens a copy of the store's area in dir (an existing working
// copy's directory).
func openCopyIn(t *testing.T, st *fakeStore, dir string, edit func(*Spec)) *Copy {
	t.Helper()
	s := Spec{
		AreaID: testArea, Root: "/me", Keys: testKeys(t), Targets: []areaclient.Target{st.target(testRW)},
		Mode: ModeInterval, Writer: testWriter,
	}
	if edit != nil {
		edit(&s)
	}
	c, err := Open(dir, s, func() time.Time { return testNow })
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		_ = c.Close(context.Background())
		_ = c.Abort()
	})
	return c
}

// A working copy whose index predates KeepModes (written by an older agent)
// backfills only what a fresh copy would get wrong: an entry at the
// defaults (0644 file, 0755 directory) is adopted without a push, an entry
// with any other mode is pushed once, without reading or uploading its
// content; a later chmod is a change as usual.
func TestKeepModesBackfillsAnOlderIndex(t *testing.T) {
	st := newStore(t)
	dir := t.TempDir()
	old := openCopyIn(t, st, dir, nil)
	writeLocal(t, dir, "/pg/key", "secret")
	writeLocal(t, dir, "/plain.txt", "plain")
	chmodLocal(t, dir, "/pg/key", 0o600)
	chmodLocal(t, dir, "/pg", 0o700)
	chmodLocal(t, dir, "/plain.txt", 0o644)
	mustPush(t, old)
	if err := old.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	before := st.tree(t)
	chunks := st.chunkPuts.Load()

	c := openCopyIn(t, st, dir, keepModes)
	mustPull(t, c)
	reads := countChunkReads(t)
	if res := mustPush(t, c); res.Pushed != 2 {
		t.Fatalf("the first push after the upgrade pushed %d entries, want /pg and /pg/key", res.Pushed)
	}
	tr := st.tree(t)
	if !modeIs(tr.Nodes["/pg"].Mode, 0o700) || !modeIs(tr.Nodes["/pg/key"].Mode, 0o600) {
		t.Fatalf("backfilled modes %s and %s, want 0700 and 0600", modeStr(tr.Nodes["/pg"].Mode), modeStr(tr.Nodes["/pg/key"].Mode))
	}
	if n := tr.Nodes["/plain.txt"]; n.VersionID != before.Nodes["/plain.txt"].VersionID || n.Mode != nil {
		t.Fatalf("a file at the defaults was pushed: %+v", n)
	}
	if got := reads(); got != 0 || st.chunkPuts.Load() != chunks {
		t.Fatalf("the backfill read %d files and uploaded %d chunks, want none", got, st.chunkPuts.Load()-chunks)
	}
	if k := tr.Nodes["/pg/key"]; !slices.Equal(k.Chunks, before.Nodes["/pg/key"].Chunks) {
		t.Fatalf("the backfill changed the content chunks: %v", k.Chunks)
	}
	if res := mustPush(t, c); res.Pushed != 0 {
		t.Fatalf("a second push pushed %d entries", res.Pushed)
	}
	chmodLocal(t, dir, "/plain.txt", 0o640)
	if res := mustPush(t, c); res.Pushed != 1 {
		t.Fatalf("a chmod after the upgrade pushed %d entries, want 1", res.Pushed)
	}
	if m := st.tree(t).Nodes["/plain.txt"].Mode; !modeIs(m, 0o640) {
		t.Fatalf("mode after the chmod %s, want 0640", modeStr(m))
	}
}

// countChunkReads counts the files chunkLocal reads from now on.
func countChunkReads(t *testing.T) func() int64 {
	t.Helper()
	var n atomic.Int64
	testHookChunkLocal = func(string) { n.Add(1) }
	t.Cleanup(func() { testHookChunkLocal = nil })
	return n.Load
}

// A chmod alone reads no content and uploads no chunk: the put reuses the
// area's chunks.
func TestKeepModesChmodReadsNoContent(t *testing.T) {
	st := newStore(t)
	c, dir := openCopy(t, st, keepModes)
	writeLocal(t, dir, "/big.bin", strings.Repeat("content ", 64<<10))
	mustPush(t, c)
	before := st.tree(t).Nodes["/big.bin"]
	chunks := st.chunkPuts.Load()
	reads := countChunkReads(t)
	chmodLocal(t, dir, "/big.bin", 0o600)
	if res := mustPush(t, c); res.Pushed != 1 {
		t.Fatalf("a chmod pushed %d entries, want 1", res.Pushed)
	}
	after := st.tree(t).Nodes["/big.bin"]
	if got := reads(); got != 0 || st.chunkPuts.Load() != chunks {
		t.Fatalf("a chmod read %d files and uploaded %d chunks", got, st.chunkPuts.Load()-chunks)
	}
	if !modeIs(after.Mode, 0o600) || after.Size != before.Size || !slices.Equal(after.Chunks, before.Chunks) || !slices.Equal(after.Sizes, before.Sizes) {
		t.Fatalf("after the chmod %+v, before %+v", after, before)
	}
	if got, _ := st.read(t, "/big.bin"); got != strings.Repeat("content ", 64<<10) {
		t.Fatal("the content changed")
	}
}

// A mode of 0 is kept like any other.
func TestKeepModesKeepsModeZero(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root reads a mode-0000 file back")
	}
	st := newStore(t)
	c, dir := openCopy(t, st, keepModes)
	writeLocal(t, dir, "/locked", "x")
	chmodLocal(t, dir, "/locked", 0)
	mustPush(t, c)
	if m := st.tree(t).Nodes["/locked"].Mode; !modeIs(m, 0) {
		t.Fatalf("pushed mode %s, want 0000", modeStr(m))
	}
	fresh, fdir := openCopy(t, st, keepModes)
	mustPull(t, fresh)
	if got := modeOf(t, fdir, "/locked"); got != 0 {
		t.Fatalf("materialized %o, want 0000", got)
	}
}

// A copy without KeepModes (an agent session's, a state area's) never puts
// a mode or an owner in the area, nor applies one it finds.
func TestCopyWithoutKeepModesSendsNoModes(t *testing.T) {
	st := newStore(t)
	st.putWith(t, "/given.txt", []byte("given"), func(n *areaclient.Node) { n.Mode, n.UID, n.GID = modePtr(0o600), idPtr(999), idPtr(999) })
	c, dir := openCopy(t, st, func(s *Spec) { s.KeepOwners = true })
	mustPull(t, c)
	if got := modeOf(t, dir, "/given.txt"); got != 0o644 {
		t.Fatalf("a copy without KeepModes applied mode %o", got)
	}
	writeLocal(t, dir, "/d/key", "secret")
	chmodLocal(t, dir, "/d/key", 0o600)
	chmodLocal(t, dir, "/d", 0o700)
	mustPush(t, c)
	for _, p := range []string{"/d", "/d/key"} {
		if n := st.tree(t).Nodes[p]; n.Mode != nil || n.UID != nil || n.GID != nil {
			t.Fatalf("%s pushed with mode %s uid %v gid %v", p, modeStr(n.Mode), n.UID, n.GID)
		}
	}
	chmodLocal(t, dir, "/d/key", 0o640)
	if res := mustPush(t, c); res.Pushed != 0 {
		t.Fatalf("a chmod in a copy without KeepModes pushed %d entries", res.Pushed)
	}
}

// With KeepOwners a copy pushes the numeric owners and materializes them
// (root only: nobody else may chown).
func TestKeepOwnersPushesAndMaterializesOwners(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("chown needs root")
	}
	keep := func(s *Spec) { s.KeepModes, s.KeepOwners = true, true }
	st := newStore(t)
	c, dir := openCopy(t, st, keep)
	writeLocal(t, dir, "/pg/key", "secret")
	chmodLocal(t, dir, "/pg/key", 0o600)
	chmodLocal(t, dir, "/pg", 0o700)
	for _, p := range []string{"/pg", "/pg/key"} {
		if err := os.Lchown(workPath(dir, p), 999, 998); err != nil {
			t.Fatal(err)
		}
	}
	mustPush(t, c)
	for _, p := range []string{"/pg", "/pg/key"} {
		if n := st.tree(t).Nodes[p]; !sameID(n.UID, idPtr(999)) || !sameID(n.GID, idPtr(998)) {
			t.Fatalf("%s pushed with owner %v:%v, want 999:998", p, n.UID, n.GID)
		}
	}
	if err := os.Lchown(workPath(dir, "/pg/key"), 1000, 998); err != nil {
		t.Fatal(err)
	}
	if res := mustPush(t, c); res.Pushed != 1 {
		t.Fatalf("a chown pushed %d entries, want 1", res.Pushed)
	}
	if n := st.tree(t).Nodes["/pg/key"]; !sameID(n.UID, idPtr(1000)) {
		t.Fatalf("owner after the chown %v", n.UID)
	}

	fresh, fdir := openCopy(t, st, keep)
	mustPull(t, fresh)
	for p, want := range map[string][3]int{"/pg": {0o700, 999, 998}, "/pg/key": {0o600, 1000, 998}} {
		fi, err := os.Lstat(workPath(fdir, p))
		if err != nil {
			t.Fatal(err)
		}
		o, ok := FileOwner(fi)
		if unixMode(fi.Mode()) != uint32(want[0]) || !ok || o.UID != want[1] || o.GID != want[2] {
			t.Fatalf("%s materialized as %o %+v, want %o %d:%d", p, unixMode(fi.Mode()), o, want[0], want[1], want[2])
		}
	}
	if res := mustPush(t, fresh); res.Pushed != 0 {
		t.Fatalf("a freshly pulled copy with owners pushed %d entries", res.Pushed)
	}
}

// A directory deleted locally while the area keeps something new below it
// is made again with the mode the area holds, not pushed with a default.
func TestKeepModesRemadeDirectoryKeepsItsMode(t *testing.T) {
	st := newStore(t)
	st.appendNode(t, "/pg", areaclient.Node{Type: areaclient.TypeDir, MTime: time.Now().UTC(), Mode: modePtr(0o700)})
	st.putWith(t, "/pg/key", []byte("secret"), func(n *areaclient.Node) { n.Mode = modePtr(0o600) })
	c, dir := openCopy(t, st, keepModes)
	mustPull(t, c)
	if err := os.RemoveAll(workPath(dir, "/pg")); err != nil {
		t.Fatal(err)
	}
	st.put(t, "/pg/new.txt", []byte("new")) // not pulled yet
	mustPush(t, c)
	if got := modeOf(t, dir, "/pg"); got != 0o700 {
		t.Fatalf("remade directory mode %o, want 0700", got)
	}
	if m := st.tree(t).Nodes["/pg"].Mode; !modeIs(m, 0o700) {
		t.Fatalf("the area's directory mode became %s", modeStr(m))
	}
	mustPull(t, c)
	if res := mustPush(t, c); res.Pushed != 0 {
		t.Fatalf("the remade directory pushed %d entries", res.Pushed)
	}
}

// With KeepOwners an older index entry owned by the fallback owner (the
// image's user, or the agent's own) is adopted; one with another owner is
// pushed once with it.
func TestKeepOwnersBackfillsAnOlderIndex(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("chown needs root")
	}
	st := newStore(t)
	dir := t.TempDir()
	old := openCopyIn(t, st, dir, nil)
	for _, p := range []string{"/mine.txt", "/image.txt", "/pg.txt"} {
		writeLocal(t, dir, p, p)
		chmodLocal(t, dir, p, 0o644)
	}
	if err := os.Lchown(workPath(dir, "/image.txt"), 4242, 4343); err != nil {
		t.Fatal(err)
	}
	if err := os.Lchown(workPath(dir, "/pg.txt"), 999, 999); err != nil {
		t.Fatal(err)
	}
	mustPush(t, old)
	if err := old.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	before := st.tree(t)

	c := openCopyIn(t, st, dir, func(s *Spec) { s.KeepModes, s.KeepOwners = true, true })
	mustPull(t, c)
	c.SetFallbackOwner(&Owner{UID: 4242, GID: 4343})
	// /mine.txt is the agent's (root's), which is no fallback once the
	// image's user is set: it is backfilled too.
	if res := mustPush(t, c); res.Pushed != 2 {
		t.Fatalf("the first push after the upgrade pushed %d entries, want /pg.txt and /mine.txt", res.Pushed)
	}
	tr := st.tree(t)
	if n := tr.Nodes["/pg.txt"]; !sameID(n.UID, idPtr(999)) || !sameID(n.GID, idPtr(999)) {
		t.Fatalf("/pg.txt backfilled with owner %v:%v", n.UID, n.GID)
	}
	if n := tr.Nodes["/mine.txt"]; !sameID(n.UID, idPtr(0)) {
		t.Fatalf("/mine.txt backfilled with owner %v, want 0", n.UID)
	}
	if tr.Nodes["/image.txt"].VersionID != before.Nodes["/image.txt"].VersionID {
		t.Fatal("an entry owned by the image's user was pushed")
	}
	if res := mustPush(t, c); res.Pushed != 0 {
		t.Fatalf("a second push pushed %d entries", res.Pushed)
	}
}

// Until the fallback owner is known (SetFallbackOwner, which the volume
// runtime calls only once the container exists), a scan neither adopts nor
// backfills the owner of an entry that records none: a push on a failed
// start would otherwise pin the agent's own owner, or push every entry the
// image's user owns. The mode half follows its own rule meanwhile.
func TestKeepOwnersLeavesOwnersAloneUntilTheFallbackIsKnown(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("chown needs root")
	}
	st := newStore(t)
	dir := t.TempDir()
	old := openCopyIn(t, st, dir, nil)
	for p, mode := range map[string]fs.FileMode{"/image.txt": 0o644, "/secret.txt": 0o600, "/pg.txt": 0o644} {
		writeLocal(t, dir, p, p)
		chmodLocal(t, dir, p, mode)
	}
	for p, o := range map[string]Owner{"/image.txt": {4242, 4343}, "/secret.txt": {4242, 4343}, "/pg.txt": {999, 999}} {
		if err := os.Lchown(workPath(dir, p), o.UID, o.GID); err != nil {
			t.Fatal(err)
		}
	}
	mustPush(t, old)
	if err := old.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	st.put(t, "/new.txt", []byte("new")) // pulled without an owner
	before := st.tree(t)

	c := openCopyIn(t, st, dir, func(s *Spec) { s.KeepModes, s.KeepOwners = true, true })
	mustPull(t, c)
	// A failed start: the copy is pushed before the image's user is known.
	if res := mustPush(t, c); res.Pushed != 1 {
		t.Fatalf("a push before the fallback owner pushed %d entries, want only /secret.txt's mode", res.Pushed)
	}
	tr := st.tree(t)
	if n := tr.Nodes["/secret.txt"]; !modeIs(n.Mode, 0o600) || n.UID != nil || n.GID != nil {
		t.Fatalf("/secret.txt backfilled as %s %v:%v, want 0600 without an owner", modeStr(n.Mode), n.UID, n.GID)
	}
	for _, p := range []string{"/image.txt", "/pg.txt", "/new.txt"} {
		if tr.Nodes[p].VersionID != before.Nodes[p].VersionID {
			t.Fatalf("%s was pushed before the fallback owner was known", p)
		}
	}

	// The next start: the image's user is known, and the runtime chowns
	// what the area gives no owner to it.
	c.SetFallbackOwner(&Owner{UID: 4242, GID: 4343})
	if err := os.Lchown(workPath(dir, "/new.txt"), 4242, 4343); err != nil {
		t.Fatal(err)
	}
	if res := mustPush(t, c); res.Pushed != 1 {
		t.Fatalf("the push after the fallback owner pushed %d entries, want /pg.txt", res.Pushed)
	}
	tr = st.tree(t)
	if n := tr.Nodes["/pg.txt"]; !sameID(n.UID, idPtr(999)) || !sameID(n.GID, idPtr(999)) {
		t.Fatalf("/pg.txt backfilled with owner %v:%v, want 999:999", n.UID, n.GID)
	}
	for _, p := range []string{"/image.txt", "/new.txt"} {
		if tr.Nodes[p].VersionID != before.Nodes[p].VersionID {
			t.Fatalf("%s, owned by the image's user, was pushed", p)
		}
	}
	if res := mustPush(t, c); res.Pushed != 0 {
		t.Fatalf("a third push pushed %d entries", res.Pushed)
	}
}

// A KeepModes copy gives every directory it makes its mode, 0755 where the
// area holds none, whatever the agent's umask: otherwise a pull under umask
// 077 would make them 0700 and push that host's umask into the area.
func TestKeepModesDirectoriesIgnoreTheUmask(t *testing.T) {
	old := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(old) })
	st := newStore(t)
	st.put(t, "/d/f.txt", []byte("f"))
	st.put(t, "/gone/old.txt", []byte("old"))
	c, dir := openCopy(t, st, keepModes)
	mustPull(t, c)
	for p, want := range map[string]uint32{"/d": 0o755, "/d/f.txt": 0o644, "/gone": 0o755} {
		if got := modeOf(t, dir, p); got != want {
			t.Errorf("%s materialized as %o under umask 077, want %o", p, got, want)
		}
	}
	if res := mustPush(t, c); res.Pushed != 0 {
		t.Fatalf("a freshly pulled copy pushed %d entries under umask 077", res.Pushed)
	}
	// A directory remade for a push keeps 0755 too.
	if err := os.RemoveAll(workPath(dir, "/gone")); err != nil {
		t.Fatal(err)
	}
	st.put(t, "/gone/new.txt", []byte("new")) // not pulled yet
	mustPush(t, c)
	if got := modeOf(t, dir, "/gone"); got != 0o755 {
		t.Fatalf("a remade directory has mode %o under umask 077, want 0755", got)
	}
	if n := st.tree(t).Nodes["/gone"]; n.Mode != nil {
		t.Fatalf("the remade directory pushed mode %s", modeStr(n.Mode))
	}
}
