// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package imagepack

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"op-ai-server-agent/internal/ociimage"
	"os"
	"slices"
	"testing"
)

// readArchive returns the members of a tar by name, regular files only.
func readArchive(t *testing.T, raw []byte) (names []string, files map[string][]byte) {
	t.Helper()
	files = map[string][]byte{}
	tr := tar.NewReader(bytes.NewReader(raw))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return names, files
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
		if h.Typeflag == tar.TypeReg {
			b, err := io.ReadAll(tr)
			if err != nil {
				t.Fatal(err)
			}
			files[h.Name] = b
		}
	}
}

func sha256Digest(b []byte) string {
	h := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(h[:])
}

func TestWriteDockerArchiveResolves(t *testing.T) {
	root := makeRootfs(t)
	img, out := packDir(t, testDescriptor(), Input{Platform: "linux/arm64", RootfsDir: root}, Input{Platform: "linux/amd64", RootfsDir: root})
	for _, platform := range []string{"linux/amd64", "linux/arm64/v8"} {
		t.Run(platform, func(t *testing.T) {
			p, _ := parsePlatform(platform)
			i := slices.IndexFunc(img.Platforms, func(pi ociimage.PlatformImage) bool { return pi.Platform.String() == p.String() })
			want := img.Platforms[i]
			var buf bytes.Buffer
			if err := WriteDockerArchive(t.Context(), out, platform, "op-agent-test:packed", &buf); err != nil {
				t.Fatalf("WriteDockerArchive: %v", err)
			}
			names, files := readArchive(t, buf.Bytes())
			if len(names) == 0 || names[0] != "manifest.json" {
				t.Fatalf("members = %v, want manifest.json first", names)
			}
			var m []struct {
				Config   string
				RepoTags []string
				Layers   []string
			}
			if err := json.Unmarshal(files["manifest.json"], &m); err != nil {
				t.Fatal(err)
			}
			if len(m) != 1 || !slices.Equal(m[0].RepoTags, []string{"op-agent-test:packed"}) {
				t.Fatalf("manifest.json = %s", files["manifest.json"])
			}
			cfg, ok := files[m[0].Config]
			if !ok || sha256Digest(cfg) != want.Config.Digest {
				t.Fatalf("Config %q does not resolve to config %s", m[0].Config, want.Config.Digest)
			}
			if len(m[0].Layers) != len(want.Layers) {
				t.Fatalf("layers = %v, want %d", m[0].Layers, len(want.Layers))
			}
			for j, l := range m[0].Layers {
				b, ok := files[l]
				if !ok || sha256Digest(b) != want.Layers[j].Digest {
					t.Fatalf("layer %q does not resolve to %s", l, want.Layers[j].Digest)
				}
			}
		})
	}
}

func TestWriteDockerArchiveRefuses(t *testing.T) {
	root := makeRootfs(t)
	img, out := packDir(t, testDescriptor(), Input{Platform: "linux/amd64", RootfsDir: root})
	var buf bytes.Buffer
	if err := WriteDockerArchive(t.Context(), out, "linux/arm64", "t:x", &buf); err == nil {
		t.Error("a platform the layout lacks: no error")
	}
	if err := WriteDockerArchive(t.Context(), out, "windows/amd64", "t:x", &buf); err == nil {
		t.Error("an unsupported platform: no error")
	}
	if err := WriteDockerArchive(t.Context(), out, "linux/amd64", "", &buf); err == nil {
		t.Error("an empty tag: no error")
	}
	layer := blobPath(out, img.Platforms[0].Layers[0].Digest)
	if err := os.WriteFile(layer, []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteDockerArchive(t.Context(), out, "linux/amd64", "t:x", &buf); err == nil {
		t.Error("a tampered layer: no error")
	}
}
