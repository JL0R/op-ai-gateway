// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"reflect"
	"strings"
	"testing"
)

// The vectors mirror server-agent/internal/pkgfmt/descriptor_test.go, so the
// gateway's copy of the shape rules and the agent's cannot drift unnoticed.

func TestParseStorageDescriptorValid(t *testing.T) {
	d, err := parseStorageDescriptor([]byte(`{"platform":"linux-x86_64","install_script":"install.sh","entrypoints":["venv/bin/vllm"],"network":true}`))
	if err != nil {
		t.Fatal(err)
	}
	want := storageDescriptor{Platform: "linux-x86_64", InstallScript: "install.sh", Entrypoints: []string{"venv/bin/vllm"}, Network: true}
	if !reflect.DeepEqual(d, want) {
		t.Fatalf("got %+v, want %+v", d, want)
	}
}

func TestParseStorageDescriptorRefuses(t *testing.T) {
	eps := func(n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = `"bin/x"`
		}
		return "[" + strings.Join(parts, ",") + "]"
	}
	cases := map[string]string{
		"unknown field":     `{"platform":"linux-x86_64","bogus":1}`,
		"missing platform":  `{"entrypoints":["bin/x"]}`,
		"unknown platform":  `{"platform":"linux-riscv"}`,
		"script on windows": `{"platform":"windows-x86_64","install_script":"install.sh","entrypoints":["a.exe"]}`,
		"zero entrypoints":  `{"platform":"linux-x86_64","install_script":"install.sh"}`,
		"17 entrypoints":    `{"platform":"linux-x86_64","install_script":"install.sh","entrypoints":` + eps(17) + `}`,
		"dotdot":            `{"platform":"linux-x86_64","entrypoints":["../x"]}`,
		"absolute":          `{"platform":"linux-x86_64","entrypoints":["/abs"]}`,
		"backslash":         `{"platform":"linux-x86_64","entrypoints":["a\\b"]}`,
		"empty segment":     `{"platform":"linux-x86_64","entrypoints":["a//b"]}`,
		"trailing data":     `{"platform":"linux-x86_64"} {}`,
		"too large":         `{"platform":"linux-x86_64"}` + strings.Repeat(" ", maxDescriptorBytes+1-len(`{"platform":"linux-x86_64"}`)),
		"script bad path":   `{"platform":"linux-x86_64","install_script":"../i.sh","entrypoints":["a"]}`,
		"not json":          `nope`,
		"non-ascii path":    `{"platform":"linux-x86_64","entrypoints":["bin/é"]}`,
		"empty entrypoint":  `{"platform":"linux-x86_64","entrypoints":[""]}`,
		"dot segment":       `{"platform":"linux-x86_64","entrypoints":["a/./b"]}`,
		"trailing slash":    `{"platform":"linux-x86_64","entrypoints":["a/"]}`,
		"reserved name":     `{"platform":"linux-x86_64","entrypoints":["con.txt"]}`,
		"reserved COM1":     `{"platform":"linux-x86_64","entrypoints":["bin/COM1.exe"]}`,
		"reserved LPT9":     `{"platform":"linux-x86_64","entrypoints":["lpt9"]}`,
		"trailing dot":      `{"platform":"linux-x86_64","entrypoints":["bin/x."]}`,
		"trailing space":    `{"platform":"linux-x86_64","entrypoints":["bin/x "]}`,
		"path too long":     `{"platform":"linux-x86_64","entrypoints":["` + strings.Repeat("a", maxDescriptorPathLen+1) + `"]}`,
		"path too deep":     `{"platform":"linux-x86_64","entrypoints":["` + strings.Repeat("a/", maxDescriptorPathDepth) + `x"]}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := parseStorageDescriptor([]byte(body)); err == nil {
				t.Fatalf("accepted %q", name)
			}
		})
	}
}

// TestParseStorageDescriptorLibraryDirs mirrors pkgfmt's
// TestParseDescriptorLibraryDirs.
func TestParseStorageDescriptorLibraryDirs(t *testing.T) {
	d, err := parseStorageDescriptor([]byte(`{"platform":"windows-x86_64","library_dirs":["bin","lib/x64"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"bin", "lib/x64"}; !reflect.DeepEqual(d.LibraryDirs, want) {
		t.Fatalf("LibraryDirs = %v, want %v", d.LibraryDirs, want)
	}
	dirs := func(n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = `"d` + strings.Repeat("x", i+1) + `"`
		}
		return "[" + strings.Join(parts, ",") + "]"
	}
	for name, body := range map[string]string{
		"dotdot":         `{"platform":"linux-x86_64","library_dirs":["../lib"]}`,
		"absolute":       `{"platform":"linux-x86_64","library_dirs":["/lib"]}`,
		"dot":            `{"platform":"linux-x86_64","library_dirs":["."]}`,
		"empty":          `{"platform":"linux-x86_64","library_dirs":[""]}`,
		"hidden segment": `{"platform":"linux-x86_64","library_dirs":["lib/.hidden"]}`,
		"backslash":      `{"platform":"windows-x86_64","library_dirs":["lib\\x64"]}`,
		"separator":      `{"platform":"linux-x86_64","library_dirs":["a:b"]}`,
		"trailing slash": `{"platform":"linux-x86_64","library_dirs":["lib/"]}`,
		"duplicate":      `{"platform":"linux-x86_64","library_dirs":["lib","lib"]}`,
		"17 dirs":        `{"platform":"linux-x86_64","library_dirs":` + dirs(17) + `}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseStorageDescriptor([]byte(body)); err == nil {
				t.Fatalf("accepted %q", name)
			}
		})
	}
	if _, err := parseStorageDescriptor([]byte(`{"platform":"linux-x86_64","library_dirs":` + dirs(16) + `}`)); err != nil {
		t.Fatalf("16 library dirs: %v", err)
	}
}
