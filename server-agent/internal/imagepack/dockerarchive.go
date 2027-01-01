// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package imagepack

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"io"
	"op-ai-server-agent/internal/ociimage"
	"os"
	"strings"
)

var errArchiveInput = errors.New("imagepack: invalid docker-archive input")

// WriteDockerArchive writes one platform of the canonical layout in dir to
// w as a docker-archive, the format docker save writes and docker load
// reads on the classic image store (which refuses a plain OCI layout):
// manifest.json naming the config, tag and the layers in manifest order by
// their blob paths, then those blobs. OpenPlatform re-hashes the platform's
// blobs first. The agent's import writes the same format
// (wlrt/images.writeDockerArchive); this copy serves the CI's docker load of
// a packed image.
func WriteDockerArchive(ctx context.Context, dir, platform, tag string, w io.Writer) error {
	p, ok := parsePlatform(platform)
	if !ok || tag == "" {
		return errArchiveInput
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	pi, err := ociimage.OpenPlatform(ctx, root, ".", p.String(), ociimage.DefaultLimits)
	if err != nil {
		return err
	}
	blobs := []ociimage.Descriptor{pi.Config}
	seen := map[string]bool{pi.Config.Digest: true}
	layers := make([]string, len(pi.Layers))
	for i, l := range pi.Layers {
		layers[i] = archiveBlobPath(l.Digest)
		if !seen[l.Digest] {
			seen[l.Digest] = true
			blobs = append(blobs, l)
		}
	}
	manifest, err := json.Marshal([]struct {
		Config   string
		RepoTags []string
		Layers   []string
	}{{Config: archiveBlobPath(pi.Config.Digest), RepoTags: []string{tag}, Layers: layers}})
	if err != nil {
		return err
	}
	tw := tar.NewWriter(w)
	if err := tw.WriteHeader(&tar.Header{Name: "manifest.json", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(manifest))}); err != nil {
		return err
	}
	if _, err := tw.Write(manifest); err != nil {
		return err
	}
	for _, d := range []string{"blobs/", "blobs/sha256/"} {
		if err := tw.WriteHeader(&tar.Header{Name: d, Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
			return err
		}
	}
	for _, b := range blobs {
		if err := copyBlob(ctx, tw, root, b); err != nil {
			return err
		}
	}
	return tw.Close()
}

// archiveBlobPath is a digest's path in the archive and below the layout.
func archiveBlobPath(digest string) string {
	return "blobs/sha256/" + strings.TrimPrefix(digest, "sha256:")
}

// copyBlob writes one blob of the layout below root, exactly the size its
// descriptor names.
func copyBlob(ctx context.Context, tw *tar.Writer, root *os.Root, d ociimage.Descriptor) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	name := archiveBlobPath(d.Digest)
	f, err := root.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: d.Size}); err != nil {
		return err
	}
	_, err = io.CopyN(tw, f, d.Size)
	return err
}
