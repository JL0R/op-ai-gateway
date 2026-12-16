// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"net/http/httptest"
	"op-ai-server-agent/internal/fsx"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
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
		_, err := l.VerifyInstalledBinary(exe)
		if !errors.Is(err, ErrInstalledExtraLink) || verifyClass(err) != "extra link" {
			t.Fatalf("verify with a foreign link = %v, want %v (class extra link)", err, ErrInstalledExtraLink)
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
		if _, err := led.VerifyInstalledBinary(exe); !errors.Is(err, ErrInstalledExtraLink) {
			t.Fatalf("verify with a foreign link = %v, want %v", err, ErrInstalledExtraLink)
		}
	})
	t.Run("foreign link inside the store", func(t *testing.T) {
		src, srv := newFakeSource(t)
		e := newLedgerEnv(t)
		led := e.open(t)
		in := dedupInstaller(t, e, led, true)
		installAll(t, in, versionedCopy(t, src, srv, "job-a", "b1", dedupArchive(t, []byte("server-a"))))
		exe := filepath.Join(e.bins, "llama.cpp", "b1", "llama-server.exe")
		other := strings.Repeat("f", 64)
		planted := filepath.Join(e.bins, blobsDir, "sha256", "ff", other+"-r")
		if err := os.MkdirAll(filepath.Dir(planted), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(storeEntry(e.bins, sha(cudaDLL), false), planted); err != nil {
			t.Fatal(err)
		}
		if _, err := led.VerifyInstalledBinary(exe); !errors.Is(err, ErrInstalledExtraLink) {
			t.Fatalf("verify with a second store name = %v, want %v", err, ErrInstalledExtraLink)
		}
	})
	t.Run("symlinked sibling directory", func(t *testing.T) {
		src, srv := newFakeSource(t)
		e := newLedgerEnv(t)
		led := e.open(t)
		in := dedupInstaller(t, e, led, true)
		installAll(t, in,
			versionedCopy(t, src, srv, "job-a", "b1", dedupArchive(t, []byte("server-a"))),
			versionedCopy(t, src, srv, "job-b", "b2", dedupArchive(t, []byte("server-b"))),
		)
		a, b := filepath.Join(e.bins, "llama.cpp", "b1"), filepath.Join(e.bins, "llama.cpp", "b2")
		// B's directory becomes a symlink to A's: B's recorded DLL path now
		// names A's directory entry, and must not count for it a second
		// time, which would hide one foreign link.
		if err := os.RemoveAll(b); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(a, b); err != nil {
			t.Skipf("symlinks unsupported here: %v", err)
		}
		if err := os.Link(filepath.Join(a, "ggml-cuda.dll"), filepath.Join(e.state, "foreign.dll")); err != nil {
			t.Fatal(err)
		}
		if _, err := led.VerifyInstalledBinary(filepath.Join(a, "llama-server.exe")); !errors.Is(err, ErrInstalledExtraLink) {
			t.Fatalf("verify with a foreign link behind a symlinked sibling = %v, want %v", err, ErrInstalledExtraLink)
		}
	})
}

// verifyClass is the failure class a verification error carries.
func verifyClass(err error) string {
	var rc interface{ ReasonClass() string }
	if errors.As(err, &rc) {
		return rc.ReasonClass()
	}
	return ""
}

// TestLinkRuleCountsLinksInFlight: the store's temporary adopt link, and a
// pending sibling record whose Linked path is not linked yet, both leave a
// package verifying: the rule counts what links the inode now.
func TestLinkRuleCountsLinksInFlight(t *testing.T) {
	src, srv := newFakeSource(t)
	e := newLedgerEnv(t)
	led := e.open(t)
	in := dedupInstaller(t, e, led, true)
	installAll(t, in, versionedCopy(t, src, srv, "job-a", "b1", dedupArchive(t, []byte("server-a"))))
	exe := filepath.Join(e.bins, "llama.cpp", "b1", "llama-server.exe")
	temp := filepath.Join(e.bins, filepath.FromSlash(adoptTemp))
	if err := os.MkdirAll(filepath.Dir(temp), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(storeEntry(e.bins, sha(cudaDLL), false), temp); err != nil {
		t.Fatal(err)
	}
	mustVerify(t, led, exe)
	if err := os.Remove(temp); err != nil {
		t.Fatal(err)
	}

	pkg := filepath.Join(e.bins, "llama.cpp", "b2")
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkg, "ggml-cuda.dll"), cudaDLL, 0o644); err != nil {
		t.Fatal(err)
	}
	rec := Record{
		JobID: "job-c", PackageID: "p-c", Kind: pkgfmt.KindBinary, Name: "llama.cpp", Version: "b2", Digest: "d",
		Path: pkg, InstalledAt: time.Now(),
		Files: []RecordFile{{RelPath: "ggml-cuda.dll", Size: int64(len(cudaDLL)), SHA256: sha(cudaDLL), Linked: true}},
	}
	if err := led.Begin(rec); err != nil {
		t.Fatal(err)
	}
	mustVerify(t, led, exe)
}

// TestDedupRehashesEntryForEachJob: what one job hashed or created is never
// trusted by the next: an entry whose bytes rotted in place (same size, mtime
// set back) is detected by the next install and replaced by its verified
// file, which keeps its own bytes.
func TestDedupRehashesEntryForEachJob(t *testing.T) {
	src, srv := newFakeSource(t)
	e := newLedgerEnv(t)
	led := e.open(t)
	in := dedupInstaller(t, e, led, true)
	installAll(t, in, versionedCopy(t, src, srv, "job-a", "b1", dedupArchive(t, []byte("server-a"))))
	entry := storeEntry(e.bins, sha(cudaDLL), false)
	fi, err := os.Stat(entry)
	if err != nil {
		t.Fatal(err)
	}
	rotted := append([]byte(nil), cudaDLL...)
	rotted[0] ^= 0xff
	if err := os.Chmod(entry, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(entry, rotted, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(entry, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	installAll(t, in, versionedCopy(t, src, srv, "job-b", "b2", dedupArchive(t, []byte("server-b"))))
	dll := filepath.Join(e.bins, "llama.cpp", "b2", "ggml-cuda.dll")
	got, err := os.ReadFile(dll)
	if err != nil || sha(got) != sha(cudaDLL) {
		t.Fatalf("the new install took the rotted entry's bytes (%v)", err)
	}
	if !sameFileAt(t, dll, entry) {
		t.Fatal("the rotted entry was not replaced by the verified file")
	}
	mustVerify(t, led, filepath.Join(e.bins, "llama.cpp", "b2", "llama-server.exe"))
}

// TestDroppedLinkedPendingStaysCounted: a pending install whose tree links
// store entries but does not verify at the next open is kept dormant instead
// of dropped, so the links its tree still holds keep counting and a sibling
// sharing an entry keeps verifying.
func TestDroppedLinkedPendingStaysCounted(t *testing.T) {
	src, srv := newFakeSource(t)
	e := newLedgerEnv(t)
	led := e.open(t)
	in := dedupInstaller(t, e, led, true)
	jobA := versionedCopy(t, src, srv, "job-a", "b1", dedupArchive(t, []byte("server-a")))
	installAll(t, in, jobA)
	archiveB := blobTarGz(t,
		blobEnt{name: "llama-server.exe", mode: 0o755, body: []byte("server-b")},
		blobEnt{name: "ggml-cuda.dll", mode: 0o644, body: cudaDLL},
		blobEnt{name: "zz.txt", mode: 0o644, body: []byte("last file")},
	)
	in.blobs[pkgfmt.KindBinary].crashAfterStore = func(rel string) bool { return path.Base(rel) == "zz.txt" }
	in.Apply(docOf(jobA, versionedCopy(t, src, srv, "job-b", "b2", archiveB)))
	waitPhase(t, in, "job-b", transfer.PhaseFailed)
	in.Close()
	b := filepath.Join(e.bins, "llama.cpp", "b2")
	if !sameFileAt(t, filepath.Join(b, "ggml-cuda.dll"), storeEntry(e.bins, sha(cudaDLL), false)) {
		t.Fatal("test setup: B's DLL is not linked")
	}
	if err := os.Remove(filepath.Join(b, "llama-server.exe")); err != nil { // B no longer verifies
		t.Fatal(err)
	}
	led2 := e.open(t)
	if led2.ReconciledAtOpen()["job-b"] != ReconcileDropped {
		t.Fatalf("reconcile = %q, want dropped", led2.ReconciledAtOpen()["job-b"])
	}
	dedupInstaller(t, e, led2, true)
	mustVerify(t, led2, filepath.Join(e.bins, "llama.cpp", "b1", "llama-server.exe"))
	if !exists(storeEntry(e.bins, sha(cudaDLL), false)) {
		t.Fatal("the entry B's tree links was swept")
	}
}

// keptDormantThenReinstalled leaves job-a (b1) installed and linked, job-b
// (b2) a linked pending install that failed verification at an open and was
// kept dormant, its tree then removed by the operator, and the same version
// installed again as job-b2 at the same place. It returns the open ledger,
// the running installer and the reinstalled package's dir.
func keptDormantThenReinstalled(t *testing.T) (ledgerEnv, *Ledger, *Installer, string) {
	t.Helper()
	src, srv := newFakeSource(t)
	e := newLedgerEnv(t)
	led := e.open(t)
	in := dedupInstaller(t, e, led, true)
	jobA := versionedCopy(t, src, srv, "job-a", "b1", dedupArchive(t, []byte("server-a")))
	installAll(t, in, jobA)
	archiveB := blobTarGz(t,
		blobEnt{name: "llama-server.exe", mode: 0o755, body: []byte("server-b")},
		blobEnt{name: "ggml-cuda.dll", mode: 0o644, body: cudaDLL},
		blobEnt{name: "zz.txt", mode: 0o644, body: []byte("last file")},
	)
	in.blobs[pkgfmt.KindBinary].crashAfterStore = func(rel string) bool { return path.Base(rel) == "zz.txt" }
	in.Apply(docOf(jobA, versionedCopy(t, src, srv, "job-b", "b2", archiveB)))
	waitPhase(t, in, "job-b", transfer.PhaseFailed)
	in.Close()
	b := filepath.Join(e.bins, "llama.cpp", "b2")
	must(t, os.Remove(filepath.Join(b, "llama-server.exe"))) // B no longer verifies
	led2 := e.open(t)
	if led2.ReconciledAtOpen()["job-b"] != ReconcileDropped {
		t.Fatalf("reconcile = %q, want dropped", led2.ReconciledAtOpen()["job-b"])
	}
	removeTree(t, b) // the operator clears the failed tree
	in2 := dedupInstaller(t, e, led2, true)
	installAll(t, in2, jobA, versionedCopy(t, src, srv, "job-b2", "b2", dedupArchive(t, []byte("server-b"))))
	if !sameFileAt(t, filepath.Join(b, "ggml-cuda.dll"), storeEntry(e.bins, sha(cudaDLL), false)) {
		t.Fatal("test setup: the reinstalled DLL is not linked")
	}
	return e, led2, in2, b
}

// removeTree removes dir and everything below it, read-only parts included.
func removeTree(t *testing.T, dir string) {
	t.Helper()
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o755)
		}
		return nil
	})
	must(t, os.RemoveAll(dir))
}

// verifyBothThenForeign checks that job-a (b1) and the reinstalled b2 verify,
// then that one foreign link to the shared DLL is refused for both.
func verifyBothThenForeign(t *testing.T, e ledgerEnv, led *Ledger, b string) {
	t.Helper()
	exeA := filepath.Join(e.bins, "llama.cpp", "b1", "llama-server.exe")
	exeB := filepath.Join(b, "llama-server.exe")
	mustVerify(t, led, exeA)
	mustVerify(t, led, exeB)
	foreign := filepath.Join(e.state, "foreign.dll")
	must(t, os.Link(filepath.Join(b, "ggml-cuda.dll"), foreign))
	t.Cleanup(func() { _ = os.Remove(foreign) })
	for _, exe := range []string{exeA, exeB} {
		if _, err := led.VerifyInstalledBinary(exe); !errors.Is(err, ErrInstalledExtraLink) {
			t.Fatalf("verify %s with a foreign link = %v, want %v", exe, err, ErrInstalledExtraLink)
		}
	}
	must(t, os.Remove(foreign))
}

// TestReinstallOverDormantLinkedPending: a linked pending install kept
// dormant shares its place with the same version installed again (Begin
// ignores dormant records); the one directory entry there counts once, so
// neither the sibling nor the reinstalled package is refused, and one
// foreign link still is.
func TestReinstallOverDormantLinkedPending(t *testing.T) {
	e, led, _, b := keptDormantThenReinstalled(t)
	verifyBothThenForeign(t, e, led, b)
}

// TestReinstallOverDormantLinkedPendingAcrossReopen: the same after a
// restart, where the dormant record is loaded pending again and conflicts
// with the reinstalled one: its flags are not taken from the files the
// reinstalled record owns, and its paths do not count a second time.
func TestReinstallOverDormantLinkedPendingAcrossReopen(t *testing.T) {
	e, _, in, b := keptDormantThenReinstalled(t)
	in.Close()
	led := e.open(t)
	dedupInstaller(t, e, led, true)
	verifyBothThenForeign(t, e, led, b)
}

// TestDormantPendingAtTakenPlaceKeepsItsFlags: a pending record loaded at a
// place a committed record holds goes dormant unchanged; its Linked flags
// are not settled from the files there, which are the committed record's.
func TestDormantPendingAtTakenPlaceKeepsItsFlags(t *testing.T) {
	e := newLedgerEnv(t)
	owner := binaryRecordAt(t, e, "j-owner", "llama", "b1") // plain lib.so, one link
	old := owner
	old.JobID, old.PackageID = "j-old", "p-old"
	old.Files = []RecordFile{{RelPath: "lib.so", Size: 3, SHA256: shaHex([]byte("old")), Linked: true}}
	forgeLedger(t, e, []Record{owner}, []Record{old})
	led := e.open(t)
	i := slices.IndexFunc(led.dormantP, func(r Record) bool { return r.JobID == "j-old" })
	if i < 0 {
		t.Fatal("the pending record at a taken place is not dormant")
	}
	if !led.dormantP[i].Files[0].Linked {
		t.Fatal("the dormant record's Linked flag was settled from the committed record's file")
	}
}

// TestTreelessDormantPendingIsNoDependant: a dormant pending record without a
// tree of its own (its tree failed verification while it links a store entry,
// or a committed record holds its place) does not keep its shared dependency
// from being deleted: it never starts, and a later start of it fails the
// dependency check. A dormant pending record kept for another reason still
// counts (TestHasDependantsCountsDormant).
func TestTreelessDormantPendingIsNoDependant(t *testing.T) {
	for _, tc := range []string{"failed verification", "place taken"} {
		e := newLedgerEnv(t)
		sh := binaryRecordAt(t, e, "j-sh", ".shared", "cudart", "b1")
		sh.AsDependency = true
		dep := binaryRecordAt(t, e, "j-dep", "llama", "b1")
		dep.Dependencies = []DependencyRef{refOf(sh)}
		dep.Files[0].Linked = true
		entry := storeEntry(e.bins, dep.Files[0].SHA256, false)
		must(t, os.MkdirAll(filepath.Dir(entry), 0o755))
		must(t, os.Link(filepath.Join(dep.Path, "lib.so"), entry))
		records := []Record{sh}
		if tc == "failed verification" {
			dep.Files = append(dep.Files, RecordFile{RelPath: "gone.so", Size: 4, SHA256: shaHex([]byte("gone"))})
		} else {
			again := dep
			again.JobID, again.PackageID, again.Dependencies, again.Files = "j-again", "p-again", nil, []RecordFile{{RelPath: "lib.so", Size: dep.Files[0].Size, SHA256: dep.Files[0].SHA256, Linked: true}}
			records = append(records, again)
		}
		forgeLedger(t, e, records, []Record{dep})
		led := e.open(t)
		if !slices.ContainsFunc(led.dormantP, func(r Record) bool { return r.JobID == "j-dep" }) {
			t.Fatalf("%s: the dependant is not kept dormant", tc)
		}
		if led.HasDependants("j-sh") {
			t.Fatalf("%s: a treeless dormant pending record counts as a dependant", tc)
		}
	}
}

// TestUnshare: undoing an adopt makes the file private again: an entry only
// this file links is removed and the file gets its private mode back; a file
// that shares its entry is removed.
func TestUnshare(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	data := []byte("bytes to share")
	sum := sha(data)
	for _, rel := range []string{"a/f", "b/f"} {
		if err := root.MkdirAll(path.Dir(rel), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := root.WriteFile(rel, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	b := newInstallBlobs(root)
	if linked, err := b.Adopt("a/f", sum, false); !linked || err != nil {
		t.Fatalf("Adopt a = %v, %v", linked, err)
	}
	if err := b.Unshare("a/f", sum, false); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(dir, filepath.FromSlash(entryRel(sum, false)))) {
		t.Fatal("an entry only the unshared file linked is still there")
	}
	if fi, err := os.Stat(filepath.Join(dir, "a", "f")); err != nil || fi.Mode().Perm()&0o200 == 0 || linkCount(t, filepath.Join(dir, "a", "f")) != 1 {
		t.Fatalf("the unshared file is not private and writable again: %v (%v)", fi, err)
	}

	for _, rel := range []string{"a/f", "b/f"} {
		if linked, err := b.Adopt(rel, sum, false); !linked || err != nil {
			t.Fatalf("Adopt %s = %v, %v", rel, linked, err)
		}
	}
	if err := b.Unshare("b/f", sum, false); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(dir, "b", "f")) {
		t.Fatal("a file sharing its entry must be removed")
	}
	if n := linkCount(t, filepath.Join(dir, "a", "f")); n != 2 {
		t.Fatalf("the other file has %d links, want the entry and itself", n)
	}
}

// TestLedgerSetLinked: SetLinked sets exactly the listed files Linked on a
// pending record, refuses a job without one, and refuses a WSL record.
func TestLedgerSetLinked(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	rec := writePackage(t, e.bins, "j1", time.Now())
	rec.Files = withLinked(rec.Files)
	if err := l.Begin(rec); err != nil {
		t.Fatal(err)
	}
	if err := l.SetLinked("j1", []string{"lib.so"}); err != nil {
		t.Fatal(err)
	}
	l.mu.Lock()
	got := map[string]bool{}
	for _, f := range l.pending[0].Files {
		got[f.RelPath] = f.Linked
	}
	l.mu.Unlock()
	if got["lib.so"] != true || got["bin/server"] != false {
		t.Fatalf("Linked flags = %v, want only lib.so", got)
	}
	if err := l.SetLinked("nope", nil); !errors.Is(err, ErrLedgerNotPending) {
		t.Fatalf("SetLinked without a pending record = %v", err)
	}
	if err := l.Commit("j1"); err != nil {
		t.Fatal(err)
	}
	if err := l.SetLinked("j1", nil); !errors.Is(err, ErrLedgerNotPending) {
		t.Fatalf("SetLinked on a committed record = %v", err)
	}
	wsl := rec
	wsl.JobID, wsl.Target = "j2", "wsl:Ubuntu"
	if err := l.validateFiles(wsl); !errors.Is(err, ErrLedgerRecordInvalid) {
		t.Fatalf("a Linked WSL record validated: %v", err)
	}
}

// TestDedupCommitFailureUnshares: a Commit that fails after the adopt step
// unshares before the rollback: the entry only the failed package linked is
// gone, the shared entry is back to its other package's links, that package
// still verifies, the failed job's staging is removed whole, and a later copy
// of the package installs (pulled and extracted afresh) and links again.
func TestDedupCommitFailureUnshares(t *testing.T) {
	src, srv := newFakeSource(t)
	e := newLedgerEnv(t)
	led := newFakeLedger()
	in, err := New(Options{BinariesDir: e.bins, ModelsDir: e.models, Ledger: led, DedupHardlinks: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(in.Close)
	installAll(t, in, versionedCopy(t, src, srv, "job-a", "b1", dedupArchive(t, []byte("server-a"))))
	dllEntry := storeEntry(e.bins, sha(cudaDLL), false)
	exeB := storeEntry(e.bins, sha([]byte("server-b")), true)

	led.mu.Lock()
	led.commitErr = errors.New("ledger down")
	led.mu.Unlock()
	archiveB := dedupArchive(t, []byte("server-b"))
	in.Apply(docOf(versionedCopy(t, src, srv, "job-b", "b2", archiveB)))
	if r := waitPhase(t, in, "job-b", transfer.PhaseFailed); r.ErrorCode != CodeRecordFailed {
		t.Fatalf("report = %+v", r)
	}
	if exists(filepath.Join(e.bins, "llama.cpp", "b2")) || exists(filepath.Join(e.bins, stagingDir, "job-b")) {
		t.Fatal("the failed install left its final path or its staging")
	}
	if exists(exeB) || linkCount(t, dllEntry) != 2 {
		t.Fatalf("unshare: B's own entry exists=%v, shared entry links=%d (want 2)", exists(exeB), linkCount(t, dllEntry))
	}

	led.mu.Lock()
	led.commitErr = nil
	led.mu.Unlock()
	installAll(t, in, versionedCopy(t, src, srv, "job-b2", "b2", archiveB))
	if !sameFileAt(t, filepath.Join(e.bins, "llama.cpp", "b2", "ggml-cuda.dll"), dllEntry) {
		t.Fatal("the retried copy was not linked")
	}
}

// TestDedupChmodFailureKeepsPlainFile: when a new entry cannot be made
// read-only it is removed again and the file stays a plain file, recorded
// without Linked.
func TestDedupChmodFailureKeepsPlainFile(t *testing.T) {
	src, srv := newFakeSource(t)
	e := newLedgerEnv(t)
	led := e.open(t)
	in := dedupInstaller(t, e, led, true)
	in.blobs[pkgfmt.KindBinary].chmod = func(*os.Root, string, os.FileMode) error { return errors.New("chmod refused") }
	installAll(t, in, versionedCopy(t, src, srv, "job-a", "b1", dedupArchive(t, []byte("server-a"))))
	pkg := filepath.Join(e.bins, "llama.cpp", "b1")
	if recordedFile(t, led, "job-a", "ggml-cuda.dll").Linked || linkCount(t, filepath.Join(pkg, "ggml-cuda.dll")) != 1 {
		t.Fatal("a file whose entry could not be made read-only must stay plain")
	}
	if exists(storeEntry(e.bins, sha(cudaDLL), false)) {
		t.Fatal("the writable entry was kept")
	}
	mustVerify(t, led, filepath.Join(pkg, "llama-server.exe"))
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

// TestPathFreeErr: the store's log lines carry an error's errno text, never
// the path a *fs.PathError or *os.LinkError holds.
func TestPathFreeErr(t *testing.T) {
	for _, err := range []error{
		&os.PathError{Op: "chmod", Path: "llama.cpp/b1/ggml-cuda.dll", Err: syscall.EACCES},
		&os.LinkError{Op: "link", Old: "llama.cpp/b1/x", New: ".blobs/sha256/ab/y", Err: syscall.EXDEV},
		errors.New("open /secret/path: denied"),
	} {
		if got := pathFreeErr(err); strings.Contains(got, "/") || strings.Contains(got, "llama") {
			t.Errorf("pathFreeErr(%v) = %q carries a path", err, got)
		}
	}
}

// TestLedgerErrText: a ledger write failure is logged path-free, a typed
// ledger failure keeps its own text.
func TestLedgerErrText(t *testing.T) {
	write := fmt.Errorf("install ledger could not be written: %w", &os.PathError{Op: "rename", Path: "/srv/agent/ledger.json", Err: syscall.ENOSPC})
	if got := ledgerErrText(write); strings.Contains(got, "/") || strings.Contains(got, "ledger.json") {
		t.Errorf("ledgerErrText(write) = %q carries a path", got)
	}
	if got := ledgerErrText(fmt.Errorf("commit: %w", ErrLedgerNotPending)); got != ErrLedgerNotPending.Error() {
		t.Errorf("ledgerErrText(not pending) = %q", got)
	}
}
