// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// verifyDoc is a document whose target section carries only verifies.
func verifyDoc(verifies ...transfer.InstalledVerify) transfer.Document {
	return transfer.Document{ETag: "v", Target: &transfer.TargetSection{Verifies: verifies}}
}

// verifyReport applies one installed-package verify and waits for its
// outcome (done or failed).
func verifyReport(t *testing.T, in *Installer, id, installJob string) transfer.JobReport {
	t.Helper()
	in.Apply(verifyDoc(transfer.InstalledVerify{JobID: id, InstallJobID: installJob}))
	var r transfer.JobReport
	waitFor(t, id+" outcome", func() bool {
		var ok bool
		r, ok = jobReport(in, id)
		return ok && (r.Phase == transfer.PhaseDone || r.Phase == transfer.PhaseFailed)
	})
	return r
}

// installVerifyModel installs the model "job-m" (a top-level file and one in
// a sub-directory) through the real installer and ledger and returns the
// installer and the package directory.
func installVerifyModel(t *testing.T, dedup bool) (*Installer, *Ledger, string) {
	t.Helper()
	src, srv := newFakeSource(t)
	e := newLedgerEnv(t)
	led := e.open(t)
	in := dedupInstaller(t, e, led, dedup)
	a, b := []byte(strings.Repeat("a", 3000)), []byte(strings.Repeat("b", 5000))
	src.set("job-m", a, b)
	installAll(t, in, modelCopy(t, srv, "job-m", "qwen3", tfile{"a.gguf", a}, tfile{"sub/b.gguf", b}))
	return in, led, filepath.Join(e.models, "chat", "qwen3")
}

// flipByte changes one byte of p in place, keeping its size, mode and
// modification time (a write that bypassed the read-only bit).
func flipByte(t *testing.T, p string) {
	t.Helper()
	fi, err := os.Stat(p)
	must(t, err)
	must(t, os.Chmod(p, 0o644))
	data, err := os.ReadFile(p)
	must(t, err)
	data[len(data)/2] ^= 0xff
	must(t, os.WriteFile(p, data, 0o644))
	must(t, os.Chmod(p, fi.Mode().Perm()))
	must(t, os.Chtimes(p, fi.ModTime(), fi.ModTime()))
}

// requireMismatch requires r to be a failed verify naming exactly rel, with
// no absolute path anywhere in the report.
func requireMismatch(t *testing.T, r transfer.JobReport, rel string, abs ...string) {
	t.Helper()
	if r.Phase != transfer.PhaseFailed || r.ErrorCode != CodeVerifyMismatch || r.ErrorMessage != rel {
		t.Fatalf("verify = %+v, want failed %s naming %q", r, CodeVerifyMismatch, rel)
	}
	for _, a := range abs {
		if strings.Contains(r.ErrorMessage, a) {
			t.Fatalf("the report carries an absolute path: %+v", r)
		}
	}
}

// TestVerifyReportsDone: an untouched model package verifies done, with or
// without hard links, and a second verify of the same package does too.
func TestVerifyReportsDone(t *testing.T) {
	for _, dedup := range []bool{false, true} {
		in, _, _ := installVerifyModel(t, dedup)
		if r := verifyReport(t, in, "ver-1", "job-m"); r.Phase != transfer.PhaseDone || r.ErrorCode != "" {
			t.Fatalf("dedup=%v: verify = %+v", dedup, r)
		}
		if r := verifyReport(t, in, "ver-2", "job-m"); r.Phase != transfer.PhaseDone {
			t.Fatalf("dedup=%v: second verify = %+v", dedup, r)
		}
	}
}

// TestVerifyModelDetectsChangedByte: one byte changed in a model file, size
// and mtime kept (so no cache could tell), fails the verify with
// install.verify_mismatch naming the file relative to the package root; a
// linked model file the same way.
func TestVerifyModelDetectsChangedByte(t *testing.T) {
	for _, dedup := range []bool{false, true} {
		in, _, pkg := installVerifyModel(t, dedup)
		flipByte(t, filepath.Join(pkg, "sub", "b.gguf"))
		requireMismatch(t, verifyReport(t, in, "ver-1", "job-m"), "sub/b.gguf", pkg, string(filepath.Separator)+"chat")
	}
}

// TestVerifyMissingFileIsMismatch: a recorded file that is gone is a
// mismatch named like a changed one.
func TestVerifyMissingFileIsMismatch(t *testing.T) {
	in, _, pkg := installVerifyModel(t, false)
	must(t, os.Remove(filepath.Join(pkg, "a.gguf")))
	requireMismatch(t, verifyReport(t, in, "ver-1", "job-m"), "a.gguf", pkg)
}

// TestVerifyMismatchRefreshesStartCheck: a mismatch found on demand also
// fails the next start check of the binary, even where only a cache could
// have hidden it: the verify stores the hash it observed.
func TestVerifyMismatchRefreshesStartCheck(t *testing.T) {
	src, srv := newFakeSource(t)
	e := newLedgerEnv(t)
	led := e.open(t)
	in := dedupInstaller(t, e, led, true)
	installAll(t, in, versionedCopy(t, src, srv, "job-a", "b1", dedupArchive(t, []byte("server-a"))))
	pkg := filepath.Join(e.bins, "llama.cpp", "b1")
	exe := filepath.Join(pkg, "llama-server.exe")
	mustVerify(t, led, exe)
	if r := verifyReport(t, in, "ver-1", "job-a"); r.Phase != transfer.PhaseDone {
		t.Fatalf("verify = %+v", r)
	}
	dll := filepath.Join(pkg, "ggml-cuda.dll")
	flipByte(t, dll)
	// A cache that still holds the recorded hash for the file as it is now
	// (what Windows, comparing size and mtime only, would keep): the start
	// check trusts it, the verify does not.
	fi, err := os.Lstat(dll)
	must(t, err)
	led.storeCached(led.key(dll), fi, recordedFile(t, led, "job-a", "ggml-cuda.dll").SHA256)
	mustVerify(t, led, exe)
	requireMismatch(t, verifyReport(t, in, "ver-2", "job-a"), "ggml-cuda.dll", pkg)
	if ok, err := led.VerifyInstalledBinary(exe); !ok || err == nil {
		t.Fatalf("start check after a mismatch = %v, %v", ok, err)
	}
}

// TestVerifyNotInstalled: a verify of a package the ledger does not record
// fails install.package_not_installed; without a ledger it fails
// install.ledger_unavailable.
func TestVerifyNotInstalled(t *testing.T) {
	e := newLedgerEnv(t)
	in := ledgerInstaller(t, e, e.open(t), nil)
	if r := verifyReport(t, in, "ver-1", "job-none"); r.Phase != transfer.PhaseFailed || r.ErrorCode != CodePackageNotInstalled {
		t.Fatalf("verify of nothing = %+v", r)
	}
	bare, err := New(Options{BinariesDir: e.bins, ModelsDir: e.models})
	must(t, err)
	t.Cleanup(bare.Close)
	if r := verifyReport(t, bare, "ver-2", "job-none"); r.Phase != transfer.PhaseFailed || r.ErrorCode != CodeLedgerUnavailable {
		t.Fatalf("verify without a ledger = %+v", r)
	}
}

// TestVerifyLeavesDocumentQuietly: a verify that left the document before
// its outcome reports nothing more.
func TestVerifyLeavesDocumentQuietly(t *testing.T) {
	in, _, _ := installVerifyModel(t, false)
	if r := verifyReport(t, in, "ver-1", "job-m"); r.Phase != transfer.PhaseDone {
		t.Fatalf("verify = %+v", r)
	}
	in.Apply(verifyDoc())
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, ok := jobReport(in, "ver-1"); !ok {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("a verify that left the document is still reported")
}
