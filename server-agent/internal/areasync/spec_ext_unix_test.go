// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build unix

package areasync

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// With an Owner, every entry a pull creates is chowned to it. Chowning to
// another uid needs root, so the test runs only there (the Linux leg).
func TestOwnerIsGivenToPulledEntries(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to chown to another uid")
	}
	st := newStore(t)
	st.put(t, "/dir/file.txt", []byte("x"))
	st.putSymlink(t, "/dir/link", "file.txt")
	c, dir := openCopy(t, st, func(s *Spec) { s.Owner = &Owner{UID: 4321, GID: 4322} })
	mustPull(t, c)
	for _, p := range []string{"dir", "dir/file.txt", "dir/link"} {
		fi, err := os.Lstat(filepath.Join(dir, workDir, p))
		if err != nil {
			t.Fatal(err)
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok || st.Uid != 4321 || st.Gid != 4322 {
			t.Errorf("%s owned by %v, want 4321:4322", p, fi.Sys())
		}
	}
}
