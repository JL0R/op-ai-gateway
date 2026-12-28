// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build !linux

package vm

import "errors"

var errNoProc = errors.New("vm: /proc is only available on linux")

// readProcStat is unsupported off Linux.
func readProcStat(int) (cpuNanos, rssBytes uint64, err error) { return 0, 0, errNoProc }

// readCmdline is unsupported off Linux, so no leftover pid is ever
// signalled there.
func readCmdline(int) (string, error) { return "", errNoProc }
