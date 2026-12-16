// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package fsx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

type classedErr struct{ inner error }

func (e *classedErr) Error() string         { return "classed: " + e.inner.Error() }
func (e *classedErr) Unwrap() error         { return e.inner }
func (e *classedErr) PathFreeClass() string { return "3 files failed" }

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "dial tcp /var/run/x.sock: i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return false }

// PathFree never returns a path segment: not from a PathError, a LinkError,
// a wrapper's added text or an unknown error. (The cases avoid EIO: its
// errno text, "input/output error", has a slash that is no path.)
func TestPathFreeNamesNoPath(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "chat", "qwen", "model.gguf")
	_, openErr := os.Open(real) // a real *fs.PathError
	var openErrno syscall.Errno
	if !errors.As(openErr, &openErrno) {
		t.Fatalf("opening a missing file: %v carries no errno", openErr)
	}
	errKnown := errors.New("pkg: simulated crash")
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"real PathError", openErr, openErrno.Error()},
		{"PathError", &fs.PathError{Op: "open", Path: "/srv/models/chat/qwen/a.gguf", Err: syscall.EACCES}, syscall.EACCES.Error()},
		{"LinkError", &os.LinkError{Op: "link", Old: ".blobs/sha256/aa/aabb", New: "chat/qwen/a.gguf", Err: syscall.EXDEV}, syscall.EXDEV.Error()},
		{"SyscallError", os.NewSyscallError("fsync", syscall.ENOSPC), syscall.ENOSPC.Error()},
		{"wrapped PathError", fmt.Errorf("install %s: %w", ".staging/job-1/files/0", &fs.PathError{Op: "rename", Path: "/srv/x/.staging/job-1", Err: syscall.EBUSY}), syscall.EBUSY.Error()},
		{"known sentinel wrapped with a path", fmt.Errorf("%w at /srv/x/chat/qwen", errKnown), errKnown.Error()},
		{"stdlib sentinel wrapped with a path", fmt.Errorf("read /srv/x/a.gguf: %w", context.Canceled), context.Canceled.Error()},
		{"fs sentinel without errno", fmt.Errorf("stat /srv/x: %w", fs.ErrNotExist), fs.ErrNotExist.Error()},
		{"classed error wrapping a PathError", &classedErr{&fs.PathError{Op: "open", Path: "/srv/x/a", Err: syscall.EIO}}, "3 files failed"},
		{"timeout", fmt.Errorf("get: %w", timeoutErr{}), "timeout"},
		{"json syntax", fmt.Errorf("manifest /srv/x/.catalog/p.json: %w", json.Unmarshal([]byte("{"), &struct{}{})), "invalid JSON"},
		{"unknown error", errors.New("open /srv/models/chat/qwen/a.gguf: bad thing"), Unclassified},
		{"unknown wrapped error", fmt.Errorf("chat/qwen: %w", errors.New("C:\\models\\qwen")), Unclassified},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := PathFree(c.err, errKnown)
			if got != c.want {
				t.Fatalf("PathFree(%v) = %q, want %q", c.err, got, c.want)
			}
			for _, bad := range []string{"/", "\\", "chat", "qwen", "gguf", ".staging", ".blobs", "srv", filepath.Base(dir)} {
				if strings.Contains(got, bad) {
					t.Fatalf("PathFree(%v) = %q carries %q", c.err, got, bad)
				}
			}
		})
	}
}

func TestPathFreeNil(t *testing.T) {
	if got := PathFree(nil); got != "" {
		t.Fatalf("PathFree(nil) = %q, want empty", got)
	}
}

// A known sentinel is matched before the standard-library ones, in the
// order given.
func TestPathFreeKnownOrder(t *testing.T) {
	base := errors.New("store: upstream failed")
	specific := fmt.Errorf("%w: metadata too large", base)
	err := fmt.Errorf("fetch /srv/x: %w", specific)
	if got := PathFree(err, specific, base); got != specific.Error() {
		t.Fatalf("PathFree = %q, want %q", got, specific.Error())
	}
	if got := PathFree(fmt.Errorf("x: %w", context.DeadlineExceeded)); got != context.DeadlineExceeded.Error() {
		t.Fatalf("deadline: %q", got)
	}
}
