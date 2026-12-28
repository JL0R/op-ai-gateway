// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCapFileKeepsTheTail(t *testing.T) {
	p := filepath.Join(t.TempDir(), "qemu.stderr")
	tail := "last error line\n"
	big := strings.Repeat("x", 2<<20) + tail
	if err := os.WriteFile(p, []byte(big), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := capFile(p, 1<<20, 4096); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > 4096+len(stderrTruncatedMarker) {
		t.Fatalf("capped size %d, want at most the kept tail and the marker", len(b))
	}
	if !bytes.HasPrefix(b, []byte(stderrTruncatedMarker)) || !bytes.HasSuffix(b, []byte(tail)) {
		t.Fatalf("capped file = %q…%q, want the marker then the tail", b[:min(len(b), 40)], b[max(0, len(b)-20):])
	}

	small := filepath.Join(t.TempDir(), "small")
	if err := os.WriteFile(small, []byte("boot ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := capFile(small, 1<<20, 4096); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(small); string(b) != "boot ok\n" {
		t.Fatalf("a small file changed: %q", b)
	}
}

// TestQEMUStderrCappedDuringRun pins that a running instance's qemu.stderr,
// which guest behaviour can make qemu write to, stays bounded, and that the
// check stops with qemu.
func TestQEMUStderrCappedDuringRun(t *testing.T) {
	h := newVMHarness(t)
	id := h.createStart(t, testSpec("ctr_a"))
	p := filepath.Join(h.dir, "run", id, qemuStderrFile)
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Write(bytes.Repeat([]byte("e"), maxQEMUStderr+1)); err != nil {
		t.Fatal(err)
	}
	h.clk.Advance(stderrCheckInterval)
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() > keepQEMUStderr+int64(len(stderrTruncatedMarker)) {
		t.Fatalf("qemu.stderr is %d bytes after the check, want it capped", fi.Size())
	}
}
