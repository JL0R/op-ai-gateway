// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"strings"
	"testing"
)

var testImageDigest = "sha256:" + strings.Repeat("ab", 32)

func TestParseImageReference(t *testing.T) {
	cases := []struct {
		name, ref string
		ok        bool
	}{
		{"valid", "op-images.invalid/agent-codex@" + testImageDigest, true},
		{"upper host", "OP-IMAGES.INVALID/agent-codex@" + testImageDigest, false},
		{"tag", "op-images.invalid/agent-codex:latest", false},
		{"other host", "docker.io/x@" + testImageDigest, false},
		{"upper name", "op-images.invalid/Agent@" + testImageDigest, false},
		{"nested name", "op-images.invalid/a/b@" + testImageDigest, false},
		{"short digest", "op-images.invalid/agent@sha256:abcd", false},
		{"upper digest", "op-images.invalid/agent@sha256:" + strings.Repeat("AB", 32), false},
		{"empty", "", false},
	}
	for _, c := range cases {
		name, digest, ok := ParseImageReference(c.ref)
		if ok != c.ok {
			t.Errorf("%s: ok = %v, want %v", c.name, ok, c.ok)
		}
		if ok && (name != "agent-codex" || digest != testImageDigest) {
			t.Errorf("%s: got %q %q", c.name, name, digest)
		}
	}
}

func TestImageReferenceRoundTrip(t *testing.T) {
	ref := ImageReference("my.tool_1", testImageDigest)
	name, digest, ok := ParseImageReference(ref)
	if !ok || name != "my.tool_1" || digest != testImageDigest {
		t.Fatalf("round trip of %q = %q %q %v", ref, name, digest, ok)
	}
}

func TestValidImageName(t *testing.T) {
	for _, n := range []string{"agent-codex", "a", "my.tool_1", strings.Repeat("a", 63)} {
		if !ValidImageName(n) {
			t.Errorf("ValidImageName(%q) = false", n)
		}
	}
	for _, n := range []string{"", "-x", "X", strings.Repeat("a", 64), "a/b", "a.", "con"} {
		if ValidImageName(n) {
			t.Errorf("ValidImageName(%q) = true", n)
		}
	}
}

func TestParseStorageImageMeta(t *testing.T) {
	raw := `{"index_digest":"` + testImageDigest + `","index_size":10,"platforms":[{"platform":"linux/amd64","manifest_digest":"m","config_digest":"c","bytes":5,"layers":2,"created":"x"}],"origin":"upload"}`
	m, ok := ParseStorageImageMeta(raw)
	if !ok || m.IndexSize != 10 || len(m.Platforms) != 1 || m.Platforms[0].Layers != 2 || m.Origin != "upload" {
		t.Fatalf("parsed = %+v, %v", m, ok)
	}
	for _, bad := range []string{"", "{", `{"index_digest":"x"}`} {
		if _, ok := ParseStorageImageMeta(bad); ok {
			t.Errorf("ParseStorageImageMeta(%q) ok", bad)
		}
	}
}
