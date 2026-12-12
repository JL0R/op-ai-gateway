// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package maven

import (
	"bytes"
	"crypto/md5"  //nolint:gosec // Maven publishes .md5 sidecars; the digest of a stored document is answered, not trusted
	"crypto/sha1" //nolint:gosec // Maven publishes .sha1 sidecars; verifying against a published hash, not a security property of ours
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"hash"
	"strings"
)

// maxSidecar bounds a sidecar body ParseSidecar accepts.
const maxSidecar = 1 << 10

// sidecarAlgs are the sidecar extensions served, with the hex length of
// their digest and a hasher for it.
var sidecarAlgs = map[string]struct {
	hexLen int
	hasher func() hash.Hash
}{
	"sha1":   {2 * sha1.Size, sha1.New},
	"sha256": {2 * sha256.Size, sha256.New},
	"sha512": {2 * sha512.Size, sha512.New},
	"md5":    {2 * md5.Size, md5.New},
}

// ParseSidecar returns the digest a sidecar of alg ("sha1", "sha256",
// "sha512" or "md5") publishes: its first whitespace-separated token when
// that is hex of the alg's length (40, 64, 128, 32), lower-cased. A body over
// 1 KiB, an unknown alg or any other token (an HTML page) is false. The
// "<hex>  <file>" form of the sum tools is accepted.
func ParseSidecar(alg string, body []byte) (string, bool) {
	a, ok := sidecarAlgs[alg]
	if !ok || len(body) > maxSidecar {
		return "", false
	}
	fields := bytes.Fields(body)
	if len(fields) == 0 || len(fields[0]) != a.hexLen {
		return "", false
	}
	tok := strings.ToLower(string(fields[0]))
	if _, err := hex.DecodeString(tok); err != nil {
		return "", false
	}
	return tok, true
}

// sidecarAlg returns the alg of a file name ending in one of the sidecar
// extensions, and the name without it.
func sidecarAlg(name string) (base, alg string, ok bool) {
	i := strings.LastIndexByte(name, '.')
	if i <= 0 {
		return "", "", false
	}
	if _, ok := sidecarAlgs[name[i+1:]]; !ok {
		return "", "", false
	}
	return name[:i], name[i+1:], true
}

// digestHex is the lower-hex digest of body under alg (one of sidecarAlgs).
func digestHex(alg string, body []byte) string {
	h := sidecarAlgs[alg].hasher()
	_, _ = h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}
