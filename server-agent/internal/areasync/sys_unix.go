// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build unix

package areasync

import "golang.org/x/sys/unix"

// Open flags for reading the working tree: never follow a final link, never
// block on a FIFO, and for a directory refuse anything else.
const (
	fileOpenFlags = unix.O_NOFOLLOW | unix.O_NONBLOCK
	dirOpenFlags  = fileOpenFlags | unix.O_DIRECTORY
)
