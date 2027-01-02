// Package ociimage holds the OCI image types, the platform rules and the
// canonical index used by workload images stored as storage packages.
package ociimage

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"op-ai-server-agent/internal/ocipull"
	"slices"
	"strings"
)

// Error codes of an ImageError.
const (
	CodeArchiveCorrupt    = "image.archive_corrupt"
	CodeUnexpectedEntry   = "image.unexpected_entry"
	CodeDigestMismatch    = "image.digest_mismatch"
	CodeBlobMissing       = "image.blob_missing"
	CodeMediaType         = "image.media_type"
	CodeManifestInvalid   = "image.manifest_invalid"
	CodeForeignLayer      = "image.foreign_layer"
	CodeNoPlatform        = "image.no_platform"
	CodePlatformDuplicate = "image.platform_duplicate"
	CodeTooManyBlobs      = "image.too_many_blobs"
	CodeTooLarge          = "image.too_large"
)

// OCILayoutJSON is the content of the oci-layout file.
const OCILayoutJSON = `{"imageLayoutVersion":"1.0.0"}`

// ImageError carries a stable code and never a request value, path or
// registry text.
type ImageError struct{ Code string }

func (e *ImageError) Error() string { return e.Code }

// Limits bound what an image archive may contain.
type Limits struct {
	MaxBlobs      int
	MaxTotalBytes int64
	MaxDocBytes   int64
}

// DefaultLimits are the limits applied to every image archive.
var DefaultLimits = Limits{MaxBlobs: 512, MaxTotalBytes: 64 << 30, MaxDocBytes: 4 << 20}

// Platform names an OS and architecture.
type Platform struct {
	OS           string `json:"os"`
	Architecture string `json:"architecture"`
	Variant      string `json:"variant,omitempty"`
}

// String renders the platform as os/architecture.
func (p Platform) String() string { return p.OS + "/" + p.Architecture }

// NormalizePlatform accepts linux/amd64 and linux/arm64 only; an arm64
// variant of "" or "v8" becomes "".
func NormalizePlatform(p Platform) (Platform, bool) {
	if p.OS != "linux" {
		return Platform{}, false
	}
	switch p.Architecture {
	case "amd64":
		if p.Variant != "" {
			return Platform{}, false
		}
		return Platform{OS: "linux", Architecture: "amd64"}, true
	case "arm64":
		if p.Variant != "" && p.Variant != "v8" {
			return Platform{}, false
		}
		return Platform{OS: "linux", Architecture: "arm64"}, true
	}
	return Platform{}, false
}

// Descriptor is an OCI content descriptor.
type Descriptor struct {
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	Platform    *Platform         `json:"platform,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

// PlatformImage is one platform's manifest, config and layers.
type PlatformImage struct {
	Platform Platform
	Manifest Descriptor
	Config   Descriptor
	Layers   []Descriptor
	Labels   map[string]string
	Created  string
}

// Bytes is the summed size of the manifest, config and layers.
func (p PlatformImage) Bytes() int64 {
	n := p.Manifest.Size + p.Config.Size
	for _, l := range p.Layers {
		n += l.Size
	}
	return n
}

// Image is a validated image: its index and its platforms sorted by
// Platform.String().
type Image struct {
	IndexDigest string
	IndexSize   int64
	Platforms   []PlatformImage
}

type indexDoc struct {
	SchemaVersion int          `json:"schemaVersion"`
	MediaType     string       `json:"mediaType"`
	Manifests     []Descriptor `json:"manifests"`
}

func marshal(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil { // structs of strings and ints cannot fail
		panic(err)
	}
	return b
}

// CanonicalIndex serialises the platforms as an OCI index, sorted by platform
// string, and returns the bytes with their sha256 digest. It normalises each
// platform itself, so one image has one digest whatever the caller passed,
// and it is byte-stable.
func CanonicalIndex(ps []PlatformImage) ([]byte, string) {
	sorted := slices.Clone(ps)
	for i := range sorted {
		if n, ok := NormalizePlatform(sorted[i].Platform); ok {
			sorted[i].Platform = n
		}
	}
	slices.SortStableFunc(sorted, func(a, b PlatformImage) int {
		return strings.Compare(a.Platform.String(), b.Platform.String())
	})
	doc := indexDoc{SchemaVersion: 2, MediaType: ocipull.MediaTypeOCIIndex, Manifests: make([]Descriptor, 0, len(sorted))}
	for _, p := range sorted {
		pl := p.Platform
		doc.Manifests = append(doc.Manifests, Descriptor{
			MediaType: p.Manifest.MediaType, Digest: p.Manifest.Digest, Size: p.Manifest.Size, Platform: &pl,
		})
	}
	raw := marshal(doc)
	sum := sha256.Sum256(raw)
	return raw, ocipull.DigestPrefix + hex.EncodeToString(sum[:])
}

// LayoutIndexJSON is the index.json of an OCI layout that points at the image
// index.
func LayoutIndexJSON(indexDigest string, indexSize int64) []byte {
	return marshal(indexDoc{SchemaVersion: 2, MediaType: ocipull.MediaTypeOCIIndex, Manifests: []Descriptor{{
		MediaType: ocipull.MediaTypeOCIIndex, Digest: indexDigest, Size: indexSize,
	}}})
}
