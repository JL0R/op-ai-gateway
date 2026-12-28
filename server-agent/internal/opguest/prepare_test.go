// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package opguest

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"op-ai-server-agent/internal/vmproto"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// putBlob stores data under blobDir the way the agent's blob cache lays it
// out (sha256/<hex>) and returns its digest.
func putBlob(t *testing.T, blobDir string, data []byte) string {
	t.Helper()
	sum := sha256.Sum256(data)
	h := hex.EncodeToString(sum[:])
	if err := os.MkdirAll(filepath.Join(blobDir, "sha256"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blobDir, "sha256", h), data, 0o444); err != nil {
		t.Fatal(err)
	}
	return "sha256:" + h
}

func gzipOf(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestPrepareWritesConfig(t *testing.T) {
	blobDir := t.TempDir()
	root := t.TempDir()
	layer1 := putBlob(t, blobDir, gzipOf(t, tarOf(t,
		fileEnt("bin/app", "12345", 0o755),
		fileEnt("etc/gone", "removed by layer 2", 0o644),
		symlinkEnt(".op", "/etc"), // an image cannot redirect the config
	)))
	layer2 := putBlob(t, blobDir, tarOf(t,
		fileEnt("etc/.wh.gone", "", 0o644),
		hardlinkEnt("bin/app2", "bin/app"),
		symlinkEnt("bin/a", "app"),
	))
	cfg := json.RawMessage(`{"Env":["A=1"],"Cmd":["/bin/app"]}`)

	used, err := Prepare(root, blobDir, []vmproto.PrepLayer{
		{Digest: layer1, MediaType: mediaTypeOCILayerGzip},
		{Digest: layer2, MediaType: mediaTypeOCILayer},
	}, cfg, &fakeFS{})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}

	cfgPath := filepath.Join(root, ".op", "config.json")
	if got := readFile(t, cfgPath); got != string(cfg) {
		t.Errorf("config.json = %q, want %q", got, cfg)
	}
	assertMode(t, cfgPath, 0o644)
	assertMode(t, filepath.Join(root, ".op"), os.ModeDir|0o755)
	assertAbsent(t, filepath.Join(root, "etc/gone"))
	assertAbsent(t, filepath.Join(root, "etc/config.json"))
	// bin/app counted once despite its hard link, the symlink by its target.
	if want := int64(len("12345") + len("app") + len(cfg)); used != want {
		t.Errorf("bytes used = %d, want %d", used, want)
	}
}

func TestPrepareRejectsBadLayers(t *testing.T) {
	blobDir := t.TempDir()
	good := putBlob(t, blobDir, tarOf(t, fileEnt("a", "a", 0o644)))
	cases := map[string]vmproto.PrepLayer{
		"not sha256":   {Digest: "md5:" + strings.Repeat("a", 32), MediaType: mediaTypeOCILayer},
		"traversal":    {Digest: "sha256:../../etc/passwd", MediaType: mediaTypeOCILayer},
		"short hex":    {Digest: "sha256:abc", MediaType: mediaTypeOCILayer},
		"missing blob": {Digest: "sha256:" + strings.Repeat("0", 64), MediaType: mediaTypeOCILayer},
		"media type":   {Digest: good, MediaType: "application/octet-stream"},
	}
	for name, l := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Prepare(t.TempDir(), blobDir, []vmproto.PrepLayer{l}, json.RawMessage(`{}`), &fakeFS{}); err == nil {
				t.Error("Prepare accepted the layer")
			}
		})
	}
}
