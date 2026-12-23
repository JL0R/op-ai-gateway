// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areas

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

func TestCleanPath(t *testing.T) {
	seg255 := strings.Repeat("s", 255)
	path4096 := strings.Repeat("/"+strings.Repeat("p", 127), 32)
	if len(path4096) != 4096 {
		t.Fatalf("fixture is %d bytes", len(path4096))
	}
	for _, tc := range []struct {
		name, in string
		ok       bool
	}{
		{"plain", "/a/b", true},
		{"root", "/", true},
		{"spaces and unicode", "/Ä ö/ü ß.txt", true},
		{"backslash kept", `/a\b`, true},
		{"leading dot name", "/.env", true},
		{"dots inside a name", "/a..b/...", true},
		{"255-byte segment", "/" + seg255, true},
		{"4096-byte path", path4096, true},
		{"empty", "", false},
		{"relative", "a/b", false},
		{"dot segment", "/a/./b", false},
		{"dot only", "/.", false},
		{"dotdot", "/a/../b", false},
		{"dotdot escape", "/..", false},
		{"double slash", "/a//b", false},
		{"leading double slash", "//a", false},
		{"trailing slash", "/a/b/", false},
		{"NUL", "/a\x00b", false},
		{"control char", "/a\nb", false},
		{"DEL", "/a\x7fb", false},
		{"C1 control", "/a\u0085b", false},
		{"invalid UTF-8", "/a\xffb", false},
		{"256-byte segment", "/" + seg255 + "s", false},
		{"4097-byte path", path4096 + "x", false},
	} {
		got, err := CleanPath(tc.in)
		switch {
		case tc.ok && (err != nil || got != tc.in):
			t.Errorf("%s: CleanPath = %q, %v; want it unchanged", tc.name, got, err)
		case !tc.ok && (!errors.Is(err, ErrInvalidPath) || Code(err) != "files.invalid_path"):
			t.Errorf("%s: CleanPath(%q) = %q, %v; want files.invalid_path", tc.name, tc.in, got, err)
		}
	}

	env := newTestEnv(t)
	if env.keys.FileID("/A.txt") == env.keys.FileID("/a.txt") {
		t.Fatal("A.txt and a.txt share a file id")
	}
	c := env.client(true)
	ctx := context.Background()
	mustWrite(t, c, "/A.txt", []byte("upper"), WriteOptions{})
	mustWrite(t, c, "/a.txt", []byte("lower"), WriteOptions{})
	if string(readAll(t, c, "/A.txt")) != "upper" || string(readAll(t, c, "/a.txt")) != "lower" {
		t.Fatal("A.txt and a.txt are not distinct")
	}
	for _, bad := range []string{"/../x", "/a/", "a", "/a\x00"} {
		if _, err := c.Write(ctx, testAreaID, bad, bytes.NewReader(nil), WriteOptions{}); !errors.Is(err, ErrInvalidPath) {
			t.Errorf("Write(%q): %v", bad, err)
		}
		if _, err := c.Stat(ctx, testAreaID, bad); !errors.Is(err, ErrInvalidPath) {
			t.Errorf("Stat(%q): %v", bad, err)
		}
	}
	if _, err := c.Write(ctx, testAreaID, "/", bytes.NewReader(nil), WriteOptions{}); !errors.Is(err, ErrInvalidPath) {
		t.Errorf("Write(/): %v", err)
	}
}
