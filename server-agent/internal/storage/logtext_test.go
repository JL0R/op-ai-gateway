// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// assertNoPathInLogs fails when the captured log names any of the package's
// coordinates, a layout directory or one of the storage directories.
func assertNoPathInLogs(t *testing.T, logs string, dirs ...string) {
	t.Helper()
	bad := []string{"qwen", "chat", ".staging", ".blobs", ".catalog", "a.gguf", "sub/b.bin"}
	for _, d := range dirs {
		bad = append(bad, d, filepath.ToSlash(d), filepath.Base(d))
	}
	for _, b := range bad {
		if strings.Contains(logs, b) {
			t.Fatalf("the log names %q:\n%s", b, logs)
		}
	}
}

// An upload whose install fails to link a file into place logs the job and
// the errno text, never the package, staging or blob path the *os.LinkError
// names; the job's report keeps its code and message.
func TestInstallFailureLogNamesNoPath(t *testing.T) {
	logs := captureLogs(t)
	bin, mod := t.TempDir(), t.TempDir()
	e := newUploadEnvAt(t, bin, mod, nil)
	e.s.modBlobs.link = linkErr(syscall.EACCES)
	files := map[string][]byte{"a.gguf": []byte("first"), "sub/b.bin": []byte("second")}
	order := []string{"a.gguf", "sub/b.bin"}
	applyUploads(e.s, "e1", modelSession("job-p", files, order, true))
	for i, rel := range order {
		put(t, e.s, "job-p", i, 0, files[rel], testSecret)
	}
	j := waitPhase(t, e.s, "job-p", transfer.PhaseFailed, transfer.PhaseDone)
	if j.Phase != transfer.PhaseFailed || j.ErrorCode != errUploadIOFailed {
		t.Fatalf("job %+v, want failed %s", j, errUploadIOFailed)
	}
	out := logs.String()
	if !strings.Contains(out, "moving a package file into place failed") || !strings.Contains(out, "job=job-p") {
		t.Fatalf("no install failure line for the job:\n%s", out)
	}
	if want := fmt.Sprintf("error=%q", syscall.EACCES.Error()); !strings.Contains(out, want) {
		t.Fatalf("the failure line lacks %s:\n%s", want, out)
	}
	assertNoPathInLogs(t, out, bin, mod)
}

// logErr names a refused archive by its code (an ArchiveError's text names
// the entry) and the adopt pass's summary by its own path-free text.
func TestLogErrClasses(t *testing.T) {
	ae := fmt.Errorf("inspect %s: %w", ".staging/job-1/files/0", &pkgfmt.ArchiveError{Code: "archive.unsafe_path", Entry: "../chat/qwen/a.gguf"})
	if got := logErr(ae); got != "archive.unsafe_path" {
		t.Fatalf("logErr(ArchiveError) = %q", got)
	}
	sum := &adoptIncompleteError{failed: 2, first: logErr(&fs.PathError{Op: "rename", Path: "chat/qwen/a.gguf", Err: syscall.EACCES})}
	if got := logErr(fmt.Errorf("adopt: %w", sum)); got != sum.Error() || strings.Contains(got, "qwen") {
		t.Fatalf("logErr(summary) = %q, want %q", got, sum.Error())
	}
	if got := logErr(fmt.Errorf("blob %s: %w", ".blobs/sha256/aa/aabb", errBlobUnreadable)); got != errBlobUnreadable.Error() {
		t.Fatalf("logErr(sentinel) = %q", got)
	}
}

// transportKind keeps storage's short classes on top of fsx.TransportKind.
func TestTransportKindKeepsStorageClasses(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{&tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}, "tls"},
		{tls.RecordHeaderError{}, "tls"},
		{&net.DNSError{Name: "huggingface.co"}, "dns"},
		{os.NewSyscallError("connect", syscall.ECONNREFUSED), "refused"},
		{&net.OpError{Op: "read", Err: errors.New("x")}, "read"},
		{errors.New("plain"), "other"},
	}
	for _, c := range cases {
		if got := transportKind(c.err); got != c.want {
			t.Errorf("transportKind(%v) = %q, want %q", c.err, got, c.want)
		}
	}
}
