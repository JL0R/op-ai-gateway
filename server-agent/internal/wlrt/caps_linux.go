// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"bufio"
	"os"
	"strconv"
	"strings"
)

// The capability numbers volumes need (VolumeCapable).
const (
	capChown         = 0
	capDACOverride   = 1
	capDACReadSearch = 2
	capFowner        = 3
)

var volumeCaps = []uint{capChown, capDACOverride, capDACReadSearch, capFowner}

// volumeCapable reads the effective capability set of the process
// (/proc/self/status, CapEff); unreadable, it falls back to running as
// root.
func volumeCapable() bool {
	f, err := os.Open("/proc/self/status")
	if err != nil {
		return os.Geteuid() == 0
	}
	defer func() { _ = f.Close() }()
	return hasVolumeCaps(bufio.NewScanner(f), os.Geteuid())
}

// hasVolumeCaps reports whether the CapEff line of a /proc status holds
// every volumeCaps bit; without the line, whether euid is root.
func hasVolumeCaps(sc *bufio.Scanner, euid int) bool {
	for sc.Scan() {
		hex, ok := strings.CutPrefix(sc.Text(), "CapEff:")
		if !ok {
			continue
		}
		eff, err := strconv.ParseUint(strings.TrimSpace(hex), 16, 64)
		if err != nil {
			return euid == 0
		}
		for _, c := range volumeCaps {
			if eff&(1<<c) == 0 {
				return false
			}
		}
		return true
	}
	return euid == 0
}
