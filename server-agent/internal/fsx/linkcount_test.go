// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package fsx

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func openCount(t *testing.T, path string) uint64 {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	n, err := LinkCount(f)
	if err != nil {
		t.Fatalf("LinkCount(%s): %v", path, err)
	}
	return n
}

func TestLinkCount(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	if err := os.WriteFile(a, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if n := openCount(t, a); n != 1 {
		t.Fatalf("fresh file: got %d, want 1", n)
	}
	if err := os.Link(a, b); err != nil {
		t.Skipf("hardlinks unsupported here: %v", err)
	}
	if n := openCount(t, a); n != 2 {
		t.Fatalf("a after link: got %d, want 2", n)
	}
	if n := openCount(t, b); n != 2 {
		t.Fatalf("b after link: got %d, want 2", n)
	}
	if err := os.Remove(b); err != nil {
		t.Fatal(err)
	}
	if n := openCount(t, a); n != 1 {
		t.Fatalf("a after remove: got %d, want 1", n)
	}
}

func TestIsLinkUnsupported(t *testing.T) {
	link := func(e error) error { return &os.LinkError{Op: "link", Old: "a", New: "b", Err: e} }
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"exdev", syscall.EXDEV, true},
		{"exdev link error", link(syscall.EXDEV), true},
		{"exdev double wrapped", fmt.Errorf("ingest: %w", link(syscall.EXDEV)), true},
		{"eperm link error", link(syscall.EPERM), true},
		{"enotsup link error", link(syscall.ENOTSUP), true},
		{"eopnotsupp link error", link(syscall.EOPNOTSUPP), true},
		{"emlink is not unsupported", link(syscall.EMLINK), false},
		{"enoent", link(syscall.ENOENT), false},
		{"not exist", os.ErrNotExist, false},
		{"exist", link(os.ErrExist), false},
		{"plain", errors.New("boom"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsLinkUnsupported(tc.err); got != tc.want {
				t.Fatalf("IsLinkUnsupported(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestIsLinkLimit(t *testing.T) {
	link := func(e error) error { return &os.LinkError{Op: "link", Old: "a", New: "b", Err: e} }
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"emlink", syscall.EMLINK, true},
		{"emlink link error", link(syscall.EMLINK), true},
		{"emlink double wrapped", fmt.Errorf("ingest: %w", link(syscall.EMLINK)), true},
		{"exdev is no limit", link(syscall.EXDEV), false},
		{"enoent", link(syscall.ENOENT), false},
		{"plain", errors.New("boom"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsLinkLimit(tc.err); got != tc.want {
				t.Fatalf("IsLinkLimit(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// IsFileInUse is a Windows sharing or lock violation only; other errors,
// and every Unix error, are not.
func TestIsFileInUseIgnoresOtherErrors(t *testing.T) {
	rename := func(e error) error { return &os.LinkError{Op: "rename", Old: "a", New: "b", Err: e} }
	for _, err := range []error{nil, rename(syscall.EBUSY), rename(syscall.EACCES), rename(syscall.EPERM), errors.New("boom")} {
		if IsFileInUse(err) {
			t.Fatalf("IsFileInUse(%v) = true", err)
		}
	}
}
