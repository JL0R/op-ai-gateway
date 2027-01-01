// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build unix

package imagepack

import (
	"fmt"
	"io/fs"
	"syscall"
)

// fileOwner returns the owner of a file and, when the file has more than one
// link, its inode identity (device and inode number); "" otherwise.
func fileOwner(info fs.FileInfo) (uid, gid int, inode string) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, ""
	}
	//nolint:unconvert // the Stat_t field types differ between platforms
	if uint64(st.Nlink) > 1 {
		inode = fmt.Sprintf("%d:%d", uint64(st.Dev), uint64(st.Ino))
	}
	return int(st.Uid), int(st.Gid), inode
}
