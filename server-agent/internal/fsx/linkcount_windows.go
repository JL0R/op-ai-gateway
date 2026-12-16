// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build windows

package fsx

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// LinkCount returns the number of hardlinks to the open file (1 when it has
// no extra links), read via GetFileInformationByHandle.
func LinkCount(f *os.File) (uint64, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info); err != nil {
		return 0, err
	}
	return uint64(info.NumberOfLinks), nil
}

func isPlatformLinkUnsupported(err error) bool {
	for _, target := range []error{
		windows.ERROR_NOT_SAME_DEVICE,
		windows.ERROR_NOT_SUPPORTED,
		windows.ERROR_INVALID_FUNCTION,
		windows.ERROR_ACCESS_DENIED,
	} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

func isPlatformLinkLimit(err error) bool { return errors.Is(err, windows.ERROR_TOO_MANY_LINKS) }

func isPlatformFileInUse(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}

// LinkCountOf returns the link count an Lstat or Stat result carries; on
// Windows it carries none (ok is false), so the caller opens the file and
// asks LinkCount.
func LinkCountOf(os.FileInfo) (n uint64, ok bool) { return 0, false }
