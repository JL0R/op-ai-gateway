// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build !unix

package imagepack

import "io/fs"

// fileOwner knows no owner and no inode identity off Unix: every file is
// owned by root and has a single path.
func fileOwner(fs.FileInfo) (uid, gid int, inode string) { return 0, 0, "" }
