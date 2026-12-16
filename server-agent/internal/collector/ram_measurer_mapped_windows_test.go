// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build windows

package collector

import (
	"os"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// mapFileReadOnly maps the whole file at path as a read-only file view, the
// way a model server maps its weights, and unmaps it when the test ends.
// Every page of such a view is shareable to Windows, which is what the private
// working set left out.
func mapFileReadOnly(t *testing.T, path string) []byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	st, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	size := uintptr(st.Size())
	h, err := windows.CreateFileMapping(windows.Handle(f.Fd()), nil, windows.PAGE_READONLY, 0, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = windows.CloseHandle(h) })
	addr, err := windows.MapViewOfFile(h, windows.FILE_MAP_READ, 0, 0, size)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = windows.UnmapViewOfFile(addr) })
	return unsafe.Slice((*byte)(unsafe.Add(unsafe.Pointer(nil), addr)), size)
}
