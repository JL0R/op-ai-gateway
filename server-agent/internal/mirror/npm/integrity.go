// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package npm

import (
	"crypto/sha1" //nolint:gosec // npm publishes SHA-1 sums (shasum, sha1- SRI); this verifies a published hash
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"op-ai-server-agent/internal/mirror"
	"strings"
)

// Presence flags of sums.has.
const (
	hasSHA512 uint8 = 1 << iota
	hasSHA256
	hasSHA1
)

// sums are the published digests of one tarball as fixed-size arrays (the
// packument index keeps one per version, so no hex strings): has says which
// are set; none set is a version without a usable hash.
type sums struct {
	sha512 [sha512.Size]byte
	sha256 [sha256.Size]byte
	sha1   [sha1.Size]byte
	has    uint8
}

// ParseIntegrity returns the check of a version's dist.integrity (SRI
// tokens split on spaces, each "<alg>-<base64>[?<opts>]": sha512, sha256 and
// sha1 are used, other algorithms ignored) and dist.shasum (40 hex digits, a
// SHA-1). False when no hash is usable, when the integrity's SHA-1 and the
// shasum disagree, or when one algorithm is given two different digests.
func ParseIntegrity(integrity, shasum string) (mirror.Check, bool) {
	s, ok := parseSums(integrity, shasum)
	if !ok {
		return mirror.Check{}, false
	}
	return s.check(), true
}

// parseSums is ParseIntegrity into sums.
func parseSums(integrity, shasum string) (sums, bool) {
	var s sums
	for _, tok := range strings.Fields(integrity) {
		alg, digest, ok := strings.Cut(tok, "-")
		if !ok {
			continue
		}
		digest, _, _ = strings.Cut(digest, "?")
		raw, err := base64.StdEncoding.DecodeString(digest)
		if err != nil {
			continue
		}
		if !s.set(alg, raw) {
			return sums{}, false
		}
	}
	if raw, err := hex.DecodeString(shasum); err == nil && len(shasum) == 2*sha1.Size {
		if !s.set("sha1", raw) {
			return sums{}, false
		}
	}
	return s, s.has != 0
}

// set records raw as the digest of alg when alg is one sums keeps and raw
// has its size (anything else is ignored). It reports false when the
// algorithm already holds a different digest.
func (s *sums) set(alg string, raw []byte) bool {
	var dst []byte
	var flag uint8
	switch alg {
	case "sha512":
		dst, flag = s.sha512[:], hasSHA512
	case "sha256":
		dst, flag = s.sha256[:], hasSHA256
	case "sha1":
		dst, flag = s.sha1[:], hasSHA1
	default:
		return true
	}
	if len(raw) != len(dst) {
		return true
	}
	if s.has&flag != 0 {
		return string(dst) == string(raw)
	}
	copy(dst, raw)
	s.has |= flag
	return true
}

// check is the mirror check of s (lower hex).
func (s sums) check() mirror.Check {
	var c mirror.Check
	if s.has&hasSHA512 != 0 {
		c.SHA512 = hex.EncodeToString(s.sha512[:])
	}
	if s.has&hasSHA256 != 0 {
		c.SHA256 = hex.EncodeToString(s.sha256[:])
	}
	if s.has&hasSHA1 != 0 {
		c.SHA1 = hex.EncodeToString(s.sha1[:])
	}
	return c
}
