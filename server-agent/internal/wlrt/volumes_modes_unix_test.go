// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build !windows

package wlrt

import (
	"context"
	"net/http/httptest"
	"op-ai-server-agent/internal/areaclient"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// modeBits is the mode of path with setuid, setgid and sticky.
func modeBits(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode() & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
}

// mirrorTree copies the whole mode (setuid, setgid and sticky included) of
// new and existing entries, follows a chmod of an unchanged file or
// directory, and with keepOwners each entry's owner (checked as root).
func TestMirrorTreeKeepsModesAndOwners(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root := os.Geteuid() == 0
	must(os.Mkdir(filepath.Join(src, "pg"), 0o700))
	must(os.WriteFile(filepath.Join(src, "pg", "key"), []byte("secret"), 0o600))
	must(os.WriteFile(filepath.Join(src, "tool"), []byte("#!/bin/sh\n"), 0o755))
	must(os.Mkdir(filepath.Join(src, "shared"), 0o755))
	if root { // before the chmod: a chown clears setuid
		for _, p := range []string{"pg", "pg/key", "tool"} {
			must(os.Lchown(filepath.Join(src, p), 999, 998))
		}
	}
	for p, m := range map[string]os.FileMode{
		"pg": 0o700, "pg/key": 0o600, "tool": 0o750 | os.ModeSetuid, "shared": 0o770 | os.ModeSetgid | os.ModeSticky,
	} {
		must(os.Chmod(filepath.Join(src, p), m))
	}
	check := func(want map[string]os.FileMode) {
		t.Helper()
		for p, m := range want {
			if got := modeBits(t, filepath.Join(dst, p)); got != m {
				t.Errorf("%s mirrored as %v, want %v", p, got, m)
			}
		}
		if !root {
			return
		}
		for _, p := range []string{"pg", "pg/key", "tool"} {
			if uid, gid := fileOwner(t, filepath.Join(dst, p)); uid != 999 || gid != 998 {
				t.Errorf("%s mirrored with owner %d:%d, want 999:998", p, uid, gid)
			}
		}
	}
	must(mirrorTree(src, dst, true))
	check(map[string]os.FileMode{
		"pg": 0o700, "pg/key": 0o600, "tool": 0o750 | os.ModeSetuid, "shared": 0o770 | os.ModeSetgid | os.ModeSticky,
	})

	// A chmod alone reaches an existing file and directory, in place.
	fi, _ := os.Stat(filepath.Join(dst, "pg", "key"))
	ino := inode(t, fi)
	must(os.Chmod(filepath.Join(src, "pg", "key"), 0o640))
	must(os.Chmod(filepath.Join(src, "pg"), 0o750))
	must(mirrorTree(src, dst, true))
	check(map[string]os.FileMode{"pg": 0o750, "pg/key": 0o640})
	if fi, _ := os.Stat(filepath.Join(dst, "pg", "key")); inode(t, fi) != ino {
		t.Fatal("a chmod copied the file again")
	}
	if root {
		// A chown alone reaches it too.
		must(os.Lchown(filepath.Join(src, "pg", "key"), 1000, 998))
		must(mirrorTree(src, dst, true))
		if uid, _ := fileOwner(t, filepath.Join(dst, "pg", "key")); uid != 1000 {
			t.Fatalf("a chown mirrored as uid %d, want 1000", uid)
		}
	}
}

// A volume's 0700 directory and 0600 file come back with their modes in a
// fresh working copy after a stop, and as root with their owner 999; an
// entry the area holds without an owner (written before the upgrade) takes
// the image's user as before, without being pushed for it.
func TestVolumeKeepsModesAndOwnersInAFreshWorkingCopy(t *testing.T) {
	fd := newFakeDocker()
	fd.imageUser = "4242:4343"
	h, dir := volumeHarness(t, fd)
	vl := newVolumeListener(t, fd)
	seedVolume(t, vl.srv, "seeded.txt", "from an older agent")
	seeded := volumeTree(t, vl.srv).Nodes["/seeded.txt"].VersionID
	spec := volumeSpec(vl.srv, true)
	h.r.Apply(docOf(spec))
	h.waitState("vc", StateRunning)
	id := fd.byName("op-wl-vc").id
	vol := volDir(dir, "vc", testAreaB)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root := os.Geteuid() == 0
	must(os.Mkdir(filepath.Join(vol, "pg"), 0o700))
	must(os.WriteFile(filepath.Join(vol, "pg", "key"), []byte("secret"), 0o600))
	must(os.WriteFile(filepath.Join(vol, "plain.txt"), []byte("plain"), 0o644))
	must(os.Chmod(filepath.Join(vol, "pg"), 0o700))
	must(os.Chmod(filepath.Join(vol, "pg", "key"), 0o600))
	must(os.Chmod(filepath.Join(vol, "plain.txt"), 0o644))
	if root {
		must(os.Lchown(filepath.Join(vol, "pg"), 999, 999))
		must(os.Lchown(filepath.Join(vol, "pg", "key"), 999, 999))
	}
	h.r.Apply(docOf())
	h.waitFor("removal", func() bool { return !fd.has(id) })
	h.settled()
	tr := volumeTree(t, vl.srv)
	if m := tr.Nodes["/pg"].Mode; m == nil || *m != 0o700 {
		t.Fatalf("pushed directory mode %v, want 0700", m)
	}
	if m := tr.Nodes["/pg/key"].Mode; m == nil || *m != 0o600 {
		t.Fatalf("pushed file mode %v, want 0600", m)
	}
	if n := tr.Nodes["/seeded.txt"]; n.VersionID != seeded || n.Mode != nil || n.UID != nil {
		t.Fatalf("the unchanged older entry was pushed again: %+v", n)
	}

	// A fresh working copy (a move to another server has none).
	must(os.RemoveAll(filepath.Join(dir, "vc")))
	h.r.Apply(docOf(spec))
	h.waitState("vc", StateRunning)
	for p, want := range map[string]os.FileMode{"pg": 0o700, "pg/key": 0o600, "plain.txt": 0o644} {
		if got := modeBits(t, filepath.Join(vol, p)); got != want {
			t.Errorf("%s came back as %v, want %v", p, got, want)
		}
	}
	if !root {
		return
	}
	// plain.txt was written by root and keeps that owner; seeded.txt has
	// none in the area and takes the image's user.
	for p, want := range map[string][2]int{"pg": {999, 999}, "pg/key": {999, 999}, "plain.txt": {0, 0}, "seeded.txt": {4242, 4343}} {
		if uid, gid := fileOwner(t, filepath.Join(vol, p)); uid != want[0] || gid != want[1] {
			t.Errorf("%s came back owned by %d:%d, want %d:%d", p, uid, gid, want[0], want[1])
		}
	}
}

func volumeTree(t *testing.T, srv *httptest.Server) *areaclient.Tree {
	t.Helper()
	tr, err := volumeClient(t, srv).LoadTree(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

// TestVolumeMountPointIgnoresTheUmask: a new vol/ directory (the mount point)
// is 0755 under a restrictive umask, so a non-root image user can reach it; an
// existing one keeps the mode the container gave it.
func TestVolumeMountPointIgnoresTheUmask(t *testing.T) {
	old := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(old) })
	dir := t.TempDir()
	v := &volumeCopy{vol: filepath.Join(dir, "vol"), work: filepath.Join(dir, "work")}
	if err := openVolumeTree(v); err != nil {
		t.Fatal(err)
	}
	if got := modeBits(t, v.vol); got != 0o755 {
		t.Fatalf("new vol/ has mode %o, want 755", got)
	}
	if err := os.Chmod(v.vol, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := openVolumeTree(v); err != nil {
		t.Fatal(err)
	}
	if got := modeBits(t, v.vol); got != 0o700 {
		t.Fatalf("existing vol/ has mode %o, want the container's 700", got)
	}
}
