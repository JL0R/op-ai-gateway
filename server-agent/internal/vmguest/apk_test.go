// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vmguest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"strings"
	"testing"
)

type tarFile struct {
	name string
	data string
	dir  bool
}

// tarSegment is one apk segment: a gzip member holding a tar stream. Like
// apk's signature and control segments it omits the end-of-archive blocks
// unless closed is set (apk's data segment).
func tarSegment(t *testing.T, files []tarFile, closed bool) []byte {
	t.Helper()
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	for _, f := range files {
		h := &tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.data)), Typeflag: tar.TypeReg}
		if f.dir {
			h = &tar.Header{Name: f.name, Mode: 0o755, Typeflag: tar.TypeDir}
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(f.data)); err != nil {
			t.Fatal(err)
		}
	}
	if closed {
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
	} else if err := tw.Flush(); err != nil {
		t.Fatal(err)
	}
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	if _, err := zw.Write(raw.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return gz.Bytes()
}

// syntheticAPK is a three-segment apk (signature, control, data) for arch.
func syntheticAPK(t *testing.T, arch string, data []tarFile) []byte {
	t.Helper()
	var apk bytes.Buffer
	apk.Write(tarSegment(t, []tarFile{{name: ".SIGN.RSA.key.rsa.pub", data: "sig"}}, false))
	apk.Write(tarSegment(t, []tarFile{{name: ".PKGINFO", data: "pkgname = linux-virt\narch = " + arch + "\n"}}, false))
	apk.Write(tarSegment(t, data, true))
	return apk.Bytes()
}

func TestExtractAPK(t *testing.T) {
	apk := syntheticAPK(t, "x86_64", []tarFile{
		{name: "boot/", dir: true},
		{name: "boot/vmlinuz-virt", data: "KERNEL"},
		{name: "lib/modules/1.0-virt/", dir: true},
		{name: "lib/modules/1.0-virt/modules.dep", data: "kernel/fs/a.ko.gz:\n"},
		{name: "lib/modules/1.0-virt/kernel/fs/a.ko.gz", data: "A"},
	})
	got, err := ExtractAPK(bytes.NewReader(apk), func(name string) bool {
		return name == ".PKGINFO" || strings.HasPrefix(name, "boot/") || strings.HasSuffix(name, "modules.dep")
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		".PKGINFO":                         "pkgname = linux-virt\narch = x86_64\n",
		"boot/vmlinuz-virt":                "KERNEL",
		"lib/modules/1.0-virt/modules.dep": "kernel/fs/a.ko.gz:\n",
	}
	if len(got) != len(want) {
		t.Fatalf("got %d files %v, want %d", len(got), keys(got), len(want))
	}
	for name, data := range want {
		if string(got[name]) != data {
			t.Errorf("%s = %q, want %q", name, got[name], data)
		}
	}
}

func TestExtractAPKClosedSegments(t *testing.T) {
	// Segments that do end with end-of-archive blocks read the same.
	var apk bytes.Buffer
	apk.Write(tarSegment(t, []tarFile{{name: ".PKGINFO", data: "p"}}, true))
	apk.Write(tarSegment(t, []tarFile{{name: "boot/vmlinuz-virt", data: "K"}}, true))
	got, err := ExtractAPK(&apk, func(string) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	if string(got[".PKGINFO"]) != "p" || string(got["boot/vmlinuz-virt"]) != "K" {
		t.Fatalf("got %v", keys(got))
	}
}

func TestExtractAPKRejectsGarbage(t *testing.T) {
	if _, err := ExtractAPK(strings.NewReader("not gzip"), func(string) bool { return true }); err == nil {
		t.Fatal("garbage accepted")
	}
	if _, err := ExtractAPK(strings.NewReader(""), func(string) bool { return true }); err == nil {
		t.Fatal("empty input accepted")
	}
}

func keys(m map[string][]byte) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
