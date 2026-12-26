// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areasync

import (
	"io/fs"
	"os"
)

// Windows has no FIFOs in the tree; no extra flags.
const (
	fileOpenFlags = 0
	dirOpenFlags  = 0
)

// sameInode cannot compare an Lstat result of an os.Root with an open
// file's on Windows (no file index without a path); it accepts. Windows has
// no FIFOs, and a link needs privileges the workload does not have there.
func sameInode(os.FileInfo, os.FileInfo) bool { return true }

// ownersTracked: Windows has no numeric owners (and keeps no volumes).
const ownersTracked = false

// FileOwner reports no owner on Windows.
func FileOwner(fs.FileInfo) (Owner, bool) { return Owner{}, false }
