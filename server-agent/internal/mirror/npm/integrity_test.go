// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package npm

import (
	"crypto/sha1" //nolint:gosec // npm publishes SHA-1 sums; the tests build them
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"op-ai-server-agent/internal/mirror"
	"testing"
)

// sri512 is the SRI token "sha512-<base64>" of b.
func sri512(b []byte) string {
	s := sha512.Sum512(b)
	return "sha512-" + base64.StdEncoding.EncodeToString(s[:])
}

// sri1 is the SRI token "sha1-<base64>" of b.
func sri1(b []byte) string {
	s := sha1.Sum(b) //nolint:gosec // see the import
	return "sha1-" + base64.StdEncoding.EncodeToString(s[:])
}

func hex512(b []byte) string {
	s := sha512.Sum512(b)
	return hex.EncodeToString(s[:])
}

func hex1(b []byte) string {
	s := sha1.Sum(b) //nolint:gosec // see the import
	return hex.EncodeToString(s[:])
}

func TestParseIntegrity(t *testing.T) {
	body := []byte("tarball bytes")
	other := []byte("other bytes")
	tests := []struct {
		name              string
		integrity, shasum string
		want              mirror.Check
		ok                bool
	}{
		{name: "sha512", integrity: sri512(body), want: mirror.Check{SHA512: hex512(body)}, ok: true},
		{
			name: "sha512 and sha1 with a matching shasum", integrity: sri512(body) + " " + sri1(body), shasum: hex1(body),
			want: mirror.Check{SHA512: hex512(body), SHA1: hex1(body)}, ok: true,
		},
		{name: "sha1 disagreeing with shasum", integrity: sri1(body), shasum: hex1(other)},
		{name: "unknown algorithm only", integrity: "md5-xx"},
		{name: "shasum only", shasum: hex1(body), want: mirror.Check{SHA1: hex1(body)}, ok: true},
		{name: "sha512 with options", integrity: sri512(body) + "?foo", want: mirror.Check{SHA512: hex512(body)}, ok: true},
		{name: "upper-case shasum", shasum: "ABCDEF0123456789ABCDEF0123456789ABCDEF01", want: mirror.Check{SHA1: "abcdef0123456789abcdef0123456789abcdef01"}, ok: true},
		{name: "unknown algorithm next to sha512", integrity: "md5-xx " + sri512(body), want: mirror.Check{SHA512: hex512(body)}, ok: true},
		{name: "two different sha512", integrity: sri512(body) + " " + sri512(other)},
		{name: "nothing"},
		{name: "malformed shasum ignored", integrity: sri512(body), shasum: "xyz", want: mirror.Check{SHA512: hex512(body)}, ok: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ParseIntegrity(tc.integrity, tc.shasum)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("ParseIntegrity = %+v, %v; want %+v, %v", got, ok, tc.want, tc.ok)
			}
		})
	}
}
