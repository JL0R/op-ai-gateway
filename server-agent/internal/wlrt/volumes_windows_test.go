// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"os"
	"testing"
)

// Volumes need area sync, which Windows agents never declare; these
// helpers only keep the tests compiling there.

func fileOwner(t *testing.T, _ string) (uid, gid int) {
	t.Skip("no numeric file owners on Windows")
	return 0, 0
}

func inode(t *testing.T, _ os.FileInfo) uint64 {
	t.Skip("no inode numbers on Windows")
	return 0
}
