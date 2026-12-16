// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"net/http/httptest"
	"op-ai-server-agent/internal/fsx"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// blobEnt is one regular file of a test archive.
type blobEnt struct {
	name string
	mode int64
	body []byte
}

// blobTarGz builds a tar.gz of regular files.
func blobTarGz(t *testing.T, ents ...blobEnt) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range ents {
		if err := tw.WriteHeader(&tar.Header{Name: e.name, Mode: e.mode, Typeflag: tar.TypeReg, Size: int64(len(e.body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(e.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// cudaDLL is the library two llama.cpp builds share byte for byte.
var cudaDLL = []byte(strings.Repeat("ggml-cuda", 400))

// dedupArchive is a llama.cpp build: its own server binary and the shared
// ggml-cuda.dll.
func dedupArchive(t *testing.T, exe []byte) []byte {
	t.Helper()
	return blobTarGz(t,
		blobEnt{name: "llama-server.exe", mode: 0o755, body: exe},
		blobEnt{name: "ggml-cuda.dll", mode: 0o644, body: cudaDLL},
	)
}

// versionedCopy is the binary copy job of archive at version (its own final
// path below llama.cpp), served by src.
func versionedCopy(t *testing.T, src *fakeSource, srv *httptest.Server, id, version string, archive []byte) transfer.CopyJob {
	t.Helper()
	src.set(id, archive)
	job := binaryCopy(t, srv, id, archive)
	job.Package.Version = version
	return job
}

// dedupInstaller is an installer on e's dirs with its real ledger and the
// hard-link opt-in as given.
func dedupInstaller(t *testing.T, e ledgerEnv, led *Ledger, dedup bool) *Installer {
	t.Helper()
	in, err := New(Options{BinariesDir: e.bins, ModelsDir: e.models, Ledger: led, DedupHardlinks: dedup})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(in.Close)
	return in
}

// installAll applies jobs and waits until each is done.
func installAll(t *testing.T, in *Installer, jobs ...transfer.CopyJob) {
	t.Helper()
	in.Apply(docOf(jobs...))
	for _, j := range jobs {
		waitPhase(t, in, j.JobID, transfer.PhaseDone)
	}
}

func sameFileAt(t *testing.T, a, b string) bool {
	t.Helper()
	ai, err := os.Stat(a)
	if err != nil {
		t.Fatal(err)
	}
	bi, err := os.Stat(b)
	if err != nil {
		t.Fatal(err)
	}
	return os.SameFile(ai, bi)
}

func linkCount(t *testing.T, p string) uint64 {
	t.Helper()
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	n, err := fsx.LinkCount(f)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// recordedFile returns the record's file rel (fails the test without it).
func recordedFile(t *testing.T, led *Ledger, job, rel string) RecordFile {
	t.Helper()
	rec, ok := led.Committed(job)
	if !ok {
		t.Fatalf("no committed record for %s", job)
	}
	for _, f := range rec.Files {
		if f.RelPath == rel {
			return f
		}
	}
	t.Fatalf("%s records no %s", job, rel)
	return RecordFile{}
}

// mustVerify requires the entry point exe to pass the full and the warm
// start check.
func mustVerify(t *testing.T, led *Ledger, exe string) {
	t.Helper()
	if ok, err := led.VerifyInstalledBinary(exe); !ok || err != nil {
		t.Fatalf("VerifyInstalledBinary(%s) = %v, %v", exe, ok, err)
	}
	if ok, err := led.CheckInstalledBinaryWarm(exe); !ok || err != nil {
		t.Fatalf("CheckInstalledBinaryWarm(%s) = %v, %v", exe, ok, err)
	}
}

func storeEntry(dir, sum string, exec bool) string {
	return filepath.Join(dir, filepath.FromSlash(entryRel(sum, exec)))
}

// TestDedupLinksIdenticalFilesAcrossPackages: with the opt-in on, two builds
// carrying the same ggml-cuda.dll hold it as one inode (the store entry plus
// one link per package), every file is recorded Linked, and both packages
// pass the full and the warm start check. Identical model files are linked
// the same way.
func TestDedupLinksIdenticalFilesAcrossPackages(t *testing.T) {
	src, srv := newFakeSource(t)
	e := newLedgerEnv(t)
	led := e.open(t)
	in := dedupInstaller(t, e, led, true)
	installAll(t, in,
		versionedCopy(t, src, srv, "job-a", "b1", dedupArchive(t, []byte("server-a"))),
		versionedCopy(t, src, srv, "job-b", "b2", dedupArchive(t, []byte("server-b"))),
	)
	a, b := filepath.Join(e.bins, "llama.cpp", "b1"), filepath.Join(e.bins, "llama.cpp", "b2")
	if !sameFileAt(t, filepath.Join(a, "ggml-cuda.dll"), filepath.Join(b, "ggml-cuda.dll")) {
		t.Fatal("the identical DLL of the two builds is not one inode")
	}
	if sameFileAt(t, filepath.Join(a, "llama-server.exe"), filepath.Join(b, "llama-server.exe")) {
		t.Fatal("different binaries share an inode")
	}
	entry := storeEntry(e.bins, sha(cudaDLL), false)
	if !sameFileAt(t, entry, filepath.Join(a, "ggml-cuda.dll")) || linkCount(t, entry) != 3 {
		t.Fatalf("store entry: same=%v links=%d, want the DLL's inode with 3 links", sameFileAt(t, entry, filepath.Join(a, "ggml-cuda.dll")), linkCount(t, entry))
	}
	if fi, err := os.Stat(entry); err != nil || fi.Mode().Perm()&0o222 != 0 {
		t.Fatalf("store entry is not read-only: %v (%v)", fi.Mode(), err)
	}
	for _, job := range []string{"job-a", "job-b"} {
		for _, rel := range []string{"llama-server.exe", "ggml-cuda.dll"} {
			if !recordedFile(t, led, job, rel).Linked {
				t.Fatalf("%s: %s is not recorded Linked", job, rel)
			}
		}
	}
	mustVerify(t, led, filepath.Join(a, "llama-server.exe"))
	mustVerify(t, led, filepath.Join(b, "llama-server.exe"))

	weights := []byte(strings.Repeat("w", 5000))
	src.set("job-m1", weights)
	src.set("job-m2", weights)
	installAll(t, in,
		modelCopy(t, srv, "job-m1", "qwen3", tfile{"m.gguf", weights}),
		modelCopy(t, srv, "job-m2", "qwen3-copy", tfile{"m.gguf", weights}),
	)
	m1, m2 := filepath.Join(e.models, "chat", "qwen3", "m.gguf"), filepath.Join(e.models, "chat", "qwen3-copy", "m.gguf")
	if !sameFileAt(t, m1, m2) || !sameFileAt(t, m1, storeEntry(e.models, sha(weights), false)) {
		t.Fatal("identical model files are not one inode with their store entry")
	}
	for _, job := range []string{"job-m1", "job-m2"} {
		rec, _ := led.Committed(job)
		if err := led.verifyTree(rec, nil); err != nil {
			t.Fatalf("%s: a linked model does not verify: %v", job, err)
		}
	}
}

// TestDedupKeepsExecAndNonExecApart: the same bytes as an executable and as a
// plain file go to two store entries (-x and -r), so a mode never leaks from
// one to the other through a shared inode.
func TestDedupKeepsExecAndNonExecApart(t *testing.T) {
	src, srv := newFakeSource(t)
	e := newLedgerEnv(t)
	led := e.open(t)
	in := dedupInstaller(t, e, led, true)
	same := []byte("same bytes, two modes")
	archive := blobTarGz(t,
		blobEnt{name: "tool.exe", mode: 0o755, body: same},
		blobEnt{name: "tool.dat", mode: 0o644, body: same},
	)
	installAll(t, in, versionedCopy(t, src, srv, "job-a", "b1", archive))
	pkg := filepath.Join(e.bins, "llama.cpp", "b1")
	exe, dat := filepath.Join(pkg, "tool.exe"), filepath.Join(pkg, "tool.dat")
	if sameFileAt(t, exe, dat) {
		t.Fatal("an executable and a plain file share an inode")
	}
	if !sameFileAt(t, exe, storeEntry(e.bins, sha(same), true)) || !sameFileAt(t, dat, storeEntry(e.bins, sha(same), false)) {
		t.Fatal("each mode must link its own store entry")
	}
	if fi, err := os.Stat(exe); err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm()&0o111 == 0) {
		t.Fatalf("the executable lost its execute bits: %v (%v)", fi.Mode(), err)
	}
	if fi, err := os.Stat(dat); err != nil || fi.Mode().Perm()&0o111 != 0 {
		t.Fatalf("the plain file became executable: %v (%v)", fi.Mode(), err)
	}
	mustVerify(t, led, exe)
}

// TestDedupFallsBackOnLinkError: where a link fails because the store and the
// file are on different volumes (EXDEV), or the rename over the file is
// refused because the file is in use, the file stays a plain file recorded
// without Linked, and the install succeeds.
func TestDedupFallsBackOnLinkError(t *testing.T) {
	t.Run("cross-volume link", func(t *testing.T) {
		src, srv := newFakeSource(t)
		e := newLedgerEnv(t)
		led := e.open(t)
		in := dedupInstaller(t, e, led, true)
		in.blobs[pkgfmt.KindBinary].link = func(*os.Root, string, string) error {
			return &os.LinkError{Op: "link", Err: syscall.EXDEV}
		}
		installAll(t, in, versionedCopy(t, src, srv, "job-a", "b1", dedupArchive(t, []byte("server-a"))))
		pkg := filepath.Join(e.bins, "llama.cpp", "b1")
		for _, rel := range []string{"llama-server.exe", "ggml-cuda.dll"} {
			if recordedFile(t, led, "job-a", rel).Linked {
				t.Fatalf("%s recorded Linked after the link failed", rel)
			}
			if n := linkCount(t, filepath.Join(pkg, rel)); n != 1 {
				t.Fatalf("%s has %d links", rel, n)
			}
		}
		mustVerify(t, led, filepath.Join(pkg, "llama-server.exe"))
	})
	t.Run("file in use", func(t *testing.T) {
		src, srv := newFakeSource(t)
		e := newLedgerEnv(t)
		led := e.open(t)
		in := dedupInstaller(t, e, led, true)
		installAll(t, in, versionedCopy(t, src, srv, "job-a", "b1", dedupArchive(t, []byte("server-a"))))
		busy := errors.New("sharing violation")
		b := in.blobs[pkgfmt.KindBinary]
		b.rename = func(*os.Root, string, string) error { return busy }
		b.inUse = func(err error) bool { return errors.Is(err, busy) }
		installAll(t, in, versionedCopy(t, src, srv, "job-b", "b2", dedupArchive(t, []byte("server-b"))))
		pkg := filepath.Join(e.bins, "llama.cpp", "b2")
		if recordedFile(t, led, "job-b", "ggml-cuda.dll").Linked || linkCount(t, filepath.Join(pkg, "ggml-cuda.dll")) != 1 {
			t.Fatal("a file in use must stay a plain file, recorded without Linked")
		}
		if !recordedFile(t, led, "job-b", "llama-server.exe").Linked {
			t.Fatal("a file with a new store entry needs no rename and is linked")
		}
		if exists(filepath.Join(e.bins, blobsDir, tempDirName)) && len(readDirOrNil(t, filepath.Join(e.bins, blobsDir, tempDirName))) != 0 {
			t.Fatal("the temporary link of the refused rename was left behind")
		}
		mustVerify(t, led, filepath.Join(pkg, "llama-server.exe"))
		mustVerify(t, led, filepath.Join(e.bins, "llama.cpp", "b1", "llama-server.exe"))
	})
}

func readDirOrNil(t *testing.T, dir string) []os.DirEntry {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return ents
}

// TestDedupCrashBetweenStoreAndLink: a crash after a store step and before the
// package path is the entry (a new entry linked into the store, or a present
// entry linked to its temporary name) leaves the pending record and a
// complete tree. The next OpenLedger commits it with Linked matching the disk,
// the next installer start removes the temporary link, and every package
// verifies.
func TestDedupCrashBetweenStoreAndLink(t *testing.T) {
	for name, crashJob := range map[string]string{"new entry": "job-a", "present entry": "job-b"} {
		t.Run(name, func(t *testing.T) {
			src, srv := newFakeSource(t)
			e := newLedgerEnv(t)
			led := e.open(t)
			in := dedupInstaller(t, e, led, true)
			jobA := versionedCopy(t, src, srv, "job-a", "b1", dedupArchive(t, []byte("server-a")))
			jobB := versionedCopy(t, src, srv, "job-b", "b2", dedupArchive(t, []byte("server-b")))
			b := in.blobs[pkgfmt.KindBinary]
			b.crashAfterStore = func(rel string) bool {
				return path.Base(rel) == "ggml-cuda.dll" && strings.Contains(rel, map[string]string{"job-a": "/b1/", "job-b": "/b2/"}[crashJob])
			}
			jobs := []transfer.CopyJob{jobA}
			if crashJob == "job-b" {
				installAll(t, in, jobA)
				jobs = []transfer.CopyJob{jobA, jobB}
			}
			in.Apply(docOf(jobs...))
			waitPhase(t, in, crashJob, transfer.PhaseFailed)
			in.Close()
			if !led.Pending(crashJob) {
				t.Fatal("the simulated crash did not leave the pending record")
			}

			led2 := e.open(t)
			if led2.ReconciledAtOpen()[crashJob] != ReconcileCommitted {
				t.Fatalf("reconcile = %q, want committed", led2.ReconciledAtOpen()[crashJob])
			}
			dedupInstaller(t, e, led2, true)
			if ents := readDirOrNil(t, filepath.Join(e.bins, blobsDir, tempDirName)); len(ents) != 0 {
				t.Fatalf("temporary links left after the installer start: %v", ents)
			}
			crashed := filepath.Join(e.bins, "llama.cpp", map[string]string{"job-a": "b1", "job-b": "b2"}[crashJob])
			dll := filepath.Join(crashed, "ggml-cuda.dll")
			linked := sameFileAt(t, dll, storeEntry(e.bins, sha(cudaDLL), false))
			// A new entry is the file itself from the store step on; a
			// present entry never replaced the file.
			if want := crashJob == "job-a"; linked != want {
				t.Fatalf("disk linked = %v after the crash, want %v", linked, want)
			}
			if got := recordedFile(t, led2, crashJob, "ggml-cuda.dll").Linked; got != linked {
				t.Fatalf("recorded Linked = %v, disk linked = %v", got, linked)
			}
			for _, rec := range led2.Records() {
				mustVerify(t, led2, filepath.Join(rec.Path, "llama-server.exe"))
			}
			if fi, err := os.Stat(storeEntry(e.bins, sha(cudaDLL), false)); err == nil && fi.Mode().Perm()&0o222 != 0 {
				t.Fatalf("the installer start left a writable store entry: %v", fi.Mode())
			}
		})
	}
}

// TestLedgerRefusesForeignHardlink: an extra hard link the ledger does not
// record raises a file's link count, and verification refuses the package,
// for a plain record and for a linked one.
func TestLedgerRefusesForeignHardlink(t *testing.T) {
	t.Run("plain record", func(t *testing.T) {
		e := newLedgerEnv(t)
		l := e.open(t)
		rec := writePackage(t, e.bins, "j1", time.Now())
		if err := l.Add(rec); err != nil {
			t.Fatal(err)
		}
		exe := filepath.Join(rec.Path, "bin", "server")
		mustVerify(t, l, exe)
		if err := os.Link(filepath.Join(rec.Path, "lib.so"), filepath.Join(e.state, "foreign.so")); err != nil {
			t.Skipf("hardlinks unsupported here: %v", err)
		}
		if _, err := l.VerifyInstalledBinary(exe); !errors.Is(err, ErrInstalledUnexpectedFile) {
			t.Fatalf("verify with a foreign link = %v, want %v", err, ErrInstalledUnexpectedFile)
		}
	})
	t.Run("linked install", func(t *testing.T) {
		src, srv := newFakeSource(t)
		e := newLedgerEnv(t)
		led := e.open(t)
		in := dedupInstaller(t, e, led, true)
		installAll(t, in, versionedCopy(t, src, srv, "job-a", "b1", dedupArchive(t, []byte("server-a"))))
		pkg := filepath.Join(e.bins, "llama.cpp", "b1")
		exe := filepath.Join(pkg, "llama-server.exe")
		mustVerify(t, led, exe)
		if err := os.Link(filepath.Join(pkg, "ggml-cuda.dll"), filepath.Join(e.state, "foreign.dll")); err != nil {
			t.Fatal(err)
		}
		if _, err := led.VerifyInstalledBinary(exe); !errors.Is(err, ErrInstalledUnexpectedFile) {
			t.Fatalf("verify with a foreign link = %v, want %v", err, ErrInstalledUnexpectedFile)
		}
	})
}

// TestDeleteUnlinksAndSweeps: deleting a package unlinks its paths and keeps
// a store entry another package still links (which keeps verifying); the
// last package's delete leaves the entry unlinked, and the sweep removes it.
func TestDeleteUnlinksAndSweeps(t *testing.T) {
	src, srv := newFakeSource(t)
	e := newLedgerEnv(t)
	led := e.open(t)
	in := dedupInstaller(t, e, led, true)
	installAll(t, in,
		versionedCopy(t, src, srv, "job-a", "b1", dedupArchive(t, []byte("server-a"))),
		versionedCopy(t, src, srv, "job-b", "b2", dedupArchive(t, []byte("server-b"))),
	)
	entry := storeEntry(e.bins, sha(cudaDLL), false)
	exeA := storeEntry(e.bins, sha([]byte("server-a")), true)

	deleteInstalled(t, in, "del-a", "job-a")
	if exists(filepath.Join(e.bins, "llama.cpp", "b1")) {
		t.Fatal("the deleted package is still there")
	}
	if !exists(entry) || linkCount(t, entry) != 2 {
		t.Fatal("the entry the other package links must stay, with one link less")
	}
	if exists(exeA) {
		t.Fatal("the sweep kept the entry only the deleted package linked")
	}
	if fi, err := os.Stat(entry); err != nil || fi.Mode().Perm()&0o222 != 0 {
		t.Fatalf("the kept entry is not read-only: %v (%v)", fi.Mode(), err)
	}
	mustVerify(t, led, filepath.Join(e.bins, "llama.cpp", "b2", "llama-server.exe"))

	deleteInstalled(t, in, "del-b", "job-b")
	if exists(entry) {
		t.Fatal("the sweep kept an entry no package links")
	}
}

// TestDedupOffBehavesAsBefore: with the opt-in off nothing is linked: no store,
// every file a plain file of one link, nothing recorded Linked.
func TestDedupOffBehavesAsBefore(t *testing.T) {
	src, srv := newFakeSource(t)
	e := newLedgerEnv(t)
	led := e.open(t)
	in := dedupInstaller(t, e, led, false)
	installAll(t, in,
		versionedCopy(t, src, srv, "job-a", "b1", dedupArchive(t, []byte("server-a"))),
		versionedCopy(t, src, srv, "job-b", "b2", dedupArchive(t, []byte("server-b"))),
	)
	a, b := filepath.Join(e.bins, "llama.cpp", "b1", "ggml-cuda.dll"), filepath.Join(e.bins, "llama.cpp", "b2", "ggml-cuda.dll")
	if sameFileAt(t, a, b) || linkCount(t, a) != 1 {
		t.Fatal("with the opt-in off identical files must stay separate")
	}
	if exists(filepath.Join(e.bins, blobsDir)) {
		t.Fatal("a store was created with the opt-in off")
	}
	for _, job := range []string{"job-a", "job-b"} {
		rec, _ := led.Committed(job)
		for _, f := range rec.Files {
			if f.Linked {
				t.Fatalf("%s: %s recorded Linked with the opt-in off", job, f.RelPath)
			}
		}
	}
	mustVerify(t, led, filepath.Join(e.bins, "llama.cpp", "b1", "llama-server.exe"))
}
