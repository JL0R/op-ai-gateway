package ociimage

import (
	"context"
	"op-ai-server-agent/internal/ocipull"
	"op-ai-server-agent/internal/pkgfmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// RegistryHost is the host part of a storage-delivered image reference. It
// never resolves: the agent recognises it and loads the image from its local
// layout instead of pulling.
const RegistryHost = "op-images.invalid"

var (
	imageNameRE   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)
	imageDigestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// ImageRef is the pinned reference of an image package:
// op-images.invalid/<name>@<index digest>.
func ImageRef(name, indexDigest string) string {
	return RegistryHost + "/" + name + "@" + indexDigest
}

// ParseImageRef splits a storage-delivered image reference. It accepts only
// the exact host, a valid image name and a sha256 digest (the gateway's
// ParseImageReference rules).
func ParseImageRef(ref string) (name, indexDigest string, ok bool) {
	rest, found := strings.CutPrefix(ref, RegistryHost+"/")
	if !found {
		return "", "", false
	}
	name, indexDigest, found = strings.Cut(rest, "@")
	if !found || !imageNameRE.MatchString(name) || !pkgfmt.ValidSegment(name) || !imageDigestRE.MatchString(indexDigest) {
		return "", "", false
	}
	return name, indexDigest, true
}

// OpenPlatform opens one platform of a canonical layout below dir. It
// re-hashes the index blob named by dir/index.json, finds platform
// ("linux/amd64" or "linux/arm64") in it and re-hashes that platform's
// manifest, config and layers only. Blobs of other platforms may be absent.
// A platform the index does not list gives image.no_platform; one it lists
// whose blobs are absent gives image.blob_missing.
func OpenPlatform(ctx context.Context, src *os.Root, dir, platform string, lim Limits) (PlatformImage, error) {
	blobDir := filepath.Join(dir, "blobs", "sha256")
	rawTop, err := readSmall(src, filepath.Join(dir, "index.json"), lim)
	if err != nil {
		return PlatformImage{}, err
	}
	top, err := parseDoc(rawTop)
	if err != nil {
		return PlatformImage{}, err
	}
	if len(top.Manifests) != 1 || top.Manifests[0].MediaType != ocipull.MediaTypeOCIIndex {
		return PlatformImage{}, fail(CodeManifestInvalid)
	}
	id := top.Manifests[0]
	ihex, ok := digestHex(id.Digest)
	if !ok {
		return PlatformImage{}, fail(CodeManifestInvalid)
	}
	bs := blobSource{
		strict: true,
		size: func(h string) (int64, bool) {
			info, err := src.Stat(filepath.Join(blobDir, h))
			if err != nil || !info.Mode().IsRegular() {
				return 0, false
			}
			return info.Size(), true
		},
		doc: func(h string) ([]byte, error) {
			b, err := readSmall(src, filepath.Join(blobDir, h), lim)
			if err != nil {
				return nil, err
			}
			if sha256Hex(b) != h {
				return nil, fail(CodeDigestMismatch)
			}
			return b, nil
		},
	}
	size, found := bs.size(ihex)
	if !found {
		return PlatformImage{}, fail(CodeBlobMissing)
	}
	if size != id.Size {
		return PlatformImage{}, fail(CodeManifestInvalid)
	}
	rawIdx, err := bs.doc(ihex)
	if err != nil {
		return PlatformImage{}, err
	}
	idx, err := parseDoc(rawIdx)
	if err != nil {
		return PlatformImage{}, err
	}
	i := slices.IndexFunc(idx.Manifests, func(d rawDescriptor) bool {
		if d.Platform == nil {
			return false
		}
		p, ok := NormalizePlatform(*d.Platform)
		return ok && p.String() == platform
	})
	if i < 0 {
		return PlatformImage{}, fail(CodeNoPlatform)
	}
	pi, ok, err := loadPlatform(idx.Manifests[i], bs, lim)
	if err != nil {
		return PlatformImage{}, err
	}
	if !ok {
		return PlatformImage{}, fail(CodeManifestInvalid)
	}
	// Manifest and config were hashed while loading; the layers are streamed.
	for _, l := range pi.Layers {
		h, _ := digestHex(l.Digest)
		if err := verifyBlob(ctx, src, filepath.Join(blobDir, h), h); err != nil {
			return PlatformImage{}, err
		}
	}
	return pi, nil
}
