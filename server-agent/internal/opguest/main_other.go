// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build !linux

package opguest

import (
	"fmt"
	"os"
	"syscall"
)

// Main is op-guest's entry point; the guest is Linux only.
func Main() int {
	fmt.Fprintln(os.Stderr, "op-guest runs only on Linux")
	return 2
}

// signalByName knows the signals every GOOS defines, which is enough for
// the portable tests; the guest itself resolves names on Linux.
func signalByName(name string) (os.Signal, bool) {
	s, ok := map[string]syscall.Signal{
		"SIGHUP":  syscall.SIGHUP,
		"SIGINT":  syscall.SIGINT,
		"SIGQUIT": syscall.SIGQUIT,
		"SIGKILL": syscall.SIGKILL,
		"SIGTERM": syscall.SIGTERM,
	}[name]
	return s, ok
}
