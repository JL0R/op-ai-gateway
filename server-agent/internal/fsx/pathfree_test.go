// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package fsx

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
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

type codedErr struct {
	code  string
	inner error
}

func (e *codedErr) Error() string     { return e.code + ": " + e.inner.Error() }
func (e *codedErr) Unwrap() error     { return e.inner }
func (e *codedErr) ErrorCode() string { return e.code }

// Transport failures keep a fixed, path-free class: the name lookup, TLS,
// the connection and the operation, never a URL, host or path.
func TestPathFreeTransportClasses(t *testing.T) {
	certErr := &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"dns", &url.Error{Op: "Get", URL: "https://gw.example/api/x", Err: &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "gw.example"}}}, "dns lookup failed"},
		{"tls certificate", &url.Error{Op: "Get", URL: "https://peer.example/v1/x", Err: certErr}, "tls certificate verification failed"},
		{"x509 hostname", fmt.Errorf("peer: %w", x509.HostnameError{Host: "peer.example", Certificate: &x509.Certificate{}}), "tls certificate verification failed"},
		{"tls handshake", fmt.Errorf("peer: %w", tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}), "tls handshake failed"},
		{"refused", &url.Error{Op: "Get", URL: "http://127.0.0.1:1/x", Err: &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}}, syscall.ECONNREFUSED.Error()},
		{"op without errno", &net.OpError{Op: "read", Net: "tcp", Err: errors.New("weird /srv/x")}, "read failed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := PathFree(c.err); got != c.want {
				t.Fatalf("PathFree(%v) = %q, want %q", c.err, got, c.want)
			}
		})
	}
}

// TransportKind is the short class storage logs as "kind".
func TestTransportKind(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{&net.DNSError{Name: "x"}, TransportDNS},
		{&tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}, TransportTLSCertificate},
		{tls.RecordHeaderError{}, TransportTLSHandshake},
		{os.NewSyscallError("connect", syscall.ECONNREFUSED), TransportRefused},
		{os.NewSyscallError("read", syscall.ECONNRESET), TransportReset},
		{fmt.Errorf("x: %w", timeoutErr{}), TransportTimeout},
		{&net.OpError{Op: "write", Err: errors.New("x")}, "write"},
		{errors.New("plain"), ""},
	}
	for _, c := range cases {
		if got := TransportKind(c.err); got != c.want {
			t.Errorf("TransportKind(%v) = %q, want %q", c.err, got, c.want)
		}
	}
}

// An error carrying a fixed code (ErrorCode) logs the code, with the
// path-free class of what it wraps when there is one.
func TestPathFreeErrorCode(t *testing.T) {
	inner := &fs.PathError{Op: "open", Path: "/home/u/.config/pip/pip.conf", Err: syscall.EACCES}
	if got := PathFree(fmt.Errorf("wsl: %w", &codedErr{"copy.io_failed", inner})); got != "copy.io_failed: "+syscall.EACCES.Error() {
		t.Fatalf("coded with errno = %q", got)
	}
	if got := PathFree(&codedErr{"install.helper_unavailable", errors.New("helper /usr/lib/op/install-helper: gone")}); got != "install.helper_unavailable" {
		t.Fatalf("coded without class = %q", got)
	}
}

// errors.Join: the first class found in the tree, never a joined text.
func TestPathFreeJoin(t *testing.T) {
	j := errors.Join(errors.New("rename /srv/x/a /srv/x/b"), &os.LinkError{Op: "link", Old: "/srv/a", New: "/srv/b", Err: syscall.EXDEV})
	if got := PathFree(j); got != syscall.EXDEV.Error() {
		t.Fatalf("PathFree(join) = %q", got)
	}
	if got := PathFree(errors.Join(errors.New("/srv/x"), errors.New("/srv/y"))); got != Unclassified {
		t.Fatalf("PathFree(join of unknown) = %q", got)
	}
}
