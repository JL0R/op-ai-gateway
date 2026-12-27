// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package vmguest verifies the guest bundle (kernel, initramfs, guest.json)
// the vm kind boots against the hashes compiled into the agent. The probe
// calls Check on every capability report, so file hashes are cached by
// (size, mtime) and an unchanged file is never hashed twice.
package vmguest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"op-ai-server-agent/internal/vmproto"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// expectedHashes is "<vmlinuz>:<initramfs>:<guest.json>" (sha256 hex), set by
// the agent build with -ldflags "-X
// op-ai-server-agent/internal/vmguest.expectedHashes=...". Empty in dev
// builds, where no bundle can match.
var expectedHashes string

// The kind reason codes Check returns (the same strings as the workload
// probe's ReasonGuestMissing and ReasonGuestMismatch; this package may only
// import vmproto).
const (
	reasonMissing  = "guest_missing"
	reasonMismatch = "guest_mismatch"
)

// Bundle file names inside the guest directory.
const (
	kernelName    = "vmlinuz"
	initramfsName = "initramfs"
	manifestName  = "guest.json"
)

// Manifest is guest.json. Arch is GOARCH ("amd64" or "arm64").
type Manifest struct {
	Version string `json:"version"`
	Proto   int    `json:"proto"`
	Arch    string `json:"arch"`
}

// Bundle is a verified guest bundle.
type Bundle struct {
	Dir, Kernel, Initramfs string
	Manifest               Manifest
}

type statKey struct {
	size  int64
	mtime time.Time
}

type cached struct {
	key  statKey
	hash string
}

// Checker verifies the bundle in one directory. It is safe for concurrent
// use.
type Checker struct {
	dir, agentVersion, goarch string
	expected                  string
	hashFile                  func(path string) (string, error)

	mu    sync.Mutex
	cache map[string]cached
}

// NewChecker returns a Checker for the bundle in dir, for an agent of
// agentVersion running on goarch (runtime.GOARCH).
func NewChecker(dir, agentVersion, goarch string) *Checker {
	return newCheckerWithHashes(dir, agentVersion, goarch, expectedHashes)
}

// newCheckerWithHashes is NewChecker against explicit
// "<vmlinuz>:<initramfs>:<guest.json>" hashes instead of the compiled ones.
func newCheckerWithHashes(dir, agentVersion, goarch, hashes string) *Checker {
	return &Checker{dir: dir, agentVersion: agentVersion, goarch: goarch, expected: hashes, hashFile: sha256File, cache: map[string]cached{}}
}

// Check returns the verified bundle and "", or a zero Bundle and a reason:
// "guest_missing" when a bundle file is absent (or vanishes while read), and
// "guest_mismatch" when the version, protocol or architecture differs, a
// hash differs, a file cannot be read, or the agent carries no compiled
// hashes (a dev build).
func (c *Checker) Check() (Bundle, string) {
	if c == nil || c.dir == "" {
		return Bundle{}, reasonMissing
	}
	kernel := filepath.Join(c.dir, kernelName)
	initramfs := filepath.Join(c.dir, initramfsName)
	manifest := filepath.Join(c.dir, manifestName)
	for _, p := range []string{kernel, initramfs, manifest} {
		if st, err := os.Stat(p); err != nil || !st.Mode().IsRegular() {
			return Bundle{}, readReason(err)
		}
	}
	m, raw, reason := c.readManifest(manifest)
	if reason != "" {
		return Bundle{}, reason
	}
	if reason := c.checkHashes(raw, kernel, initramfs); reason != "" {
		return Bundle{}, reason
	}
	return Bundle{Dir: c.dir, Kernel: kernel, Initramfs: initramfs, Manifest: m}, ""
}

// readManifest reads and parses guest.json and checks its version,
// protocol and architecture against the agent's; reason is "" when it
// matches.
func (c *Checker) readManifest(path string) (m Manifest, raw []byte, reason string) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Manifest{}, nil, readReason(err)
	}
	if json.Unmarshal(raw, &m) != nil {
		return Manifest{}, nil, reasonMismatch
	}
	if m.Version != c.agentVersion || m.Proto != vmproto.Version || m.Arch != c.goarch {
		return Manifest{}, nil, reasonMismatch
	}
	return m, raw, ""
}

// checkHashes compares the sha256 of the manifest bytes raw, the kernel and
// the initramfs with the compiled hashes; reason is "" when all match.
func (c *Checker) checkHashes(raw []byte, kernel, initramfs string) string {
	want := strings.Split(c.expected, ":")
	if len(want) != 3 {
		return reasonMismatch
	}
	sum := sha256.Sum256(raw)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), want[2]) {
		return reasonMismatch
	}
	for i, p := range []string{kernel, initramfs} {
		got, err := c.fileHash(p)
		if err != nil {
			return readReason(err)
		}
		if !strings.EqualFold(got, want[i]) {
			return reasonMismatch
		}
	}
	return ""
}

// readReason maps a failed stat or read to a reason: absent is missing, any
// other failure (including a non-regular file) is a mismatch.
func readReason(err error) string {
	if errors.Is(err, fs.ErrNotExist) {
		return reasonMissing
	}
	return reasonMismatch
}

// fileHash is the file's sha256, from the cache while its size and mtime are
// unchanged. A failed hash is never cached. The stat precedes the read, so a
// file rewritten while hashed is re-hashed on the next check.
func (c *Checker) fileHash(path string) (string, error) {
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	key := statKey{size: st.Size(), mtime: st.ModTime()}
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.cache[path]; ok && e.key == key {
		return e.hash, nil
	}
	h, err := c.hashFile(path)
	if err != nil {
		delete(c.cache, path)
		return "", err
	}
	c.cache[path] = cached{key: key, hash: h}
	return h, nil
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
