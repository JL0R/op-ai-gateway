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
