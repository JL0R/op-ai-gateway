package ociimage

import (
	"bytes"
	"context"
	"errors"
	"op-ai-server-agent/internal/ociimage/ocitest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const testIndexDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestParseImageRef(t *testing.T) {
	cases := []struct {
		name, ref string
		ok        bool
	}{
		{"valid", "op-images.invalid/agent-codex@" + testIndexDigest, true},
		{"upper host", "OP-IMAGES.INVALID/agent-codex@" + testIndexDigest, false},
		{"tag", "op-images.invalid/agent-codex:latest", false},
		{"other host", "docker.io/x@" + testIndexDigest, false},
		{"upper name", "op-images.invalid/Agent@" + testIndexDigest, false},
		{"nested name", "op-images.invalid/a/b@" + testIndexDigest, false},
		{"short digest", "op-images.invalid/agent@sha256:abcd", false},
		{"upper digest", "op-images.invalid/agent@sha256:" + strings.Repeat("AB", 32), false},
		{"empty", "", false},
		{"reserved name", "op-images.invalid/con@" + testIndexDigest, false},
		{"trailing dot", "op-images.invalid/a.@" + testIndexDigest, false},
		{"long name", "op-images.invalid/" + strings.Repeat("a", 64) + "@" + testIndexDigest, false},
	}
	for _, c := range cases {
		name, digest, ok := ParseImageRef(c.ref)
		if ok != c.ok {
			t.Errorf("%s: ok = %v, want %v", c.name, ok, c.ok)
		}
		if ok && (name != "agent-codex" || digest != testIndexDigest) {
			t.Errorf("%s: got %q %q", c.name, name, digest)
		}
	}
	ref := ImageRef("my.tool_1", testIndexDigest)
	if name, digest, ok := ParseImageRef(ref); !ok || name != "my.tool_1" || digest != testIndexDigest {
		t.Fatalf("round trip of %q = %q %q %v", ref, name, digest, ok)
	}
}

func TestParseManifestBlobs(t *testing.T) {
	f := ocitest.Image(t, "linux/amd64")
	p := f.Platforms[0]
	cfg, layers, err := ParseManifestBlobs(p.ManifestData, DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Digest != "sha256:"+p.ConfigHex || len(layers) != 1 || layers[0].Digest != "sha256:"+p.LayerHex {
		t.Fatalf("cfg %+v layers %+v", cfg, layers)
	}
	if cfg.Size != int64(len(f.Blobs[p.ConfigHex])) || layers[0].Size != int64(len(f.Blobs[p.LayerHex])) {
		t.Fatalf("sizes: cfg %+v layers %+v", cfg, layers)
	}

	foreign := f.WithManifest(0, func(m map[string]any) {
		l := m["layers"].([]any)[0].(map[string]any)
		l["urls"] = []string{"https://example.invalid/x"}
	})
	if _, _, err := ParseManifestBlobs(foreign.Platforms[0].ManifestData, DefaultLimits); !hasCode(err, CodeForeignLayer) {
		t.Errorf("foreign layer: %v", err)
	}
	odd := f.WithManifest(0, func(m map[string]any) {
		m["layers"].([]any)[0].(map[string]any)["mediaType"] = "application/x-unknown"
	})
	if _, _, err := ParseManifestBlobs(odd.Platforms[0].ManifestData, DefaultLimits); !hasCode(err, CodeMediaType) {
		t.Errorf("layer media type: %v", err)
	}
	if _, _, err := ParseManifestBlobs([]byte("{"), DefaultLimits); !hasCode(err, CodeManifestInvalid) {
		t.Errorf("garbage: %v", err)
	}
}

func hasCode(err error, code string) bool {
	var ie *ImageError
	return errors.As(err, &ie) && ie.Code == code
}

func TestOpenPlatformPartialLayout(t *testing.T) {
	f := ocitest.Image(t, "linux/amd64", "linux/arm64")
	root := newRoot(t)
	img, err := ReadArchive(context.Background(), bytes.NewReader(f.BuildxTar()), root, "img", DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	arm := f.Platforms[1]
	for _, h := range []string{arm.ManifestHex, arm.ConfigHex, arm.LayerHex} {
		if err := root.Remove(filepath.Join("img", "blobs", "sha256", h)); err != nil {
			t.Fatal(err)
		}
	}
	got, err := OpenPlatform(context.Background(), root, "img", "linux/amd64", DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	want := img.Platforms[0]
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if _, err := OpenPlatform(context.Background(), root, "img", "linux/arm64", DefaultLimits); !hasCode(err, CodeBlobMissing) {
		t.Errorf("arm64: %v", err)
	}
	if _, err := OpenPlatform(context.Background(), root, "img", "linux/s390x", DefaultLimits); !hasCode(err, CodeNoPlatform) {
		t.Errorf("unknown platform: %v", err)
	}

	layer := filepath.Join("img", "blobs", "sha256", f.Platforms[0].LayerHex)
	data, err := root.ReadFile(layer)
	if err != nil {
		t.Fatal(err)
	}
	data[0] ^= 0xff
	if err := os.WriteFile(filepath.Join(root.Name(), layer), data, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenPlatform(context.Background(), root, "img", "linux/amd64", DefaultLimits); !hasCode(err, CodeDigestMismatch) {
		t.Errorf("flipped byte: %v", err)
	}
}
