// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build !windows

package wlrt

import (
	"os"
	"syscall"
	"testing"
)

func fileOwner(t *testing.T, path string) (uid, gid int) {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	st := fi.Sys().(*syscall.Stat_t)
	return int(st.Uid), int(st.Gid)
}

func inode(t *testing.T, fi os.FileInfo) uint64 {
	t.Helper()
	if fi == nil {
		t.Fatal("no file info")
	}
	return fi.Sys().(*syscall.Stat_t).Ino
}
