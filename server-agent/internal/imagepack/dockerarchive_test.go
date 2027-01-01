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

// readArchive returns the regular files of a tar by name.
func readArchive(t *testing.T, raw []byte) (files map[string][]byte) {
	t.Helper()
	files = map[string][]byte{}
	tr := tar.NewReader(bytes.NewReader(raw))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files
		}
		if err != nil {
			t.Fatal(err)
		}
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

// The archive format is ociimage.WriteDockerArchive's and tested there;
// this checks the wrapper picks the platform it is asked for.
func TestWriteDockerArchivePicksPlatform(t *testing.T) {
	root := makeRootfs(t)
	img, out := packDir(t, testDescriptor(), Input{Platform: "linux/arm64", RootfsDir: root}, Input{Platform: "linux/amd64", RootfsDir: root})
	for _, platform := range []string{"linux/amd64", "linux/arm64/v8"} {
		t.Run(platform, func(t *testing.T) {
			p, _ := parsePlatform(platform)
			i := slices.IndexFunc(img.Platforms, func(pi ociimage.PlatformImage) bool { return pi.Platform.String() == p.String() })
			var buf bytes.Buffer
			if err := WriteDockerArchive(t.Context(), out, platform, "op-agent-test:packed", &buf); err != nil {
				t.Fatalf("WriteDockerArchive: %v", err)
			}
			files := readArchive(t, buf.Bytes())
			var m []struct {
				Config   string
				RepoTags []string
			}
			if err := json.Unmarshal(files["manifest.json"], &m); err != nil {
				t.Fatal(err)
			}
			if len(m) != 1 || !slices.Equal(m[0].RepoTags, []string{"op-agent-test:packed"}) {
				t.Fatalf("manifest.json = %s", files["manifest.json"])
			}
			if cfg, ok := files[m[0].Config]; !ok || sha256Digest(cfg) != img.Platforms[i].Config.Digest {
				t.Fatalf("Config %q is not the %s config", m[0].Config, platform)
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
