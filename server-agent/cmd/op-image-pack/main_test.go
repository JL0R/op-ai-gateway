// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package main

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"op-ai-server-agent/internal/imagepack"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func writeJSON(t *testing.T, p string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readEntry(t *testing.T, p string) imagepack.ManifestEntry {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var e imagepack.ManifestEntry
	if err := json.Unmarshal(b, &e); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestManifestSubcommandWritesSchema1(t *testing.T) {
	entries := t.TempDir()
	writeJSON(t, filepath.Join(entries, "b.json"), imagepack.ManifestEntry{Name: "zeta", Error: imagepack.CodePackFailed})
	writeJSON(t, filepath.Join(entries, "a.json"), imagepack.ManifestEntry{
		Name: "agent-codex", VersionLabel: "2.16.1", IndexDigest: "sha256:" + strings.Repeat("a", 64), IndexSize: 312,
		Dir: "agent-codex", Platforms: []imagepack.ManifestPlatform{{
			Platform: "linux/amd64", ManifestDigest: "sha256:" + strings.Repeat("b", 64),
			ConfigDigest: "sha256:" + strings.Repeat("c", 64), Bytes: 1234,
		}},
	})
	if err := os.WriteFile(filepath.Join(entries, "notes.txt"), []byte("not an entry"), 0o600); err != nil {
		t.Fatal(err)
	}
	outDir := t.TempDir()
	out := filepath.Join(outDir, "manifest.json")
	if err := os.WriteFile(out, []byte("old"), 0o600); err != nil { // replaced, not appended to
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	code := run([]string{"manifest", "-entries", entries, "-built-at", "2027-01-01T00:00:00Z", "-git-revision", "abc123", "-out", out}, &stderr)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	info, err := os.Stat(out)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o644 {
		t.Errorf("mode = %o, want 0644", info.Mode().Perm())
	}
	names, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 1 {
		t.Errorf("out dir holds %d files, want only manifest.json (no temp file left)", len(names))
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var m imagepack.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	if m.Schema != 1 || m.BuiltAt != "2027-01-01T00:00:00Z" || m.GitRevision != "abc123" {
		t.Errorf("manifest = %+v", m)
	}
	var got []string
	for _, e := range m.Images {
		got = append(got, e.Name)
	}
	if !slices.Equal(got, []string{"agent-codex", "zeta"}) {
		t.Fatalf("images = %q", got)
	}
	if p := m.Images[0].Platforms; len(p) != 1 || p[0].Bytes != 1234 || m.Images[0].IndexSize != 312 {
		t.Errorf("agent-codex = %+v", m.Images[0])
	}
	for _, k := range []string{`"schema":1`, `"built_at":`, `"git_revision":`, `"images":`, `"index_digest":`, `"version_label":`, `"manifest_digest":`, `"dir":"agent-codex"`, `"error":"pack.failed"`} {
		if !strings.Contains(string(raw), k) {
			t.Errorf("manifest lacks %s: %s", k, raw)
		}
	}

	// No entries give an empty list, not null, and an empty revision is kept.
	empty := t.TempDir()
	if code := run([]string{"manifest", "-entries", empty, "-built-at", "t", "-git-revision", "", "-out", out}, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	raw, err = os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"images":[]`) || !strings.Contains(string(raw), `"git_revision":""`) {
		t.Errorf("empty manifest = %s", raw)
	}
}

func TestManifestSubcommandRefusesBrokenEntry(t *testing.T) {
	entries := t.TempDir()
	if err := os.WriteFile(filepath.Join(entries, "a.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "manifest.json")
	var stderr bytes.Buffer
	if code := run([]string{"manifest", "-entries", entries, "-built-at", "t", "-out", out}, &stderr); code == 0 {
		t.Fatal("a broken entry gave a manifest")
	}
	if _, err := os.Stat(out); err == nil {
		t.Fatal("a manifest was written")
	}
}

func writeDescriptor(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "image.json")
	writeJSON(t, p, imagepack.Descriptor{
		Name:   "agent-test",
		Config: imagepack.ImageConfig{User: "node", WorkingDir: "/w", Entrypoint: []string{"/e"}, Env: []string{"A=1"}},
		Labels: map[string]string{imagepack.VersionLabel: "9.9.9"},
	})
	return p
}

func TestPackFailureWritesErrorEntry(t *testing.T) {
	desc := writeDescriptor(t)
	notTar := filepath.Join(t.TempDir(), "rootfs.tar")
	if err := os.WriteFile(notTar, []byte("this is not a tar archive, not at all"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"missing rootfs":     {[]string{"-descriptor", desc, "-rootfs", "linux/amd64=" + filepath.Join(t.TempDir(), "absent")}, imagepack.CodeRootfsMissing},
		"missing rootfs tar": {[]string{"-descriptor", desc, "-rootfs-tar", "linux/amd64=" + filepath.Join(t.TempDir(), "absent.tar")}, imagepack.CodeRootfsMissing},
		"broken rootfs tar":  {[]string{"-descriptor", desc, "-rootfs-tar", "linux/amd64=" + notTar}, imagepack.CodePackFailed},
		"broken descriptor":  {[]string{"-descriptor", filepath.Join(t.TempDir(), "absent.json"), "-rootfs", "linux/amd64=" + t.TempDir()}, imagepack.CodePackFailed},
	} {
		t.Run(name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "agent-test")
			entry := filepath.Join(t.TempDir(), "agent-test.json")
			var stderr bytes.Buffer
			code := run(append([]string{"pack", "-out", out, "-entry", entry}, tc.args...), &stderr)
			if code != 0 {
				t.Fatalf("exit %d, want 0 so the agent binaries still build: %s", code, stderr.String())
			}
			if e := readEntry(t, entry); !reflect.DeepEqual(e, imagepack.ManifestEntry{Name: "agent-test", Error: tc.want}) {
				t.Fatalf("entry = %+v, want name agent-test and error %s", e, tc.want)
			}
			if stderr.Len() == 0 {
				t.Error("the failure was not logged")
			}
			if _, err := os.Stat(out); err == nil {
				t.Error("a failed pack left its out dir")
			}
		})
	}
}

func TestPackWritesEntry(t *testing.T) {
	rootfs := t.TempDir()
	if err := os.WriteFile(filepath.Join(rootfs, "hello"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "agent-test")
	entry := filepath.Join(t.TempDir(), "agent-test.json")
	var stderr bytes.Buffer
	code := run([]string{"pack", "-descriptor", writeDescriptor(t), "-rootfs", "linux/arm64=" + rootfs, "-rootfs", "linux/amd64=" + rootfs, "-out", out, "-entry", entry}, &stderr)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	e := readEntry(t, entry)
	if e.Name != "agent-test" || e.VersionLabel != "9.9.9" || !strings.HasPrefix(e.IndexDigest, "sha256:") || e.Dir != "agent-test" || e.Error != "" {
		t.Fatalf("entry = %+v", e)
	}
	if len(e.Platforms) != 2 || e.Platforms[0].Platform != "linux/amd64" || e.Platforms[1].Platform != "linux/arm64" {
		t.Fatalf("platforms = %+v", e.Platforms)
	}
	if _, err := os.Stat(filepath.Join(out, "index.json")); err != nil {
		t.Fatal(err)
	}
}

func TestUsageErrors(t *testing.T) {
	for name, args := range map[string][]string{
		"no command":      nil,
		"unknown command": {"build"},
		"pack no entry":   {"pack", "-descriptor", "d", "-rootfs", "linux/amd64=x", "-out", "o"},
		"pack no rootfs":  {"pack", "-descriptor", "d", "-out", "o", "-entry", "e"},
		"pack bad rootfs": {"pack", "-descriptor", "d", "-rootfs", "x", "-out", "o", "-entry", "e"},
		"manifest no out": {"manifest", "-entries", "e", "-built-at", "t"},
		"archive no tag":  {"docker-archive", "-layout", "l", "-platform", "linux/amd64", "-out", "o"},
		"archive no out":  {"docker-archive", "-layout", "l", "-platform", "linux/amd64", "-tag", "t:x"},
		"archive extra":   {"docker-archive", "-layout", "l", "-platform", "linux/amd64", "-tag", "t:x", "-out", "o", "x"},
	} {
		t.Run(name, func(t *testing.T) {
			var stderr bytes.Buffer
			if code := run(args, &stderr); code != 2 {
				t.Fatalf("exit %d, want 2", code)
			}
		})
	}
}

func TestDockerArchiveSubcommand(t *testing.T) {
	rootfs := t.TempDir()
	if err := os.WriteFile(filepath.Join(rootfs, "hello"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	layout := filepath.Join(t.TempDir(), "agent-test")
	var stderr bytes.Buffer
	if code := run([]string{"pack", "-descriptor", writeDescriptor(t), "-rootfs", "linux/amd64=" + rootfs, "-out", layout, "-entry", filepath.Join(t.TempDir(), "e.json")}, &stderr); code != 0 {
		t.Fatalf("pack exit %d: %s", code, stderr.String())
	}
	outDir := t.TempDir()
	out := filepath.Join(outDir, "packed.tar")
	code := run([]string{"docker-archive", "-layout", layout, "-platform", "linux/amd64", "-tag", "op-agent-test:packed", "-out", out}, &stderr)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	f, err := os.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h, err := tar.NewReader(f).Next()
	if err != nil || h.Name != "manifest.json" {
		t.Fatalf("first member = %v, %v; want manifest.json", h, err)
	}
	if names, _ := os.ReadDir(outDir); len(names) != 1 {
		t.Errorf("out dir holds %d files, want only the archive (no temp file left)", len(names))
	}

	// A platform the layout lacks fails and leaves nothing behind.
	missing := filepath.Join(outDir, "arm64.tar")
	if code := run([]string{"docker-archive", "-layout", layout, "-platform", "linux/arm64", "-tag", "t:x", "-out", missing}, &stderr); code != 1 {
		t.Fatalf("missing platform: exit %d, want 1", code)
	}
	if names, _ := os.ReadDir(outDir); len(names) != 1 {
		t.Errorf("out dir holds %d files after a failure, want 1", len(names))
	}
}
