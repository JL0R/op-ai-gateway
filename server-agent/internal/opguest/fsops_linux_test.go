// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package opguest

import (
	"archive/tar"
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// TestApplyLayerOwnersModesXattrsOSFS is the real-syscall variant of
// TestApplyLayerOwnersModesXattrs and TestApplyLayerDevicesViaMknod: chown
// must not drop setuid or the file capability, and device numbers must
// round-trip. It needs root (the Linux container run).
func TestApplyLayerOwnersModesXattrsOSFS(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	root := t.TempDir()
	// VFS_CAP_REVISION_2 with the effective flag, permitted CAP_NET_RAW.
	capability := []byte{1, 0, 0, 2, 0, 0x20, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	ping := fileEnt("usr/bin/ping", "PING", 0o4755)
	ping.hdr.Uid, ping.hdr.Gid = 1000, 1000
	ping.hdr.PAXRecords = map[string]string{"SCHILY.xattr.security.capability": string(capability)}
	link := symlinkEnt("usr/bin/p", "ping")
	link.hdr.Uid, link.hdr.Gid = 1001, 1002
	sgid := fileEnt("usr/bin/wall", "W", 0o2755)
	sgid.hdr.Uid, sgid.hdr.Gid = 0, 5
	null := ent{hdr: tar.Header{Typeflag: tar.TypeChar, Name: "dev/null", Mode: 0o666, Devmajor: 1, Devminor: 3}}
	big := ent{hdr: tar.Header{Typeflag: tar.TypeBlock, Name: "dev/big", Mode: 0o600, Devmajor: 259, Devminor: 300}}
	fifo := ent{hdr: tar.Header{Typeflag: tar.TypeFifo, Name: "run/fifo", Mode: 0o620}}
	if err := ApplyLayer(root, bytes.NewReader(tarOf(t, ping, link, sgid, null, big, fifo)), mediaTypeOCILayer, OSFS()); err != nil {
		t.Fatalf("ApplyLayer: %v", err)
	}

	pingPath := filepath.Join(root, "usr/bin/ping")
	assertOwner(t, pingPath, 1000, 1000)
	assertOwner(t, filepath.Join(root, "usr/bin/p"), 1001, 1002)
	assertOwner(t, filepath.Join(root, "usr/bin/wall"), 0, 5)
	assertMode(t, pingPath, fs.ModeSetuid|0o755)
	assertMode(t, filepath.Join(root, "usr/bin/wall"), fs.ModeSetgid|0o755)
	buf := make([]byte, 64)
	if n, err := unix.Lgetxattr(pingPath, "security.capability", buf); err != nil {
		t.Errorf("security.capability: %v", err)
	} else if !bytes.Equal(buf[:n], capability) {
		t.Errorf("security.capability = %x, want %x", buf[:n], capability)
	}

	for _, c := range []struct {
		name         string
		kind         uint32
		perm         uint32
		major, minor uint32
	}{
		{"dev/null", unix.S_IFCHR, 0o666, 1, 3},
		{"dev/big", unix.S_IFBLK, 0o600, 259, 300},
		{"run/fifo", unix.S_IFIFO, 0o620, 0, 0},
	} {
		var st unix.Stat_t
		if err := unix.Lstat(filepath.Join(root, c.name), &st); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if st.Mode&unix.S_IFMT != c.kind || st.Mode&0o7777 != c.perm {
			t.Errorf("%s mode = %o, want type %o perm %o", c.name, st.Mode, c.kind, c.perm)
		}
		if unix.Major(st.Rdev) != c.major || unix.Minor(st.Rdev) != c.minor {
			t.Errorf("%s dev = %d:%d, want %d:%d", c.name, unix.Major(st.Rdev), unix.Minor(st.Rdev), c.major, c.minor)
		}
	}
}

func assertOwner(t *testing.T, path string, uid, gid uint32) {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	st := fi.Sys().(*syscall.Stat_t)
	if st.Uid != uid || st.Gid != gid {
		t.Errorf("%s owner = %d:%d, want %d:%d", path, st.Uid, st.Gid, uid, gid)
	}
}
