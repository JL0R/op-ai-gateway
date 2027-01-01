// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"encoding/json"
	"regexp"
	"strings"
	"time"
)

// ImageRegistryHost is the host part of a storage-delivered image reference.
// It never resolves: the agent recognises the host and loads the image from
// its local store instead of pulling.
const ImageRegistryHost = "op-images.invalid"

// Origins of an image package (StorageImageMeta.Origin).
const (
	StorageImageOriginUpload         = "upload"
	StorageImageOriginReferenceBuild = "reference_build"
)

var (
	imageNameRE   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)
	imageDigestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// ValidImageName reports whether name is an image package name: lower-case
// letters, digits, '.', '_' and '-', starting with a letter or digit, at most
// 63 characters, and a valid storage segment.
func ValidImageName(name string) bool {
	return imageNameRE.MatchString(name) && ValidStorageSegment(name)
}

// ImageReference is the pinned reference of an image package:
// op-images.invalid/<name>@<index digest>.
func ImageReference(name, indexDigest string) string {
	return ImageRegistryHost + "/" + name + "@" + indexDigest
}

// ParseImageReference splits a storage-delivered image reference. It accepts
// only the exact host, a valid name and a sha256 digest.
func ParseImageReference(ref string) (name, indexDigest string, ok bool) {
	rest, found := strings.CutPrefix(ref, ImageRegistryHost+"/")
	if !found {
		return "", "", false
	}
	name, indexDigest, found = strings.Cut(rest, "@")
	if !found || !ValidImageName(name) || !imageDigestRE.MatchString(indexDigest) {
		return "", "", false
	}
	return name, indexDigest, true
}

// StorageImageMeta is the metadata of an image package (StoragePackage.ImageJSON).
type StorageImageMeta struct {
	IndexDigest string                 `json:"index_digest"`
	IndexSize   int64                  `json:"index_size"`
	Platforms   []StorageImagePlatform `json:"platforms"`
	// VersionLabel is the org.opencontainers.image.version config label of the
	// first platform.
	VersionLabel string `json:"version_label,omitempty"`
	// Origin is "upload" or "reference_build".
	Origin string `json:"origin"`
	// BuiltAt and GitRevision are set for a reference build only.
	BuiltAt     *time.Time `json:"built_at,omitempty"`
	GitRevision string     `json:"git_revision,omitempty"`
}

// StorageImagePlatform is one platform variant of an image package.
type StorageImagePlatform struct {
	Platform       string `json:"platform"`
	ManifestDigest string `json:"manifest_digest"`
	ConfigDigest   string `json:"config_digest"`
	Bytes          int64  `json:"bytes"`
	Layers         int    `json:"layers"`
	// Labels are the config's labels.
	Labels  map[string]string `json:"labels,omitempty"`
	Created string            `json:"created,omitempty"`
}

// ParseStorageImageMeta decodes an ImageJSON; ok is false for an empty or
// malformed document or one without an index digest.
func ParseStorageImageMeta(raw string) (StorageImageMeta, bool) {
	if raw == "" {
		return StorageImageMeta{}, false
	}
	var m StorageImageMeta
	if err := json.Unmarshal([]byte(raw), &m); err != nil || !imageDigestRE.MatchString(m.IndexDigest) {
		return StorageImageMeta{}, false
	}
	return m, true
}
