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
