// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package ociimage

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"op-ai-server-agent/internal/ociimage/ocitest"
	"os"
	"slices"
	"testing"
)

// readLoadArchive returns the member names of a tar in order and the
// content of its regular files.
func readLoadArchive(t *testing.T, raw []byte) (names []string, files map[string][]byte) {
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

// loadArchiveFixture stages a two-platform layout below "img" and opens
// its linux/arm64 platform (the second, so the writers must not just take
// the first one).
func loadArchiveFixture(t *testing.T) (ocitest.Fixture, *os.Root, PlatformImage) {
	t.Helper()
	f := ocitest.Image(t, "linux/amd64", "linux/arm64")
	root := newRoot(t)
	if _, err := ReadArchive(context.Background(), bytes.NewReader(f.BuildxTar()), root, "img", DefaultLimits); err != nil {
		t.Fatal(err)
	}
	pi, err := OpenPlatform(context.Background(), root, "img", "linux/arm64", DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	return f, root, pi
}

// resolves reports whether files holds path with exactly the content of
// the fixture blob hex.
func resolves(f ocitest.Fixture, files map[string][]byte, path, hex string) bool {
	b, ok := files[path]
	return ok && path == "blobs/sha256/"+hex && bytes.Equal(b, f.Blobs[hex])
}

func TestWriteDockerArchive(t *testing.T) {
	f, root, pi := loadArchiveFixture(t)
	var buf bytes.Buffer
	if err := WriteDockerArchive(&buf, root, "img", pi, "op-images.invalid/agent-test:1.0.0"); err != nil {
		t.Fatal(err)
	}
	names, files := readLoadArchive(t, buf.Bytes())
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
	if len(m) != 1 || !slices.Equal(m[0].RepoTags, []string{"op-images.invalid/agent-test:1.0.0"}) {
		t.Fatalf("manifest.json = %s", files["manifest.json"])
	}
	arm := f.Platforms[1]
	if !resolves(f, files, m[0].Config, arm.ConfigHex) {
		t.Errorf("Config %q does not resolve to the arm64 config", m[0].Config)
	}
	if len(m[0].Layers) != len(arm.LayerHexes) {
		t.Fatalf("Layers = %v, want %d", m[0].Layers, len(arm.LayerHexes))
	}
	for i, l := range m[0].Layers {
		if !resolves(f, files, l, arm.LayerHexes[i]) {
			t.Errorf("layer %d %q does not resolve", i, l)
		}
	}
	if _, ok := files["blobs/sha256/"+arm.ManifestHex]; ok {
		t.Error("the docker-archive carries the OCI manifest blob")
	}
}

func TestWriteOCIArchive(t *testing.T) {
	f, root, pi := loadArchiveFixture(t)
	var buf bytes.Buffer
	if err := WriteOCIArchive(&buf, root, "img", pi, "op-images.invalid/agent-test:1.0.0"); err != nil {
		t.Fatal(err)
	}
	names, files := readLoadArchive(t, buf.Bytes())
	if len(names) < 2 || names[0] != "oci-layout" || names[1] != "index.json" {
		t.Fatalf("members = %v, want oci-layout, index.json first", names)
	}
	if string(files["oci-layout"]) != OCILayoutJSON {
		t.Errorf("oci-layout = %s", files["oci-layout"])
	}
	var idx struct {
		Manifests []Descriptor `json:"manifests"`
	}
	if err := json.Unmarshal(files["index.json"], &idx); err != nil {
		t.Fatal(err)
	}
	arm := f.Platforms[1]
	if len(idx.Manifests) != 1 || idx.Manifests[0].Digest != "sha256:"+arm.ManifestHex ||
		idx.Manifests[0].Platform == nil || idx.Manifests[0].Platform.Architecture != "arm64" ||
		idx.Manifests[0].Annotations[annotationImageName] != "op-images.invalid/agent-test:1.0.0" {
		t.Fatalf("index.json = %s", files["index.json"])
	}
	for _, h := range append([]string{arm.ManifestHex, arm.ConfigHex}, arm.LayerHexes...) {
		if !resolves(f, files, "blobs/sha256/"+h, h) {
			t.Errorf("blob %s missing or wrong", h)
		}
	}
	if _, ok := files["blobs/sha256/"+f.Platforms[0].ConfigHex]; ok {
		t.Error("the archive carries the other platform's config")
	}
}
