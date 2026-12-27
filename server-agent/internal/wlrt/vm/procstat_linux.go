// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build linux

package vm

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// clkTck is USER_HZ, the unit of /proc/<pid>/stat's times: 100 on every
// Linux the agent supports.
const clkTck = 100

var errProcStat = errors.New("vm: malformed /proc stat")

// readProcStat returns a process's CPU time (utime + stime) in ns and its
// resident set size in bytes.
func readProcStat(pid int) (cpuNanos, rssBytes uint64, err error) {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, 0, err
	}
	// The command name in field 2 may hold spaces and parentheses: the
	// fields that follow start after its last ')'. utime and stime are
	// fields 14 and 15, so 11 and 12 after field 3 (the state).
	i := bytes.LastIndexByte(stat, ')')
	if i < 0 {
		return 0, 0, errProcStat
	}
	f := strings.Fields(string(stat[i+1:]))
	if len(f) < 13 {
		return 0, 0, errProcStat
	}
	utime, err1 := strconv.ParseUint(f[11], 10, 64)
	stime, err2 := strconv.ParseUint(f[12], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, 0, errProcStat
	}
	statm, err := os.ReadFile(fmt.Sprintf("/proc/%d/statm", pid))
	if err != nil {
		return 0, 0, err
	}
	m := strings.Fields(string(statm))
	if len(m) < 2 {
		return 0, 0, errProcStat
	}
	rss, err := strconv.ParseUint(m[1], 10, 64)
	if err != nil {
		return 0, 0, errProcStat
	}
	return (utime + stime) * (1e9 / clkTck), rss * uint64(os.Getpagesize()), nil
}

// readCmdline returns /proc/<pid>/cmdline (arguments NUL-separated); a
// zombie's is empty.
func readCmdline(pid int) (string, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	return string(data), err
}
