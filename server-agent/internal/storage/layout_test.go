// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import "testing"

func TestPackageDirRefusesUnsafeSegments(t *testing.T) {
	bad := []struct{ kind, cat, name, ver string }{
		{"binary", "", "..", "v1"},
		{"binary", "", "a/b", "v1"},
		{"binary", "", "llama", "../x"},
		{"binary", "", "llama", ""},
		{"binary", "", "CON", "v1"},
		{"binary", "", ".hidden", "v1"},
		{"model", "bogus", "qwen3", ""},
		{"model", "chat", "a\\b", ""},
		{"model", "chat", "", ""},
		{"other", "chat", "x", "v1"},
	}
	for _, c := range bad {
		if _, _, err := packageDir(c.kind, c.cat, c.name, c.ver, ""); err == nil {
			t.Errorf("packageDir(%q,%q,%q,%q) accepted", c.kind, c.cat, c.name, c.ver)
		}
	}
}

func TestPackageDirLayout(t *testing.T) {
	root, rel, err := packageDir("binary", "", "llama.cpp", "b6100", "")
	if err != nil || root != "binaries" || rel != "llama.cpp" {
		t.Fatalf("binary: %q %q %v", root, rel, err)
	}
	f, err := archiveFileName("llama.cpp", "b6100", "", "", "zip")
	if err != nil || rel+"/"+f != "llama.cpp/b6100.zip" {
		t.Fatalf("archive: %q %v", f, err)
	}
	if f, _ := archiveFileName("llama.cpp", "b6100", "", "", "tar.gz"); f != "b6100.tar.gz" {
		t.Fatalf("tar.gz: %q", f)
	}
	if _, err := archiveFileName("llama.cpp", "b6100", "", "", "rar"); err == nil {
		t.Fatal("unknown format accepted")
	}
	root, rel, err = packageDir("model", "chat", "qwen3", "", "")
	if err != nil || root != "models" || rel != "chat/qwen3" {
		t.Fatalf("model: %q %q %v", root, rel, err)
	}
}

func TestPackageDirVersionedModel(t *testing.T) {
	cases := []struct {
		version, variant, want string
		bad                    bool
	}{
		{"", "", "chat/qwen", false},
		{"v2", "", "chat/qwen/v2", false},
		{"v2", "Q8_0", "chat/qwen/v2/Q8_0", false},
		{"", "Q8_0", "", true},
		{"v2", "_", "", true},
		{"v2", "../x", "", true},
	}
	for _, c := range cases {
		root, rel, err := packageDir("model", "chat", "qwen", c.version, c.variant)
		if c.bad {
			if err == nil {
				t.Errorf("%q/%q accepted: %q", c.version, c.variant, rel)
			}
			continue
		}
		if err != nil || root != "models" || rel != c.want {
			t.Errorf("%q/%q: %q %q %v, want %q", c.version, c.variant, root, rel, err, c.want)
		}
	}
}

func TestArchiveRelLegacyAndVariant(t *testing.T) {
	cases := []struct{ variant, platform, ext, want string }{
		{"", "", ".zip", "binaries/llama/b1.zip"},
		{"cuda-12.4", "windows-x86_64", ".zip", "binaries/llama/b1/windows-x86_64/cuda-12.4.zip"},
		{"vulkan", "", ".tar.gz", "binaries/llama/b1/_/vulkan.tar.gz"},
		{"", "linux-x86_64", ".zip", "binaries/llama/b1/linux-x86_64/_.zip"},
	}
	for _, c := range cases {
		got, err := archiveRel("llama", "b1", c.variant, c.platform, c.ext)
		if err != nil || got != c.want {
			t.Errorf("archiveRel(%q,%q): %q %v, want %q", c.variant, c.platform, got, err, c.want)
		}
	}
	for _, c := range []struct{ variant, platform, ext string }{
		{"_", "", ".zip"}, {"", "amiga", ".zip"}, {"", "", ""},
	} {
		if _, err := archiveRel("llama", "b1", c.variant, c.platform, c.ext); err == nil {
			t.Errorf("archiveRel(%q,%q,%q) accepted", c.variant, c.platform, c.ext)
		}
	}
}

func TestPathsNestBySegment(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"chat/qwen", "chat/qwen/v2", true},
		{"chat/qwen/v2", "chat/qwen", true},
		{"chat/qwen", "chat/qwen2", false},
		{"chat/qwen", "chat/qwen", false},
	} {
		if got := pathsNest(c.a, c.b); got != c.want {
			t.Errorf("pathsNest(%q,%q)=%v", c.a, c.b, got)
		}
	}
}
