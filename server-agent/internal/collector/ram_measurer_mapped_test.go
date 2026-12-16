// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package collector

import (
	"os"
	"path/filepath"
	"testing"
)

// mappedTestFileMB is the size of the file TestRAMMeasurerCountsResidentMappedFilePages
// maps, and mappedTestMinGrowthMB the growth it requires: three quarters of
// it, so heap noise and the odd page the OS has not faulted in yet cannot
// fail the test, while a measurer that ignores mapped pages (which would see
// almost no growth at all) still does.
const (
	mappedTestFileMB      = 128
	mappedTestMinGrowthMB = mappedTestFileMB * 3 / 4
)

// TestRAMMeasurerCountsResidentMappedFilePages pins that resident pages of a
// mapped file count as the process's RAM. Model servers mmap their weights
// (llama.cpp by default, and with `--load-mode mmap --lazy-mode on` CPU tensors
// are faulted in only when first touched), so a measurer that leaves mapped
// pages out under-charges a model by most of its host-RAM footprint. The
// Windows measurer once read the private working set, which excludes every
// page of a mapped file view; this test fails against that metric on Windows
// and passes against RSS and the working set.
//
// The file is written first, which puts it in the page cache but not in this
// process's resident set; only touching the mapping makes the pages resident
// in this process. The platform mapping is mapFileReadOnly
// (ram_measurer_mapped_unix_test.go / ram_measurer_mapped_windows_test.go).
func TestRAMMeasurerCountsResidentMappedFilePages(t *testing.T) {
	m := newTestRAMMeasurer(t)
	pid := os.Getpid()

	path := filepath.Join(t.TempDir(), "weights.bin")
	writeMappedTestFile(t, path, int64(mappedTestFileMB)*bytesPerMB)

	before, ok := m([]int{pid})[pid]
	if !ok {
		t.Fatalf("no reading for this process before mapping")
	}

	data := mapFileReadOnly(t, path)
	var sum byte
	for i := 0; i < len(data); i += 4096 {
		sum += data[i] // fault every page in
	}

	after, ok := m([]int{pid})[pid]
	if !ok {
		t.Fatalf("no reading for this process after touching the mapping")
	}
	if growth := after - before; growth < mappedTestMinGrowthMB {
		t.Fatalf("measured RAM grew by %d MB (%d -> %d) after touching a %d MB mapped file, want at least %d MB (checksum %d)",
			growth, before, after, mappedTestFileMB, mappedTestMinGrowthMB, sum)
	}
}

// writeMappedTestFile writes size bytes of non-zero data to path through a
// small reused buffer, so the write itself does not grow this process's heap
// by anything near the size measured afterwards.
func writeMappedTestFile(t *testing.T, path string, size int64) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, bytesPerMB)
	for i := range buf {
		buf[i] = byte(i%251) + 1
	}
	for written := int64(0); written < size; written += int64(len(buf)) {
		if _, err := f.Write(buf); err != nil {
			f.Close()
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}
