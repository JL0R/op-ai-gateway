// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build unix

package imagepack

import (
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// The layout is written by one user and read by another (the packer runs as root, the
// gateway as nonroot), so every file is 0644 and every directory 0755, the layer included.
func TestPackLayoutIsWorldReadable(t *testing.T) {
	_, out := packDir(t, testDescriptor(), Input{Platform: "linux/amd64", RootfsDir: makeRootfs(t)})
	files := 0
	err := filepath.WalkDir(out, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		want := fs.FileMode(0o644)
		if d.IsDir() {
			want = 0o755
		} else {
			files++
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s: mode %v, want %v", strings.TrimPrefix(p, out), got, want)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files < 5 { // oci-layout, index.json, index, config, manifest, layer
		t.Errorf("only %d files in the layout", files)
	}
}
