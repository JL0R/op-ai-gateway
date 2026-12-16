// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package pkgfmt

import (
	"archive/tar"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

func repackFixture() []fixtureEntry {
	return []fixtureEntry{
		{name: "bin/", typ: tar.TypeDir, mode: 0o755},
		{name: "bin/llama-server", typ: tar.TypeReg, mode: 0o755, body: "server"},
		{name: "lib/", typ: tar.TypeDir, mode: 0o755},
		reg("lib/cudart.so", "cuda runtime"),
		reg("lib/cublas.so", "cublas"),
	}
}

func repackTo(t *testing.T, src, format string, drop map[string]bool) (Listing, string) {
	t.Helper()
	in, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	dst := filepath.Join(t.TempDir(), "out"+ArchiveExt(format))
	out, err := os.Create(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	l, err := Repack(in, out, format, drop)
	if err != nil {
		t.Fatal(err)
	}
	return l, dst
}

func entryPaths(l Listing) []string {
	var out []string
	for _, e := range l.Entries {
		out = append(out, e.Path)
	}
	sort.Strings(out)
	return out
}

func TestRepackDropsEntriesAndKeepsTheRest(t *testing.T) {
	for _, format := range []string{FormatZip, FormatTarGz} {
		t.Run(format, func(t *testing.T) {
			src := buildZip(t, repackFixture())
			if format == FormatTarGz {
				src = buildTarGz(t, repackFixture())
			}
			orig, err := Inspect(src, format, DefaultLimits)
			if err != nil {
				t.Fatal(err)
			}
			l, dst := repackTo(t, src, format, map[string]bool{"lib/cudart.so": true, "lib/cublas.so": true})
			want := []string{"bin", "bin/llama-server", "lib"}
			if got := entryPaths(l); len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
				t.Fatalf("entries = %v, want %v", got, want)
			}
			// The returned listing is the written archive's (it verifies).
			again, err := Inspect(dst, format, DefaultLimits)
			if err != nil {
				t.Fatal(err)
			}
			if len(again.Entries) != len(l.Entries) {
				t.Fatalf("listing %v does not describe the written archive %v", l.Entries, again.Entries)
			}
			byPath := map[string]Entry{}
			for _, e := range orig.Entries {
				byPath[e.Path] = e
			}
			for _, e := range l.Entries {
				o := byPath[e.Path]
				if e.SHA256 != o.SHA256 || e.Size != o.Size || e.Executable != o.Executable || e.Dir != o.Dir {
					t.Fatalf("entry %s changed: %+v, was %+v", e.Path, e, o)
				}
			}
			if l.UnpackedBytes != int64(len("server")) {
				t.Fatalf("unpacked = %d", l.UnpackedBytes)
			}
		})
	}
}

func TestRepackKeepsOnlyWhatIsNotDropped(t *testing.T) {
	src := buildTarGz(t, repackFixture())
	// The inverse selection builds a shared archive: one file and its directory.
	l, _ := repackTo(t, src, FormatTarGz, map[string]bool{"bin": true, "bin/llama-server": true, "lib/cublas.so": true})
	if got := entryPaths(l); len(got) != 2 || got[0] != "lib" || got[1] != "lib/cudart.so" {
		t.Fatalf("entries = %v", got)
	}
}

func TestRepackRefusesAHostileSource(t *testing.T) {
	src := buildZip(t, []fixtureEntry{reg("../evil", "x")})
	in, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.Create(filepath.Join(t.TempDir(), "out.zip"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	_, err = Repack(in, out, FormatZip, nil)
	wantCode(t, err, CodeUnsafePath)
}

func TestRepackWithDescriptorAddsTheRootDescriptor(t *testing.T) {
	desc, err := SharedDescriptor(PlatformLinuxX8664, []string{"lib/cudart.so", "lib/cublas.so"})
	if err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{FormatZip, FormatTarGz} {
		t.Run(format, func(t *testing.T) {
			src := buildZip(t, repackFixture())
			if format == FormatTarGz {
				src = buildTarGz(t, repackFixture())
			}
			in, err := os.Open(src)
			if err != nil {
				t.Fatal(err)
			}
			defer in.Close()
			out, err := os.Create(filepath.Join(t.TempDir(), "out"+ArchiveExt(format)))
			if err != nil {
				t.Fatal(err)
			}
			defer out.Close()
			l, err := RepackWithDescriptor(in, out, format, map[string]bool{"bin/llama-server": true, "bin": true}, desc)
			if err != nil {
				t.Fatal(err)
			}
			if l.Descriptor == nil || l.Descriptor.Platform != PlatformLinuxX8664 || len(l.Descriptor.LibraryDirs) != 1 || l.Descriptor.LibraryDirs[0] != "lib" {
				t.Fatalf("descriptor = %+v", l.Descriptor)
			}
			got := entryPaths(l)
			want := []string{"lib", "lib/cublas.so", "lib/cudart.so", DescriptorName}
			if len(got) != len(want) {
				t.Fatalf("entries = %v, want %v", got, want)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("entries = %v, want %v", got, want)
				}
			}
		})
	}
}

func TestRepackWithDescriptorRefusesADescriptorTheArchiveBreaks(t *testing.T) {
	// library_dirs naming a directory the archive no longer has.
	desc := []byte(`{"platform":"linux-x86_64","library_dirs":["gone"]}`)
	src := buildZip(t, repackFixture())
	in, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.Create(filepath.Join(t.TempDir(), "out.zip"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if _, err := RepackWithDescriptor(in, out, FormatZip, nil, desc); err == nil {
		t.Fatal("a descriptor naming a missing library dir was written")
	}
}

func TestSharedDescriptorListsTheExtractedDirectories(t *testing.T) {
	raw, err := SharedDescriptor(PlatformWindowsX8664, []string{"cudart64_12.dll", "build/bin/cublas64_12.dll", "build/bin/cublasLt64_12.dll", "lib/x64/nvrtc.dll"})
	if err != nil {
		t.Fatal(err)
	}
	d, err := ParseDescriptor(raw)
	if err != nil {
		t.Fatal(err)
	}
	// The root is the shared package's own directory and always on the
	// path, so it is not listed; the rest sorted and distinct.
	if d.Platform != PlatformWindowsX8664 || len(d.LibraryDirs) != 2 || d.LibraryDirs[0] != "build/bin" || d.LibraryDirs[1] != "lib/x64" {
		t.Fatalf("descriptor = %+v", d)
	}
	var many []string
	for i := 0; i < maxLibraryDirs+1; i++ {
		many = append(many, filepath.ToSlash(filepath.Join("d"+string(rune('a'+i)), "x.so")))
	}
	if _, err := SharedDescriptor(PlatformLinuxX8664, many); err == nil {
		t.Fatalf("%d library dirs accepted, the cap is %d", len(many), maxLibraryDirs)
	}
	if _, err := SharedDescriptor("", []string{"x.so"}); err == nil {
		t.Fatal("a descriptor without a platform was built")
	}
}
