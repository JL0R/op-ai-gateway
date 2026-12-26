// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build unix

package areasync

import (
	"io/fs"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// Open flags for reading the working tree: never block on a FIFO, and for a
// directory refuse anything else. O_NOFOLLOW does not stop os.Root from
// following a final link that stays inside the root, so every open that
// matters is also checked against the Lstat before it (sameInode).
const (
	fileOpenFlags = unix.O_NOFOLLOW | unix.O_NONBLOCK
	dirOpenFlags  = fileOpenFlags | unix.O_DIRECTORY
)

// sameInode reports whether two infos describe the same file (device and
// inode).
func sameInode(a, b os.FileInfo) bool { return os.SameFile(a, b) }

// ownersTracked is whether the host has numeric owners to read and set.
const ownersTracked = true

// FileOwner is the numeric owner of fi (an Lstat or Stat result); false
// when the host does not report one.
func FileOwner(fi fs.FileInfo) (Owner, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return Owner{}, false
	}
	return Owner{UID: int(st.Uid), GID: int(st.Gid)}, true
}
