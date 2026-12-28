// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vmguest

import (
	"bytes"
	"fmt"
	"strconv"
	"testing"
)

// newcHeader is one parsed newc header.
type newcHeader struct {
	name                         string
	mode, uid, gid, nlink, mtime uint64
	size, rmajor, rminor         uint64
	data                         []byte
}

// parseNewc parses a newc archive up to and including its trailer.
func parseNewc(t *testing.T, b []byte) []newcHeader {
	t.Helper()
	var out []newcHeader
	off := 0
	align := func(n int) int { return (n + 3) &^ 3 }
	for {
		if off+110 > len(b) {
			t.Fatalf("truncated header at %d", off)
		}
		h := b[off : off+110]
		if string(h[:6]) != "070701" {
			t.Fatalf("magic at %d = %q", off, h[:6])
		}
		field := func(i int) uint64 {
			v, err := strconv.ParseUint(string(h[6+8*i:14+8*i]), 16, 32)
			if err != nil {
				t.Fatalf("field %d: %v", i, err)
			}
			return v
		}
		e := newcHeader{
			mode: field(1), uid: field(2), gid: field(3), nlink: field(4), mtime: field(5),
			size: field(6), rmajor: field(9), rminor: field(10),
		}
		nameSize := int(field(11))
		if field(12) != 0 {
			t.Fatalf("check field not zero")
		}
		nameStart := off + 110
		name := b[nameStart : nameStart+nameSize]
		if name[nameSize-1] != 0 {
			t.Fatalf("name %q not NUL-terminated", name)
		}
		e.name = string(name[:nameSize-1])
		dataStart := align(nameStart + nameSize)
		e.data = b[dataStart : dataStart+int(e.size)]
		off = align(dataStart + int(e.size))
		out = append(out, e)
		if e.name == "TRAILER!!!" {
			return out
		}
	}
}

func TestWriteNewcDeterministic(t *testing.T) {
	entries := []CPIOEntry{
		{Name: "sbin/mke2fs", Mode: 0o100755, Data: []byte("mke2fs")},
		{Name: "init", Mode: 0o100755, Data: []byte("op-guest!")},
		{Name: "sbin", Mode: 0o040755},
		{Name: "dev", Mode: 0o040755},
		{Name: "dev/console", Mode: 0o020600, RDevMajor: 5, RDevMinor: 1},
	}
	var a, b bytes.Buffer
	if err := WriteNewc(&a, entries); err != nil {
		t.Fatal(err)
	}
	// The same entries in another order give the same bytes.
	rev := append([]CPIOEntry(nil), entries...)
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	if err := WriteNewc(&b, rev); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a.Bytes(), b.Bytes()) {
		t.Fatal("two runs differ")
	}
	if a.Len()%4 != 0 {
		t.Fatalf("archive length %d not 4-aligned", a.Len())
	}

	got := parseNewc(t, a.Bytes())
	var names []string
	for _, e := range got {
		names = append(names, e.name)
		if e.uid != 0 || e.gid != 0 || e.mtime != 0 {
			t.Errorf("%s: uid=%d gid=%d mtime=%d, want all 0", e.name, e.uid, e.gid, e.mtime)
		}
	}
	want := "[dev dev/console init sbin sbin/mke2fs TRAILER!!!]"
	if fmt.Sprint(names) != want {
		t.Fatalf("names = %v, want %s", names, want)
	}
	byName := map[string]newcHeader{}
	for _, e := range got {
		byName[e.name] = e
	}
	if e := byName["init"]; e.mode != 0o100755 || string(e.data) != "op-guest!" || e.nlink != 1 {
		t.Errorf("init = mode %o nlink %d data %q", e.mode, e.nlink, e.data)
	}
	if e := byName["sbin"]; e.mode != 0o040755 || e.size != 0 || e.nlink != 2 {
		t.Errorf("sbin = mode %o size %d nlink %d", e.mode, e.size, e.nlink)
	}
	if e := byName["dev/console"]; e.mode != 0o020600 || e.rmajor != 5 || e.rminor != 1 {
		t.Errorf("dev/console = mode %o rdev %d:%d", e.mode, e.rmajor, e.rminor)
	}
	if e := byName["TRAILER!!!"]; e.mode != 0 || e.size != 0 || e.nlink != 1 {
		t.Errorf("trailer = mode %o size %d nlink %d", e.mode, e.size, e.nlink)
	}
}

func TestWriteNewcRejectsBadNames(t *testing.T) {
	for _, name := range []string{"", "/init", "a/../b", "..", "a//b", "a/", "TRAILER!!!"} {
		err := WriteNewc(&bytes.Buffer{}, []CPIOEntry{{Name: name, Mode: 0o100644}})
		if err == nil {
			t.Errorf("name %q accepted", name)
		}
	}
	dup := []CPIOEntry{{Name: "init", Mode: 0o100755}, {Name: "init", Mode: 0o100755}}
	if err := WriteNewc(&bytes.Buffer{}, dup); err == nil {
		t.Error("duplicate name accepted")
	}
	if err := WriteNewc(&bytes.Buffer{}, []CPIOEntry{{Name: "d", Mode: 0o040755, Data: []byte("x")}}); err == nil {
		t.Error("directory with data accepted")
	}
}
