// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package ociimage

import (
	"archive/tar"
	"encoding/json"
	"io"
	"op-ai-server-agent/internal/ocipull"
	"os"
	"path/filepath"
	"strings"
)

// annotationImageName is the OCI index annotation the containerd image
// store tags a loaded image with.
const annotationImageName = "io.containerd.image.name"

// WriteDockerArchive writes the docker-archive of pi, the format docker
// save writes and docker load reads on the classic image store (which
// refuses a plain OCI layout): manifest.json naming the config, tag and the
// layers in manifest order by their blob paths, then those blobs from the
// layout dir below src. The caller opened pi with OpenPlatform, which
// verified content and size; each blob is copied at exactly the size its
// descriptor names.
func WriteDockerArchive(w io.Writer, src *os.Root, dir string, pi PlatformImage, tag string) error {
	layers := make([]string, len(pi.Layers))
	for i, l := range pi.Layers {
		layers[i] = archiveBlobPath(l.Digest)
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
	if err := writeArchiveFile(tw, "manifest.json", manifest); err != nil {
		return err
	}
	if err := writeArchiveBlobs(tw, src, dir, archiveBlobsOf(pi)); err != nil {
		return err
	}
	return tw.Close()
}

// WriteOCIArchive writes pi as an OCI layout tar for the containerd image
// store: oci-layout, an index.json that lists only the platform's manifest,
// annotated with tag, and the manifest, config and layer blobs from the
// layout dir below src (see WriteDockerArchive).
func WriteOCIArchive(w io.Writer, src *os.Root, dir string, pi PlatformImage, tag string) error {
	platform := pi.Platform
	index, err := json.Marshal(struct {
		SchemaVersion int          `json:"schemaVersion"`
		MediaType     string       `json:"mediaType"`
		Manifests     []Descriptor `json:"manifests"`
	}{SchemaVersion: 2, MediaType: ocipull.MediaTypeOCIIndex, Manifests: []Descriptor{{
		MediaType: pi.Manifest.MediaType, Digest: pi.Manifest.Digest, Size: pi.Manifest.Size,
		Platform: &platform, Annotations: map[string]string{annotationImageName: tag},
	}}})
	if err != nil {
		return err
	}
	tw := tar.NewWriter(w)
	if err := writeArchiveFile(tw, layoutMarkerFile, []byte(OCILayoutJSON)); err != nil {
		return err
	}
	if err := writeArchiveFile(tw, layoutIndexFile, index); err != nil {
		return err
	}
	if err := writeArchiveBlobs(tw, src, dir, append([]Descriptor{pi.Manifest}, archiveBlobsOf(pi)...)); err != nil {
		return err
	}
	return tw.Close()
}

// archiveBlobsOf is the config and layer blobs of pi, each once, config
// first and layers in manifest order.
func archiveBlobsOf(pi PlatformImage) []Descriptor {
	out := []Descriptor{pi.Config}
	seen := map[string]bool{pi.Config.Digest: true}
	for _, l := range pi.Layers {
		if !seen[l.Digest] {
			seen[l.Digest] = true
			out = append(out, l)
		}
	}
	return out
}

// archiveBlobPath is a digest's path in an archive and below a layout dir.
func archiveBlobPath(digest string) string {
	return "blobs/sha256/" + strings.TrimPrefix(digest, ocipull.DigestPrefix)
}

func writeArchiveFile(tw *tar.Writer, name string, data []byte) error {
	if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(data))}); err != nil {
		return err
	}
	_, err := tw.Write(data)
	return err
}

// writeArchiveBlobs writes the blobs/ and blobs/sha256/ directories and
// each blob of ds from the layout dir below src.
func writeArchiveBlobs(tw *tar.Writer, src *os.Root, dir string, ds []Descriptor) error {
	for _, d := range []string{"blobs/", "blobs/sha256/"} {
		if err := tw.WriteHeader(&tar.Header{Name: d, Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
			return err
		}
	}
	for _, d := range ds {
		if err := writeArchiveBlob(tw, src, dir, d); err != nil {
			return err
		}
	}
	return nil
}

func writeArchiveBlob(tw *tar.Writer, src *os.Root, dir string, d Descriptor) error {
	name := archiveBlobPath(d.Digest)
	f, err := src.Open(filepath.Join(dir, filepath.FromSlash(name)))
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
