// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areasync

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestGCAutoDisabledParsing(t *testing.T) {
	cases := map[string]bool{
		"[core]\n\tbare = false\n[gc]\n\tauto = 0\n": true,
		"[GC]\nAuto=0\n": true,
		"[gc]\n\tauto = 0\n[gc]\n\tauto = 6700\n":            false,
		"[core]\n\tauto = 0\n":                               false,
		"[core]\n\tbare = false\n":                           false,
		"[gc]\n\tauto = 6700\n":                              false,
		"[gc] auto = 0\n":                                    true,
		"[remote \"o\"]\n\turl = x\n[gc]\n\t# c\n\tauto=0\n": true,
	}
	for in, want := range cases {
		if got := gcAutoDisabled([]byte(in)); got != want {
			t.Errorf("gcAutoDisabled(%q) = %v, want %v", in, got, want)
		}
	}
}

// A synced repository below repos/ whose config lacks gc.auto = 0 is reported as
// sync.repo_gc_enabled; it clears once the config is fixed, never hides the sticky
// .git-conflict report, and a config that is a link is not followed.
func TestRepoGCEnabledIsReported(t *testing.T) {
	st := newStore(t)
	c, dir := openCopy(t, st, nil)
	cfg := "/repos/app/.git/config"
	writeLocal(t, dir, cfg, "[core]\n\tbare = false\n")
	mustPush(t, c)
	if s := c.State(); s.Error != CodeRepoGCEnabled {
		t.Fatalf("state = %+v", s)
	}
	mustPull(t, c) // a clean pull keeps the report
	if s := c.State(); s.Error != CodeRepoGCEnabled {
		t.Fatalf("after pull: %+v", s)
	}
	writeLocal(t, dir, cfg, "[core]\n\tbare = false\n[gc]\n\tauto = 0\n")
	mustPush(t, c)
	if s := c.State(); s.Error != "" {
		t.Fatalf("after the fix: %+v", s)
	}
}

func TestRepoGCReportNeverHidesGitConflictDrop(t *testing.T) {
	const ref = "/repo/.git/refs/heads/main"
	st := newStore(t)
	st.put(t, ref, []byte("aaa\n"))
	c, dir := openCopy(t, st, nil)
	mustPull(t, c)
	writeLocal(t, dir, ref, "bbb\n")
	st.put(t, ref, []byte("ccc\n"))
	mustPull(t, c)
	writeLocal(t, dir, "/repos/app/.git/config", "[core]\n")
	mustPush(t, c)
	if s := c.State(); s.Error != CodeGitConflictDropped {
		t.Fatalf("state = %+v", s)
	}
}

func TestRepoGCConfigLinkIsNotFollowed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks")
	}
	st := newStore(t)
	c, dir := openCopy(t, st, nil)
	outside := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(outside, []byte("[core]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitDir := filepath.Join(dir, workDir, "repos", "app", ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(gitDir, "config")); err != nil {
		t.Fatal(err)
	}
	if c.repoGCEnabled() {
		t.Fatal("a linked config was read")
	}
}

// The agent image's half-finished clone (.opclone-*) beside a repository is never
// synced, at any depth; the final repository is.
func TestOpcloneDirIsNeverSynced(t *testing.T) {
	st := newStore(t)
	c, dir := openCopy(t, st, nil)
	writeLocal(t, dir, "/repos/.opclone-AbC123/.git/config", "[core]\n")
	writeLocal(t, dir, "/repos/.opclone-AbC123/README", "x")
	writeLocal(t, dir, "/.opclone-Zz/a", "x")
	writeLocal(t, dir, "/repos/app/README", "x")
	mustPush(t, c)
	paths := st.tree(t).Paths()
	for _, p := range paths {
		if strings.Contains(p, ".opclone-") {
			t.Fatalf("a temporary clone reached the area: %s", p)
		}
	}
	if _, ok := st.tree(t).Nodes["/repos/app/README"]; !ok {
		t.Fatalf("the repository was not pushed: %v", paths)
	}
}
