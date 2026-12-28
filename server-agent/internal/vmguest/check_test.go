// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vmguest

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"op-ai-server-agent/internal/vmproto"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const testVersion = "0.42.0"

func hexSum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

// setExpectedHashes sets the compiled hashes for one test.
func setExpectedHashes(t *testing.T, v string) {
	t.Helper()
	old := expectedHashes
	expectedHashes = v
	t.Cleanup(func() { expectedHashes = old })
}

// writeBundle writes a bundle and returns its directory; the compiled
// hashes are set to match it.
func writeBundle(t *testing.T, m Manifest) string {
	t.Helper()
	dir := t.TempDir()
	kernel, initramfs := []byte("kernel"), []byte("initramfs")
	manifest := []byte(fmt.Sprintf(`{"version":%q,"proto":%d,"arch":%q}`, m.Version, m.Proto, m.Arch))
	for name, b := range map[string][]byte{kernelName: kernel, initramfsName: initramfs, manifestName: manifest} {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	setExpectedHashes(t, hexSum(kernel)+":"+hexSum(initramfs)+":"+hexSum(manifest))
	return dir
}

func okManifest() Manifest {
	return Manifest{Version: testVersion, Proto: vmproto.Version, Arch: "amd64"}
}

func TestCheckOK(t *testing.T) {
	dir := writeBundle(t, okManifest())
	b, reason := NewChecker(dir, testVersion, "amd64").Check()
	if reason != "" {
		t.Fatalf("reason %q, want none", reason)
	}
	if b.Kernel != filepath.Join(dir, "vmlinuz") || b.Initramfs != filepath.Join(dir, "initramfs") || b.Dir != dir || b.Manifest != okManifest() {
		t.Fatalf("bundle %+v", b)
	}
}

func TestCheckMissingFiles(t *testing.T) {
	for _, name := range []string{"vmlinuz", "initramfs", "guest.json"} {
		t.Run(name, func(t *testing.T) {
			dir := writeBundle(t, okManifest())
			if err := os.Remove(filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
			if _, reason := NewChecker(dir, testVersion, "amd64").Check(); reason != "guest_missing" {
				t.Fatalf("reason %q, want guest_missing", reason)
			}
		})
	}
	if _, reason := NewChecker("", testVersion, "amd64").Check(); reason != "guest_missing" {
		t.Fatalf("empty dir: reason %q, want guest_missing", reason)
	}
}

func TestCheckVersionMismatch(t *testing.T) {
	m := okManifest()
	m.Version = "0.41.0"
	if _, reason := NewChecker(writeBundle(t, m), testVersion, "amd64").Check(); reason != "guest_mismatch" {
		t.Fatalf("reason %q", reason)
	}
}

func TestCheckProtoMismatch(t *testing.T) {
	m := okManifest()
	m.Proto = vmproto.Version + 1
	if _, reason := NewChecker(writeBundle(t, m), testVersion, "amd64").Check(); reason != "guest_mismatch" {
		t.Fatalf("reason %q", reason)
	}
}

func TestCheckArchMismatch(t *testing.T) {
	for arch, want := range map[string]string{"arm64": "guest_mismatch", "x86_64": "guest_mismatch", "amd64": ""} {
		m := okManifest()
		m.Arch = arch
		if _, reason := NewChecker(writeBundle(t, m), testVersion, "amd64").Check(); reason != want {
			t.Fatalf("arch %q: reason %q, want %q", arch, reason, want)
		}
	}
}

func TestCheckHashMismatch(t *testing.T) {
	for _, name := range []string{"vmlinuz", "initramfs", "guest.json"} {
		t.Run(name, func(t *testing.T) {
			dir := writeBundle(t, okManifest())
			p := filepath.Join(dir, name)
			b, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			// Same size, different content.
			b[0] ^= 1
			if err := os.WriteFile(p, b, 0o644); err != nil {
				t.Fatal(err)
			}
			if _, reason := NewChecker(dir, testVersion, "amd64").Check(); reason != "guest_mismatch" {
				t.Fatalf("reason %q", reason)
			}
		})
	}
}

func TestCheckEmptyExpectedIsMismatch(t *testing.T) {
	dir := writeBundle(t, okManifest())
	setExpectedHashes(t, "")
	if _, reason := NewChecker(dir, testVersion, "amd64").Check(); reason != "guest_mismatch" {
		t.Fatalf("reason %q", reason)
	}
}

func TestCheckCachesByStat(t *testing.T) {
	dir := writeBundle(t, okManifest())
	c := NewChecker(dir, testVersion, "amd64")
	calls := map[string]int{}
	inner := c.hashFile
	c.hashFile = func(p string) (string, error) { calls[filepath.Base(p)]++; return inner(p) }
	for range 2 {
		if _, reason := c.Check(); reason != "" {
			t.Fatalf("reason %q", reason)
		}
	}
	if calls["vmlinuz"] != 1 || calls["initramfs"] != 1 {
		t.Fatalf("hash calls %v, want one each", calls)
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(dir, "vmlinuz"), later, later); err != nil {
		t.Fatal(err)
	}
	if _, reason := c.Check(); reason != "" {
		t.Fatalf("reason %q", reason)
	}
	if calls["vmlinuz"] != 2 || calls["initramfs"] != 1 {
		t.Fatalf("after mtime change: hash calls %v, want vmlinuz twice, initramfs once", calls)
	}
}

func TestCheckReadFailureIsNotCached(t *testing.T) {
	dir := writeBundle(t, okManifest())
	c := NewChecker(dir, testVersion, "amd64")
	fail := true
	inner := c.hashFile
	c.hashFile = func(p string) (string, error) {
		if fail {
			return "", fmt.Errorf("read: input/output error")
		}
		return inner(p)
	}
	if _, reason := c.Check(); reason != "guest_mismatch" {
		t.Fatalf("failing read: reason %q, want guest_mismatch", reason)
	}
	fail = false
	if _, reason := c.Check(); reason != "" {
		t.Fatalf("after recovery: reason %q (the failure was cached)", reason)
	}
}

func TestCheckNonRegularFileIsMismatch(t *testing.T) {
	dir := writeBundle(t, okManifest())
	if err := os.Remove(filepath.Join(dir, initramfsName)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, initramfsName), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, reason := NewChecker(dir, testVersion, "amd64").Check(); reason != reasonMismatch {
		t.Fatalf("a dir in place of the initramfs: reason %q, want %q", reason, reasonMismatch)
	}
}

func TestCheckMalformedManifestIsMismatch(t *testing.T) {
	dir := writeBundle(t, okManifest())
	if err := os.WriteFile(filepath.Join(dir, manifestName), []byte(`{"version":`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, reason := NewChecker(dir, testVersion, "amd64").Check(); reason != reasonMismatch {
		t.Fatalf("a malformed guest.json: reason %q, want %q", reason, reasonMismatch)
	}
}
