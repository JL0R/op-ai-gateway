// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build unix

package install

import (
	"path/filepath"
	"testing"
)

// TestDedupSkipsScriptPackages: a package whose descriptor names an install
// script is never linked: its final tree is the script's, sealed and
// snapshotted.
func TestDedupSkipsScriptPackages(t *testing.T) {
	requireNonRoot(t)
	src, srv := newFakeSource(t)
	e := newLedgerEnv(t)
	led := e.open(t)
	opts := scriptOpts(t, led)
	opts.BinariesDir, opts.ModelsDir, opts.DedupHardlinks = e.bins, e.models, true
	in, _ := newLifecycle(t, opts)
	final := filepath.Join(e.bins, "llama.cpp", "b6100")
	unsealOnCleanup(t, final)
	installAll(t, in, scriptedCopy(t, src, srv, "job-s", opts.Platform, createsVenv))
	rec, ok := led.Committed("job-s")
	if !ok || rec.SnapshotDigest == "" {
		t.Fatalf("scripted record = %+v (%v)", rec, ok)
	}
	for _, f := range rec.Files {
		if f.Linked {
			t.Fatalf("%s of a scripted package is recorded Linked", f.RelPath)
		}
	}
	if n := linkCount(t, filepath.Join(final, "requirements.txt")); n != 1 {
		t.Fatalf("a scripted package's file has %d links", n)
	}
	if exists(filepath.Join(e.bins, blobsDir, "sha256")) {
		t.Fatal("a scripted install created store entries")
	}
}
