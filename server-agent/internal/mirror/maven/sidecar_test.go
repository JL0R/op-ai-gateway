// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package maven

import (
	"strings"
	"testing"
)

func TestParseSidecar(t *testing.T) {
	hex40 := strings.Repeat("0a", 20)
	hex64 := strings.Repeat("1b", 32)
	cases := []struct {
		name, alg, body, want string
		ok                    bool
	}{
		{"bare 40 hex", "sha1", hex40, hex40, true},
		{"sum tool form", "sha1", hex40 + "  lib-1.0.jar\n", hex40, true},
		{"upper case", "sha1", strings.ToUpper(hex40), hex40, true},
		{"leading whitespace", "sha1", "\n " + hex40 + "\n", hex40, true},
		{"39 hex", "sha1", hex40[:39], "", false},
		{"not hex", "sha1", strings.Repeat("zz", 20), "", false},
		{"html", "sha1", "<!DOCTYPE html>\n<html><body>" + hex40 + "</body></html>", "", false},
		{"2 KiB body", "sha1", hex40 + strings.Repeat(" ", 2048), "", false},
		{"empty", "sha1", "", "", false},
		{"sha256", "sha256", hex64, hex64, true},
		{"sha1 length as sha256", "sha256", hex40, "", false},
		{"sha512", "sha512", strings.Repeat("ab", 64), strings.Repeat("ab", 64), true},
		{"md5", "md5", strings.Repeat("cd", 16), strings.Repeat("cd", 16), true},
		{"unknown alg", "crc32", "deadbeef", "", false},
		{"openssl sha1", "sha1", "SHA1(lib-1.0.jar)= " + hex40 + "\n", hex40, true},
		{"openssl sha256 upper", "sha256", "SHA256(lib-1.0.jar)= " + strings.ToUpper(hex64), hex64, true},
		{"openssl3 name", "sha256", "SHA2-256(lib 1.0 (b).jar)= " + hex64 + "\r\n", hex64, true},
		{"openssl short hex", "sha1", "SHA1(lib.jar)= " + hex40[:39], "", false},
		{"openssl trailing token", "sha1", "SHA1(lib.jar)= " + hex40 + " x", "", false},
		{"openssl wrong length", "sha256", "SHA1(lib.jar)= " + hex40, "", false},
		{"openssl bad name", "sha1", "<b>(lib.jar)= " + hex40, "", false},
		{"openssl no space", "sha1", "SHA1(lib.jar)=" + hex40, "", false},
	}
	for _, c := range cases {
		got, ok := ParseSidecar(c.alg, []byte(c.body))
		if ok != c.ok || got != c.want {
			t.Errorf("%s: ParseSidecar = %q, %v; want %q, %v", c.name, got, ok, c.want, c.ok)
		}
	}
}
