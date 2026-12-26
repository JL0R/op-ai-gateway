// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build !windows

package wlrt

import (
	"os"
	"path/filepath"
	"testing"
)

// The grace delete removes a read-only tree: the directories of a read-only
// copy are mode 0555 and are made writable (by descriptor) before they go.
func TestRemoveInstanceDirRemovesReadOnlyTree(t *testing.T) {
	root := t.TempDir()
	deep := filepath.Join(root, "ins_1", "area", "work", "a", "b")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deep, "f.txt"), []byte("x"), 0o444); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{deep, filepath.Dir(deep), filepath.Join(root, "ins_1", "area", "work", "a"), filepath.Join(root, "ins_1", "area", "work")} {
		if err := os.Chmod(d, 0o555); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error { _ = os.Chmod(p, 0o755); return nil })
	})

	kept, err := removeInstanceDir(root, "ins_1", nil)
	if err != nil || kept {
		t.Fatalf("removeInstanceDir = %v, %v; want removed", kept, err)
	}
	if _, err := os.Lstat(filepath.Join(root, "ins_1")); !os.IsNotExist(err) {
		t.Fatalf("the instance directory is still there: %v", err)
	}
}

// Directories a non-root agent cannot even open (0300, 0000) are made
// writable too: the descriptor-based chmod cannot open them, the os.Root
// chmod fallback can. Needs a non-root user (root opens anything), so it is
// skipped as root, as in the Linux container leg.
func TestRemoveInstanceDirRemovesUnreadableDirs(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens every directory")
	}
	root := t.TempDir()
	x := filepath.Join(root, "ins_2", "x")
	y := filepath.Join(x, "y")
	if err := os.MkdirAll(y, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(y, "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		dir  string
		mode os.FileMode
	}{{y, 0o000}, {x, 0o300}} {
		if err := os.Chmod(c.dir, c.mode); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = os.Chmod(x, 0o755)
		_ = os.Chmod(y, 0o755)
	})
	kept, err := removeInstanceDir(root, "ins_2", nil)
	if err != nil || kept {
		t.Fatalf("removeInstanceDir = %v, %v; want removed", kept, err)
	}
	if _, err := os.Lstat(filepath.Join(root, "ins_2")); !os.IsNotExist(err) {
		t.Fatalf("the instance directory is still there: %v", err)
	}
}
