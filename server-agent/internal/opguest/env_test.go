// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package opguest

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWriteHostsIfMissing(t *testing.T) {
	root := t.TempDir()
	if err := writeHostsIfMissing(root, "op-workload"); err != nil {
		t.Fatal(err)
	}
	got := readFile(t, filepath.Join(root, "etc/hosts"))
	want := "127.0.0.1\tlocalhost op-workload\n::1\tlocalhost ip6-localhost ip6-loopback\n"
	if got != want {
		t.Fatalf("hosts = %q, want %q", got, want)
	}

	// The image's own file is kept.
	own := t.TempDir()
	writeFile(t, own, "etc/hosts", "10.1.1.1 db\n")
	if err := writeHostsIfMissing(own, "op-workload"); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(own, "etc/hosts")); got != "10.1.1.1 db\n" {
		t.Fatalf("image hosts replaced: %q", got)
	}

	// A symlinked /etc/hosts is resolved inside root.
	linked, outside := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(linked, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "hosts"), filepath.Join(linked, "etc/hosts")); err != nil {
		t.Fatal(err)
	}
	if err := writeHostsIfMissing(linked, "op-workload"); err != nil {
		t.Fatal(err)
	}
	assertAbsent(t, filepath.Join(outside, "hosts"))
	assertPresent(t, filepath.Join(linked, outside, "hosts"))
}
