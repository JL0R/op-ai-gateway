// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build !windows

package fsx

import (
	"fmt"
	"os"
	"syscall"
)

// LinkCount returns the number of hardlinks to the open file (1 when it has
// no extra links), read from fstat on the handle.
func LinkCount(f *os.File) (uint64, error) {
	fi, err := f.Stat()
	if err != nil {
		return 0, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("fsx: no stat_t for %s", f.Name())
	}
	return uint64(st.Nlink), nil //nolint:unconvert // Nlink is uint16 or uint32 depending on the platform
}

func isPlatformLinkUnsupported(error) bool { return false }

func isPlatformLinkLimit(error) bool { return false }

func isPlatformFileInUse(error) bool { return false }

// LinkCountOf returns the link count an Lstat or Stat result carries (ok is
// false when it carries none), so a caller that already stat'ed a path needs
// no open.
func LinkCountOf(fi os.FileInfo) (n uint64, ok bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Nlink), true //nolint:unconvert // Nlink is uint16 or uint32 depending on the platform
}
