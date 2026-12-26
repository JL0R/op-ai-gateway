// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areasync

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// hostFoldsCase reports whether the file system of the test's temporary
// directories folds case, checked independently of the engine's probe.
func hostFoldsCase(t *testing.T) bool {
	t.Helper()
	d := t.TempDir()
	if err := os.WriteFile(filepath.Join(d, "Case"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := os.Lstat(filepath.Join(d, "CASE"))
	return err == nil
}

// openFoldingCopy opens a copy that folds case: for real where the host's
// file system does (APFS by default), through the seam elsewhere (Linux CI).
func openFoldingCopy(t *testing.T, st *fakeStore) (*Copy, string) {
	t.Helper()
	if !hostFoldsCase(t) {
		testForceFoldsCase = true
		t.Cleanup(func() { testForceFoldsCase = false })
	} else {
		t.Log("the host folds case: the real file system runs the scenario")
	}
	c, dir := openCopy(t, st, nil)
	if !c.foldsCase {
		t.Fatal("the copy does not fold case")
	}
	return c, dir
}

// workNames lists the exact names in the working-tree directory rel (slash
// separated, "" for the root), without the engine's own names.
func workNames(t *testing.T, dir, rel string) []string {
	t.Helper()
	ents, err := os.ReadDir(filepath.Join(dir, workDir, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("ReadDir %q: %v", rel, err)
	}
	var out []string
	for _, e := range ents {
		if !isTempName(e.Name()) {
			out = append(out, e.Name())
		}
	}
	return out
}

func indexed(c *Copy, paths ...string) []bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]bool, len(paths))
	for i, p := range paths {
		_, out[i] = c.index[p]
	}
	return out
}

// The probe at Open finds what the file system does, and leaves nothing in
// the working tree.
func TestFoldsCaseProbe(t *testing.T) {
	want := hostFoldsCase(t)
	c, dir := openCopy(t, newStore(t), nil)
	if c.foldsCase != want {
		t.Fatalf("foldsCase = %v, the host folds case: %v", c.foldsCase, want)
	}
	if ents, _ := os.ReadDir(filepath.Join(dir, workDir)); len(ents) != 0 {
		t.Fatalf("the probe left %v", ents)
	}
}

// Two remote paths that differ only in case: on a case-folding host the
// first in byte order is placed, the other is skipped and never indexed, so
// no push deletes either of them or makes a conflict copy.
func TestCaseTwinSkippedOnFoldingHost(t *testing.T) {
	st := newStore(t)
	st.put(t, "/A.txt", []byte("upper"))
	st.put(t, "/a.txt", []byte("lower"))
	c, dir := openFoldingCopy(t, st)
	mustPull(t, c)

	if got := workNames(t, dir, ""); !slices.Equal(got, []string{"A.txt"}) {
		t.Fatalf("working tree = %v, want only A.txt", got)
	}
	if got, _ := readLocal(t, dir, "/A.txt"); got != "upper" {
		t.Fatalf("A.txt = %q", got)
	}
	if got := indexed(c, "/A.txt", "/a.txt"); !slices.Equal(got, []bool{true, false}) {
		t.Fatalf("indexed /A.txt, /a.txt = %v", got)
	}
	if s := c.State(); s.Skipped != 1 || s.Error != CodeEntrySkipped || s.Conflicts != 0 {
		t.Fatalf("state = %+v, want 1 skipped, no conflict", s)
	}

	appends := st.appends.Load()
	if res := mustPush(t, c); res.Pushed != 0 || res.Conflicts != 0 {
		t.Fatalf("push = %+v, want nothing", res)
	}
	if st.appends.Load() != appends {
		t.Fatal("the push appended to the area")
	}
	mustPull(t, c) // a second pass counts the twin once
	if s := c.State(); s.Skipped != 1 {
		t.Fatalf("state = %+v, want 1 skipped", s)
	}

	// An edit of the placed twin is pushed under its own name only.
	writeLocal(t, dir, "/A.txt", "edited")
	if res := mustPush(t, c); res.Pushed != 1 || res.Conflicts != 0 {
		t.Fatalf("push = %+v, want one put", res)
	}
	for p, want := range map[string]string{"/A.txt": "edited", "/a.txt": "lower"} {
		if got, ok := st.read(t, p); !ok || got != want {
			t.Fatalf("area %s = %q, %v; want %q", p, got, ok, want)
		}
	}

	// The skipped twin goes remotely: it no longer counts.
	st.del(t, "/a.txt")
	mustPull(t, c)
	if s := c.State(); s.Skipped != 0 || s.Error != "" {
		t.Fatalf("state = %+v, want nothing skipped", s)
	}
}

// Directories that differ only in case are not merged: the first one is
// placed with its entries, the other is skipped with everything below it.
func TestCaseTwinDirectories(t *testing.T) {
	st := newStore(t)
	st.put(t, "/Src/x", []byte("x"))
	st.put(t, "/src/y", []byte("y"))
	c, dir := openFoldingCopy(t, st)
	mustPull(t, c)

	if got := workNames(t, dir, ""); !slices.Equal(got, []string{"Src"}) {
		t.Fatalf("working tree = %v, want only Src", got)
	}
	if got := workNames(t, dir, "Src"); !slices.Equal(got, []string{"x"}) {
		t.Fatalf("Src holds %v, want only x", got)
	}
	got := indexed(c, "/Src", "/Src/x", "/src", "/src/y")
	if !slices.Equal(got, []bool{true, true, false, false}) {
		t.Fatalf("indexed /Src, /Src/x, /src, /src/y = %v", got)
	}
	if s := c.State(); s.Skipped != 2 || s.Conflicts != 0 {
		t.Fatalf("state = %+v, want 2 skipped, no conflict", s)
	}

	appends := st.appends.Load()
	if res := mustPush(t, c); res.Pushed != 0 || res.Conflicts != 0 {
		t.Fatalf("push = %+v, want nothing", res)
	}
	if st.appends.Load() != appends {
		t.Fatal("the push appended to the area")
	}
	for p, want := range map[string]string{"/Src/x": "x", "/src/y": "y"} {
		if got, ok := st.read(t, p); !ok || got != want {
			t.Fatalf("area %s = %q, %v; want %q", p, got, ok, want)
		}
	}
}

// When the placed twin goes remotely, the next pull places the other one.
func TestCaseTwinResolvedWhenOneGoes(t *testing.T) {
	st := newStore(t)
	st.put(t, "/A.txt", []byte("upper"))
	st.put(t, "/a.txt", []byte("lower"))
	c, dir := openFoldingCopy(t, st)
	mustPull(t, c)

	st.del(t, "/A.txt")
	mustPull(t, c)
	if got := workNames(t, dir, ""); !slices.Equal(got, []string{"a.txt"}) {
		t.Fatalf("working tree = %v, want only a.txt", got)
	}
	if got, _ := readLocal(t, dir, "/a.txt"); got != "lower" {
		t.Fatalf("a.txt = %q", got)
	}
	if got := indexed(c, "/A.txt", "/a.txt"); !slices.Equal(got, []bool{false, true}) {
		t.Fatalf("indexed /A.txt, /a.txt = %v", got)
	}
	if s := c.State(); s.Skipped != 0 || s.Conflicts != 0 || s.Error != "" {
		t.Fatalf("state = %+v, want clean", s)
	}
	appends := st.appends.Load()
	if res := mustPush(t, c); res.Pushed != 0 || res.Conflicts != 0 || st.appends.Load() != appends {
		t.Fatalf("push = %+v, want nothing", res)
	}
}

// A local file is never taken as the base of a remote path spelled
// differently, even with the same content: the remote one is skipped and
// the local one is pushed under its own name, so nothing is deleted. It
// needs a file system that really folds case.
func TestCaseTwinOfLocalFileIsNotItsBase(t *testing.T) {
	if !hostFoldsCase(t) {
		t.Skip("the host's file system is case-sensitive")
	}
	st := newStore(t)
	c, dir := openCopy(t, st, nil)
	writeLocal(t, dir, "/A.txt", "same")
	st.put(t, "/a.txt", []byte("same"))
	mustPull(t, c)

	if got := workNames(t, dir, ""); !slices.Equal(got, []string{"A.txt"}) {
		t.Fatalf("working tree = %v, want only A.txt", got)
	}
	if got := indexed(c, "/a.txt"); got[0] {
		t.Fatal("/a.txt took the local A.txt as its base")
	}
	if s := c.State(); s.Skipped != 1 || s.Conflicts != 0 {
		t.Fatalf("state = %+v, want 1 skipped", s)
	}
	if res := mustPush(t, c); res.Pushed != 1 || res.Conflicts != 0 {
		t.Fatalf("push = %+v, want one put", res)
	}
	for p, want := range map[string]string{"/A.txt": "same", "/a.txt": "same"} {
		if got, ok := st.read(t, p); !ok || got != want {
			t.Fatalf("area %s = %q, %v; want %q", p, got, ok, want)
		}
	}
}

// A pair the file system folds but strings.ToLower does not (APFS ignores
// Unicode normalization: NFC and NFD name one file) is caught by the real
// name of the placed one on disk. It needs a file system that really folds.
func TestNormalizationTwinCaughtByRealName(t *testing.T) {
	if !hostFoldsCase(t) {
		t.Skip("the host's file system is case-sensitive")
	}
	st := newStore(t)
	nfc, nfd := "/caf\u00e9", "/cafe\u0301"
	st.put(t, nfc, []byte("nfc"))
	c, dir := openCopy(t, st, nil)
	mustPull(t, c)
	st.put(t, nfd, []byte("nfd"))
	mustPull(t, c)

	if got := workNames(t, dir, ""); !slices.Equal(got, []string{nfc[1:]}) {
		t.Fatalf("working tree = %q, want only the NFC name", got)
	}
	if s := c.State(); s.Skipped != 1 || s.Conflicts != 0 {
		t.Fatalf("state = %+v, want 1 skipped", s)
	}
	appends := st.appends.Load()
	if res := mustPush(t, c); res.Pushed != 0 || st.appends.Load() != appends {
		t.Fatalf("push = %+v, want nothing", res)
	}
	for p, want := range map[string]string{nfc: "nfc", nfd: "nfd"} {
		if got, ok := st.read(t, p); !ok || got != want {
			t.Fatalf("area %q = %q, %v; want %q", p, got, ok, want)
		}
	}
}
