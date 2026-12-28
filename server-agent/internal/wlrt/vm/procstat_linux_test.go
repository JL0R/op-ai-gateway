// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build linux

package vm

import (
	"os"
	"strings"
	"testing"
)

func TestProcStatSelf(t *testing.T) {
	// Burn a little CPU so utime+stime is past one tick.
	x := 0
	for i := range 50_000_000 {
		x += i % 7
	}
	_ = x
	cpu, rss, err := readProcStat(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if cpu == 0 || cpu%(1e9/clkTck) != 0 {
		t.Errorf("cpu %d ns: want a positive multiple of one tick", cpu)
	}
	if page := uint64(os.Getpagesize()); rss == 0 || rss%page != 0 {
		t.Errorf("rss %d bytes: want a positive multiple of the page size", rss)
	}
	cmd, err := readCmdline(os.Getpid())
	if err != nil || !strings.Contains(cmd, os.Args[0]) {
		t.Errorf("cmdline %q, %v; want it to name %s", cmd, err, os.Args[0])
	}
	if _, _, err := readProcStat(0x7fffffff); err == nil {
		t.Error("a missing pid must fail")
	}
}
