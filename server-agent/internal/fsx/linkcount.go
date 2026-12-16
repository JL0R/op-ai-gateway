// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package fsx holds small filesystem helpers shared by the storage blob
// store and AI-server dedup: hardlink counts, link-support detection, the
// file-in-use check of a rename, and the path-free text of an error for a
// log line (PathFree).
package fsx

import (
	"errors"
	"syscall"
)

// IsLinkUnsupported reports whether err from os.Link (or a wrapper around it,
// including *os.LinkError) means hardlinks cannot be used between these two
// paths, so the caller should fall back to copying. It matches by errors.Is.
//
// Treated as unsupported:
//   - EXDEV / ERROR_NOT_SAME_DEVICE: source and target are on different
//     filesystems or volumes.
//   - EPERM: Linux and macOS return it from link(2) on filesystems that
//     have no hardlinks (FAT, exFAT, some FUSE and network mounts) and
//     under protected_hardlinks.
//   - ENOTSUP / EOPNOTSUPP / ERROR_NOT_SUPPORTED / ERROR_INVALID_FUNCTION:
//     the filesystem does not implement links (for example FAT or exFAT on
//     Windows).
//   - ERROR_ACCESS_DENIED (Windows): the Windows counterpart of EPERM; some
//     filesystems and network shares refuse CreateHardLink with it. The
//     fallback is a copy, so an actual permission problem surfaces there.
//
// Not treated as unsupported: EMLINK (the filesystem supports links but this
// inode hit its link limit; a copy is a policy choice, not a capability
// fallback, so the caller decides), and ordinary errors such as ENOENT,
// EEXIST or permission failures, which the caller must handle itself.
func IsLinkUnsupported(err error) bool {
	if err == nil {
		return false
	}
	for _, target := range []error{syscall.EXDEV, syscall.EPERM, syscall.ENOTSUP, syscall.EOPNOTSUPP} {
		if errors.Is(err, target) {
			return true
		}
	}
	return isPlatformLinkUnsupported(err)
}

// IsLinkLimit reports whether err from os.Link (or a wrapper around it) means
// the source inode already has as many hardlinks as the filesystem allows
// (EMLINK; ERROR_TOO_MANY_LINKS on Windows). Links work there in general, so
// the caller decides whether to store an independent copy instead.
func IsLinkLimit(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, syscall.EMLINK) || isPlatformLinkLimit(err)
}

// IsFileInUse reports whether err (from a rename or remove, or a wrapper
// around one) means another process holds the file open in a way that
// forbids the operation for now: on Windows ERROR_SHARING_VIOLATION or
// ERROR_LOCK_VIOLATION (an opener that did not share delete access). Unix
// never refuses a rename over an open file, so it is always false there.
func IsFileInUse(err error) bool {
	if err == nil {
		return false
	}
	return isPlatformFileInUse(err)
}
