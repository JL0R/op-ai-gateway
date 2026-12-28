// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package ocipull

import (
	"errors"
	"strings"
	"testing"
)

func TestParseRef(t *testing.T) {
	hex := strings.Repeat("ab", 32)
	d := "sha256:" + hex
	ok := []struct {
		in   string
		want Ref
	}{
		{"nginx@" + d, Ref{"registry-1.docker.io", "library/nginx", d}},
		{"nginx:1.27@" + d, Ref{"registry-1.docker.io", "library/nginx", d}},
		{"docker.io/nginx@" + d, Ref{"registry-1.docker.io", "library/nginx", d}},
		{"index.docker.io/bitnami/redis@" + d, Ref{"registry-1.docker.io", "bitnami/redis", d}},
		{"docker.io/library/nginx@" + d, Ref{"registry-1.docker.io", "library/nginx", d}},
		{"ghcr.io/a/b:1@" + d, Ref{"ghcr.io", "a/b", d}},
		{"localhost:5000/x@" + d, Ref{"localhost:5000", "x", d}},
		{"127.0.0.1:5000/a/b/c@" + d, Ref{"127.0.0.1:5000", "a/b/c", d}},
		{"Registry.Example.com/a@" + d, Ref{"registry.example.com", "a", d}},
	}
	for _, c := range ok {
		got, err := ParseRef(c.in)
		if err != nil || got != c.want {
			t.Errorf("ParseRef(%q) = %+v, %v; want %+v", c.in, got, err, c.want)
		}
	}

	for _, in := range []string{"nginx:1", "nginx", "ghcr.io/a/b:1", "nginx@sha512:" + hex + hex} {
		if _, err := ParseRef(in); !errors.Is(err, ErrUnpinned) {
			t.Errorf("ParseRef(%q) err = %v; want ErrUnpinned", in, err)
		}
	}

	for _, in := range []string{
		"",
		"@" + d,
		"nginx@sha256:abc",
		"nginx@sha256:" + strings.ToUpper(hex),
		"Nginx@" + d,
		"a//b@" + d,
		"nginx:bad tag@" + d,
		"ghcr.io/@" + d,
		"bad_host!.io/a@" + d,
	} {
		_, err := ParseRef(in)
		if err == nil || errors.Is(err, ErrUnpinned) {
			t.Errorf("ParseRef(%q) err = %v; want an invalid-reference error", in, err)
		}
	}
}
