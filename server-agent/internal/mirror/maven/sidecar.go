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
// "sha512" or "md5") publishes, lower-cased: its first whitespace-separated
// token when that is hex of the alg's length (40, 64, 128, 32) -- the bare
// form and the "<hex>  <file>" form of the sum tools -- else the hex after
// "= " of the openssl form "<ALG>(<file>)= <hex>". A body over 1 KiB, an
// unknown alg or any other content (an HTML page) is false.
func ParseSidecar(alg string, body []byte) (string, bool) {
	a, ok := sidecarAlgs[alg]
	if !ok || len(body) > maxSidecar {
		return "", false
	}
	fields := bytes.Fields(body)
	if len(fields) == 0 {
		return "", false
	}
	if tok, ok := hexDigest(fields[0], a.hexLen); ok {
		return tok, true
	}
	return hexDigest(opensslDigest(body), a.hexLen)
}

// hexDigest returns tok lower-cased when it is hex of n digits.
func hexDigest(tok []byte, n int) (string, bool) {
	if len(tok) != n {
		return "", false
	}
	s := strings.ToLower(string(tok))
	if _, err := hex.DecodeString(s); err != nil {
		return "", false
	}
	return s, true
}

// opensslDigest returns the digest token of a first line in the openssl
// form "<ALG>(<file>)= <hex>" (ALG of [A-Za-z0-9-]), else nil.
func opensslDigest(body []byte) []byte {
	line, _, _ := bytes.Cut(bytes.TrimLeft(body, " \t\r\n"), []byte("\n"))
	open := bytes.IndexByte(line, '(')
	if open <= 0 {
		return nil
	}
	for _, c := range line[:open] {
		if !alnum(c) && c != '-' {
			return nil
		}
	}
	i := bytes.LastIndex(line, []byte(")= "))
	if i < open {
		return nil
	}
	tok := bytes.Fields(line[i+3:])
	if len(tok) != 1 {
		return nil
	}
	return tok[0]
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
