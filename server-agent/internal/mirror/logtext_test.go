// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirror

import (
	"errors"
	"fmt"
	"op-ai-server-agent/internal/mirror/store"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// PathFree names a store failure by its errno or the mirror's sentinel,
// the most specific one first, and never by the store path a wrapper or a
// *fs.PathError carries.
func TestPathFreeMirror(t *testing.T) {
	dir := t.TempDir()
	_, openErr := os.Open(filepath.Join(dir, "pypi", "blobs", "ab", "abcd"))
	var errno syscall.Errno
	if !errors.As(openErr, &errno) {
		t.Fatalf("%v carries no errno", openErr)
	}
	errLocal := errors.New("adapter: page unusable")
	cases := []struct {
		err  error
		want string
	}{
		{fmt.Errorf("read %s: %w", "pypi/blobs/ab/abcd", openErr), errno.Error()},
		{fmt.Errorf("fill %s: %w", dir, ErrMetaTooLarge), ErrMetaTooLarge.Error()},
		{fmt.Errorf("fill %s: %w", dir, ErrUnverifiedMismatch), ErrUnverifiedMismatch.Error()},
		{fmt.Errorf("commit %s: %w", dir, store.ErrSpaceExhausted), store.ErrSpaceExhausted.Error()},
		{fmt.Errorf("%w: at %s", errLocal, dir), errLocal.Error()},
		{errors.New("open " + dir + ": odd"), "unclassified error"},
	}
	for _, c := range cases {
		got := PathFree(c.err, errLocal)
		if got != c.want || strings.Contains(got, filepath.Base(dir)) || strings.Contains(got, "pypi/blobs") {
			t.Errorf("PathFree(%v) = %q, want %q", c.err, got, c.want)
		}
	}
}
