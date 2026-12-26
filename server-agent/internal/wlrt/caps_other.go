// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build !linux

package wlrt

import (
	"os"
	"runtime"
)

// volumeCapable: without Linux capabilities only root may read and own a
// container's files; Windows keeps no volumes at all.
func volumeCapable() bool {
	return runtime.GOOS != "windows" && os.Geteuid() == 0
}

// chownCapable: without Linux capabilities only root may give a file any
// owner.
func chownCapable() bool { return volumeCapable() }
