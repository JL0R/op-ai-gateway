// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirror

import (
	"context"
	"crypto/sha1" //nolint:gosec // git blob ids and published SHA-1 sums are SHA-1; this verifies a published hash, not a security property of ours
	"crypto/sha512"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"op-ai-server-agent/internal/mirror/store"
	"strings"
)

// ErrUnverifiedMismatch: a stored unverified entry does not match the hash a
// checked request published for it; nothing is served.
var ErrUnverifiedMismatch = fmt.Errorf("mirror: stored unverified content does not match the published hash: %w", store.ErrIntegrity)

// Check is what an artifact is verified against: a SHA-256 of the body,
// the git blob id (SHA-1 over "blob <Size>\x00" plus the body) with the
// body's Size, which GitBlobSHA1 requires (>= 0), a SHA-512 and a SHA-1 of
// the body. Every hash set must match. The hashes are hex, upper case
// accepted; a set SHA512 must be 128 and a set SHA1 40 hex digits. A Check
// with none of the four, or with a malformed side hash, is
// ErrIntegrityUnknown. The side hashes (GitBlobSHA1, SHA512, SHA1) are
// computed while the bytes arrive. MaxSize (> 0) bounds a fetched body: a
// longer one (by Content-Length or by the bytes that arrive) fails the
// download with ErrUpstream and nothing is stored; a stored entry is served
// whatever its size.
type Check struct {
	SHA256, GitBlobSHA1 string
	SHA512, SHA1        string
	Size, MaxSize       int64
}

func (c Check) valid() bool {
	if (c.SHA256 == "" && c.GitBlobSHA1 == "" && c.SHA512 == "" && c.SHA1 == "") || c.MaxSize < 0 {
		return false
	}
	if !optionalHex(c.SHA512, sha512.Size) || !optionalHex(c.SHA1, sha1.Size) {
		return false
	}
	return c.GitBlobSHA1 == "" || c.Size >= 0
}

// optionalHex reports whether s is empty or the hex (either case) of n bytes.
func optionalHex(s string, n int) bool {
	if s == "" {
		return true
	}
	raw, err := hex.DecodeString(s)
	return err == nil && len(raw) == n
}

// sideHash is one hash of a check computed over the body: the hasher and the
// hex digest it must produce.
type sideHash struct {
	h    hash.Hash
	want string
}

// sideHashes returns a fresh hasher for every side hash chk sets (the git
// blob id, SHA-512, SHA-1); none for a check with only a SHA-256, which the
// store verifies itself.
func (c Check) sideHashes() []sideHash {
	var hs []sideHash
	if c.GitBlobSHA1 != "" {
		hs = append(hs, sideHash{h: newGitBlobHash(c.Size), want: c.GitBlobSHA1})
	}
	if c.SHA512 != "" {
		hs = append(hs, sideHash{h: sha512.New(), want: c.SHA512})
	}
	if c.SHA1 != "" {
		hs = append(hs, sideHash{h: sha1.New(), want: c.SHA1}) //nolint:gosec // see the import
	}
	return hs
}

// sideHashesMatch reports whether every hasher of hs produced its digest.
func sideHashesMatch(hs []sideHash) bool {
	for _, s := range hs {
		if !strings.EqualFold(hex.EncodeToString(s.h.Sum(nil)), s.want) {
			return false
		}
	}
	return true
}

// verifyHeld checks the unverified entry e (open as b) against chk and marks
// it verified when every hash chk sets agrees: the SHA-256 by comparison,
// the side hashes by rehashing the blob in one pass. The store clears the
// flag only while the entry still has the compared SHA-256, so a key
// recommitted meanwhile stays unverified (store.ErrNotFound then).
func (c *Cache) verifyHeld(ctx context.Context, b *store.Blob, e store.Entry, chk Check) error {
	if chk.SHA256 != "" && !strings.EqualFold(chk.SHA256, e.SHA256) {
		return ErrUnverifiedMismatch
	}
	if hs := chk.sideHashes(); len(hs) > 0 {
		if err := matchSideHashes(ctx, b, e.Size, chk, hs); err != nil {
			return err
		}
	}
	return c.st.MarkVerified(e.Source, e.Key, e.SHA256)
}

// matchSideHashes hashes the stored blob b (size bytes) with every hasher of
// hs in one pass and compares them with their digests, then rewinds b. A git
// blob id also needs size to be chk.Size. The hash stops when ctx ends.
func matchSideHashes(ctx context.Context, b *store.Blob, size int64, chk Check, hs []sideHash) error {
	if chk.GitBlobSHA1 != "" && size != chk.Size {
		return ErrUnverifiedMismatch
	}
	ws := make([]io.Writer, len(hs))
	for i, s := range hs {
		ws[i] = s.h
	}
	if _, err := io.Copy(io.MultiWriter(ws...), &ctxReader{ctx: ctx, r: b}); err != nil {
		return err
	}
	if _, err := b.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if !sideHashesMatch(hs) {
		return ErrUnverifiedMismatch
	}
	return nil
}

// ctxReader fails a read once ctx has ended.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// newGitBlobHash returns a SHA-1 hasher primed with the git blob header of a
// size-byte body.
func newGitBlobHash(size int64) hash.Hash {
	h := sha1.New() //nolint:gosec // see the import
	_, _ = fmt.Fprintf(h, "blob %d\x00", size)
	return h
}

func isLowerHex(s string) bool {
	for i := range len(s) {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
