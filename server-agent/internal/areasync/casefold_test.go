// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areasync

import (
	"context"
	"op-ai-server-agent/internal/areaclient"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"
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

// reopenCopy closes c without a push and opens the working copy in dir again,
// as the next start of the same instance does.
func reopenCopy(t *testing.T, c *Copy, st *fakeStore, dir string) *Copy {
	t.Helper()
	if err := c.Abort(); err != nil {
		t.Fatal(err)
	}
	s := Spec{
		AreaID: testArea, Root: "/me", Keys: testKeys(t), Targets: []areaclient.Target{st.target(testRW)},
		Mode: ModeInterval, Writer: testWriter,
	}
	c2, err := Open(dir, s, func() time.Time { return testNow })
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		_ = c2.Close(context.Background())
		_ = c2.Abort()
	})
	return c2
}

// An index an older agent (0.41.0) wrote on a folding host can hold both
// spellings of a case twin: both were placed, onto one file. The spelling on
// disk keeps its place; the other leaves the index without a delete push and
// is skipped as a twin from then on, so the area keeps both.
func TestIndexedCaseTwinsFromAnOlderAgent(t *testing.T) {
	st := newStore(t)
	st.put(t, "/a.txt", []byte("lower"))
	c, dir := openFoldingCopy(t, st)
	mustPull(t, c)
	st.put(t, "/A.txt", []byte("upper"))
	mustPull(t, c) // skipped as a twin; the tree now holds its node
	c.mu.Lock()
	n := c.tree.Nodes["/A.txt"]
	e := c.index["/a.txt"]
	e.FileID, e.VersionID = n.FileID, n.VersionID
	c.index["/A.txt"] = e // what 0.41.0 recorded: both spellings, one file
	err := c.saveIndexLocked()
	c.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}

	c = reopenCopy(t, c, st, dir)
	if got := indexed(c, "/A.txt", "/a.txt"); !slices.Equal(got, []bool{false, true}) {
		t.Fatalf("indexed /A.txt, /a.txt = %v, want only the spelling on disk", got)
	}
	appends := st.appends.Load()
	if res := mustPush(t, c); res.Pushed != 0 || res.Conflicts != 0 || st.appends.Load() != appends {
		t.Fatalf("push = %+v, want nothing (no delete of the other spelling)", res)
	}
	mustPull(t, c)
	if s := c.State(); s.Skipped != 1 || s.Error != CodeEntrySkipped || s.Conflicts != 0 {
		t.Fatalf("state = %+v, want the other spelling skipped", s)
	}
	if got := workNames(t, dir, ""); !slices.Equal(got, []string{"a.txt"}) {
		t.Fatalf("working tree = %v, want only a.txt", got)
	}
	for p, want := range map[string]string{"/A.txt": "upper", "/a.txt": "lower"} {
		if got, ok := st.read(t, p); !ok || got != want {
			t.Fatalf("area %s = %q, %v; want %q", p, got, ok, want)
		}
	}
}

// failProbes makes the next n case probes fail and counts every probe.
func failProbes(t *testing.T, n int) *atomic.Int32 {
	t.Helper()
	var calls atomic.Int32
	testProbeFail = func() bool { return calls.Add(1) <= int32(n) }
	t.Cleanup(func() { testProbeFail = nil })
	return &calls
}

// A case probe that fails is tried once more; the second answer counts.
func TestFoldsCaseProbeRetriesOnce(t *testing.T) {
	want := hostFoldsCase(t)
	calls := failProbes(t, 1)
	c, _ := openCopy(t, newStore(t), nil)
	if c.foldsCase != want || calls.Load() != 2 {
		t.Fatalf("foldsCase = %v after %d probes, want %v after 2", c.foldsCase, calls.Load(), want)
	}
}

// A case probe that fails twice takes the tree as case-folding (the safe
// side: twins are skipped, nothing is overwritten) for this Open only: the
// next Open probes again.
func TestFoldsCaseProbeFailureLastsOneOpen(t *testing.T) {
	want := hostFoldsCase(t)
	calls := failProbes(t, 2)
	st := newStore(t)
	c, dir := openCopy(t, st, nil)
	if !c.foldsCase || calls.Load() != 2 {
		t.Fatalf("foldsCase = %v after %d probes, want true after 2", c.foldsCase, calls.Load())
	}
	c = reopenCopy(t, c, st, dir)
	if c.foldsCase != want || calls.Load() != 3 {
		t.Fatalf("reopened: foldsCase = %v after %d probes, want %v after 3", c.foldsCase, calls.Load(), want)
	}
}

// The probe removes its file, after a failed first try as well.
func TestFoldsCaseProbeRemovesItsFile(t *testing.T) {
	dir := t.TempDir()
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if got, want := probeFoldsCase(r), hostFoldsCase(t); got != want {
		t.Fatalf("probe = %v, want %v", got, want)
	}
	failProbes(t, 1)
	probeFoldsCase(r)
	if ents, err := os.ReadDir(dir); err != nil || len(ents) != 0 {
		t.Fatalf("the probe left %v (%v)", ents, err)
	}
}

// A remote rename between spellings (/a.txt deleted, /A.txt put in one pass)
// is applied: the delete goes first, so the new spelling is no twin.
func TestCaseRenameBetweenSpellingsRemotely(t *testing.T) {
	st := newStore(t)
	st.put(t, "/a.txt", []byte("lower"))
	c, dir := openFoldingCopy(t, st)
	mustPull(t, c)
	st.del(t, "/a.txt")
	st.put(t, "/A.txt", []byte("renamed"))
	mustPull(t, c)
	if got := workNames(t, dir, ""); !slices.Equal(got, []string{"A.txt"}) {
		t.Fatalf("working tree = %v, want only A.txt", got)
	}
	if got, _ := readLocal(t, dir, "/A.txt"); got != "renamed" {
		t.Fatalf("A.txt = %q", got)
	}
	if got := indexed(c, "/A.txt", "/a.txt"); !slices.Equal(got, []bool{true, false}) {
		t.Fatalf("indexed /A.txt, /a.txt = %v", got)
	}
	if s := c.State(); s.Skipped != 0 || s.Conflicts != 0 || s.Error != "" {
		t.Fatalf("state = %+v, want clean", s)
	}
	appends := st.appends.Load()
	if res := mustPush(t, c); res.Pushed != 0 || st.appends.Load() != appends {
		t.Fatalf("push = %+v, want nothing", res)
	}
}

// When the placed directory twin goes remotely, the other one is placed
// with its entries. On a host that really folds, the old directory is
// removed only at the end of the pass that deletes it, so the other one is
// placed by the pull after it.
func TestCaseTwinDirectoryResolvedWhenOneGoes(t *testing.T) {
	st := newStore(t)
	st.put(t, "/Src/x", []byte("x"))
	st.put(t, "/src/y", []byte("y"))
	c, dir := openFoldingCopy(t, st)
	mustPull(t, c)
	st.del(t, "/Src")
	mustPull(t, c)
	mustPull(t, c)
	if got := workNames(t, dir, ""); !slices.Equal(got, []string{"src"}) {
		t.Fatalf("working tree = %v, want only src", got)
	}
	if got := workNames(t, dir, "src"); !slices.Equal(got, []string{"y"}) {
		t.Fatalf("src holds %v, want only y", got)
	}
	got := indexed(c, "/Src", "/Src/x", "/src", "/src/y")
	if !slices.Equal(got, []bool{false, false, true, true}) {
		t.Fatalf("indexed /Src, /Src/x, /src, /src/y = %v", got)
	}
	if s := c.State(); s.Skipped != 0 || s.Conflicts != 0 || s.Error != "" {
		t.Fatalf("state = %+v, want clean", s)
	}
	appends := st.appends.Load()
	if res := mustPush(t, c); res.Pushed != 0 || st.appends.Load() != appends {
		t.Fatalf("push = %+v, want nothing", res)
	}
}

// A local case-only rename is pushed as a delete of the old spelling plus a
// put of the new one.
func TestLocalCaseOnlyRename(t *testing.T) {
	st := newStore(t)
	st.put(t, "/a.txt", []byte("content"))
	c, dir := openFoldingCopy(t, st)
	mustPull(t, c)
	work := filepath.Join(dir, workDir)
	if err := os.Rename(filepath.Join(work, "a.txt"), filepath.Join(work, "A.txt")); err != nil {
		t.Fatal(err)
	}
	if res := mustPush(t, c); res.Pushed != 2 || res.Conflicts != 0 {
		t.Fatalf("push = %+v, want a delete and a put", res)
	}
	if _, ok := st.read(t, "/a.txt"); ok {
		t.Fatal("the old spelling is still in the area")
	}
	if got, ok := st.read(t, "/A.txt"); !ok || got != "content" {
		t.Fatalf("area /A.txt = %q, %v; want the content", got, ok)
	}
	if got := indexed(c, "/A.txt", "/a.txt"); !slices.Equal(got, []bool{true, false}) {
		t.Fatalf("indexed /A.txt, /a.txt = %v", got)
	}
}

// On a case-sensitive host taken as folding (forced here; a probe that failed
// twice does the same), an index that holds both spellings with both on disk
// as spelled is left alone: the host does not fold, so nothing is dropped,
// and a local edit of either spelling is pushed.
func TestIndexedSpellingsBothOnDiskAreKept(t *testing.T) {
	if hostFoldsCase(t) {
		t.Skip("the host's file system folds case: it cannot hold both spellings")
	}
	st := newStore(t)
	st.put(t, "/A.txt", []byte("upper"))
	st.put(t, "/a.txt", []byte("lower"))
	c, dir := openCopy(t, st, nil)
	mustPull(t, c)
	if got := indexed(c, "/A.txt", "/a.txt"); !slices.Equal(got, []bool{true, true}) {
		t.Fatalf("indexed /A.txt, /a.txt = %v before the reopen", got)
	}
	testForceFoldsCase = true
	t.Cleanup(func() { testForceFoldsCase = false })
	c = reopenCopy(t, c, st, dir)
	if !c.foldsCase {
		t.Fatal("the reopened copy does not fold case")
	}
	if got := indexed(c, "/A.txt", "/a.txt"); !slices.Equal(got, []bool{true, true}) {
		t.Fatalf("indexed /A.txt, /a.txt = %v, want both kept", got)
	}
	writeLocal(t, dir, "/a.txt", "lower edited")
	writeLocal(t, dir, "/A.txt", "upper edited")
	if res := mustPush(t, c); res.Pushed != 2 || res.Conflicts != 0 {
		t.Fatalf("push = %+v, want both edits", res)
	}
	mustPull(t, c)
	if s := c.State(); s.Skipped != 0 || s.PendingLocal != 0 {
		t.Fatalf("state = %+v, want nothing skipped or pending", s)
	}
	for p, want := range map[string]string{"/A.txt": "upper edited", "/a.txt": "lower edited"} {
		if got, ok := st.read(t, p); !ok || got != want {
			t.Fatalf("area %s = %q, %v; want %q", p, got, ok, want)
		}
	}
}
