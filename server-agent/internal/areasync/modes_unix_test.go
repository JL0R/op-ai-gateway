// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build unix

package areasync

import (
	"context"
	"io/fs"
	"op-ai-server-agent/internal/areaclient"
	"os"
	"path/filepath"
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
	if m := tr.Nodes["/pg/key"].Mode; m != 0o644 {
		t.Fatalf("pushed file mode %o, want 0644", m)
	}
	if m := tr.Nodes["/pg"].Mode; m != 0o755 {
		t.Fatalf("pushed directory mode %o, want 0755", m)
	}

	chmodLocal(t, dir, "/pg/key", 0o600)
	chmodLocal(t, dir, "/pg", 0o700)
	if res := mustPush(t, c); res.Pushed != 2 {
		t.Fatalf("a chmod of a file and a directory pushed %d entries, want 2", res.Pushed)
	}
	tr = st.tree(t)
	if m := tr.Nodes["/pg/key"].Mode; m != 0o600 {
		t.Fatalf("file mode after the chmod %o, want 0600", m)
	}
	if m := tr.Nodes["/pg"].Mode; m != 0o700 {
		t.Fatalf("directory mode after the chmod %o, want 0700", m)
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
	st.appendNode(t, "/pg", areaclient.Node{Type: areaclient.TypeDir, MTime: time.Now().UTC(), Mode: 0o700})
	st.putWith(t, "/pg/key", []byte("secret"), func(n *areaclient.Node) { n.Mode = 0o600 })
	st.putWith(t, "/bin/tool", []byte("#!/bin/sh\n"), func(n *areaclient.Node) { n.Exec, n.Mode = true, 0o4750 })
	st.appendNode(t, "/shared", areaclient.Node{Type: areaclient.TypeDir, MTime: time.Now().UTC(), Mode: 0o3770})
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
	st.appendNode(t, "/pg", areaclient.Node{Type: areaclient.TypeDir, MTime: time.Now().UTC(), Mode: 0o755})
	st.putWith(t, "/pg/key", []byte("secret"), func(n *areaclient.Node) { n.Mode = 0o644 })
	c, dir := openCopy(t, st, keepModes)
	mustPull(t, c)
	tr := st.tree(t)
	d, f := tr.Nodes["/pg"], tr.Nodes["/pg/key"]
	dBase, fBase := d.VersionID, f.VersionID
	d.Mode, f.Mode, d.VersionID, f.VersionID = 0o700, 0o600, "", ""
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
// does not push its files again for their modes: it adopts the local
// modes, and only a later chmod is a change.
func TestKeepModesAdoptsAnOlderIndexWithoutPushing(t *testing.T) {
	st := newStore(t)
	dir := t.TempDir()
	old := openCopyIn(t, st, dir, nil)
	writeLocal(t, dir, "/pg/key", "secret")
	writeLocal(t, dir, "/plain.txt", "plain")
	chmodLocal(t, dir, "/pg/key", 0o600)
	chmodLocal(t, dir, "/pg", 0o700)
	mustPush(t, old)
	if err := old.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	head := st.tree(t).Seq

	c := openCopyIn(t, st, dir, keepModes)
	mustPull(t, c)
	if res := mustPush(t, c); res.Pushed != 0 {
		t.Fatalf("the first push after the upgrade pushed %d entries, want none", res.Pushed)
	}
	if seq := st.tree(t).Seq; seq != head {
		t.Fatalf("the area moved from %d to %d", head, seq)
	}
	if m := st.tree(t).Nodes["/pg/key"].Mode; m != 0 {
		t.Fatalf("an adopted file carries mode %o in the area", m)
	}
	chmodLocal(t, dir, "/pg/key", 0o640)
	if res := mustPush(t, c); res.Pushed != 1 {
		t.Fatalf("a chmod after the upgrade pushed %d entries, want 1", res.Pushed)
	}
	if m := st.tree(t).Nodes["/pg/key"].Mode; m != 0o640 {
		t.Fatalf("mode after the chmod %o, want 0640", m)
	}
}

// A copy without KeepModes (an agent session's, a state area's) never puts
// a mode or an owner in the area, nor applies one it finds.
func TestCopyWithoutKeepModesSendsNoModes(t *testing.T) {
	st := newStore(t)
	st.putWith(t, "/given.txt", []byte("given"), func(n *areaclient.Node) { n.Mode, n.UID, n.GID = 0o600, idPtr(999), idPtr(999) })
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
		if n := st.tree(t).Nodes[p]; n.Mode != 0 || n.UID != nil || n.GID != nil {
			t.Fatalf("%s pushed with mode %o uid %v gid %v", p, n.Mode, n.UID, n.GID)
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
	st.appendNode(t, "/pg", areaclient.Node{Type: areaclient.TypeDir, MTime: time.Now().UTC(), Mode: 0o700})
	st.putWith(t, "/pg/key", []byte("secret"), func(n *areaclient.Node) { n.Mode = 0o600 })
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
	if m := st.tree(t).Nodes["/pg"].Mode; m != 0o700 {
		t.Fatalf("the area's directory mode became %o", m)
	}
	mustPull(t, c)
	if res := mustPush(t, c); res.Pushed != 0 {
		t.Fatalf("the remade directory pushed %d entries", res.Pushed)
	}
}
