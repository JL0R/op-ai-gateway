package ociimage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"op-ai-server-agent/internal/ocipull"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// errLayoutRead hides the path and the OS text of a failed layout read.
var errLayoutRead = errors.New("ociimage: layout read failed")

// OpenLayout re-reads and fully verifies a canonical layout written by
// ReadArchive: every blob is re-hashed and the structure is re-checked,
// including that nothing else lies in the layout.
func OpenLayout(ctx context.Context, src *os.Root, dir string, lim Limits) (Image, error) {
	blobDir := filepath.Join(dir, "blobs", "sha256")
	if err := checkLayoutFiles(src, dir); err != nil {
		return Image{}, err
	}
	id, ihex, err := readTopIndex(src, dir, lim)
	if err != nil {
		return Image{}, err
	}
	sizes, err := layoutBlobSizes(src, blobDir)
	if err != nil {
		return Image{}, err
	}
	verified := map[string]bool{}
	bs := layoutBlobSource(src, blobDir, sizes, lim, verified)
	rawIdx, idx, err := readIndexBlob(bs, id, ihex)
	if err != nil {
		return Image{}, err
	}
	platforms, err := layoutPlatforms(idx, bs, lim)
	if err != nil {
		return Image{}, err
	}
	if raw, digest := CanonicalIndex(platforms); digest != id.Digest || string(raw) != string(rawIdx) {
		return Image{}, fail(CodeManifestInvalid)
	}
	if err := verifyLayoutBlobs(ctx, src, blobDir, ihex, platforms, sizes, verified); err != nil {
		return Image{}, err
	}
	return Image{IndexDigest: id.Digest, IndexSize: id.Size, Platforms: platforms}, nil
}

// verifyLayoutBlobs checks that the layout holds no blob but the index blob
// ihex and those of platforms, and hashes each of them that is not verified
// yet.
func verifyLayoutBlobs(ctx context.Context, src *os.Root, blobDir, ihex string, platforms []PlatformImage, sizes map[string]int64, verified map[string]bool) error {
	keep := map[string]bool{ihex: true}
	for _, p := range platforms {
		for _, h := range p.blobHexes() {
			keep[h] = true
		}
	}
	for h := range sizes {
		if !keep[h] {
			return fail(CodeUnexpectedEntry)
		}
	}
	for h := range keep {
		if verified[h] {
			continue
		}
		if err := verifyBlob(ctx, src, filepath.Join(blobDir, h), h); err != nil {
			return err
		}
	}
	return nil
}

// readTopIndex reads the layout's index.json, which must list exactly one
// OCI index: its descriptor and the hex of its digest.
func readTopIndex(src *os.Root, dir string, lim Limits) (id rawDescriptor, ihex string, err error) {
	rawTop, err := readSmall(src, filepath.Join(dir, layoutIndexFile), lim)
	if err != nil {
		return rawDescriptor{}, "", err
	}
	top, err := parseDoc(rawTop)
	if err != nil {
		return rawDescriptor{}, "", err
	}
	if len(top.Manifests) != 1 || top.Manifests[0].MediaType != ocipull.MediaTypeOCIIndex {
		return rawDescriptor{}, "", fail(CodeManifestInvalid)
	}
	id = top.Manifests[0]
	ihex, ok := digestHex(id.Digest)
	if !ok {
		return rawDescriptor{}, "", fail(CodeManifestInvalid)
	}
	return id, ihex, nil
}

// readIndexBlob reads the index blob ihex that the layout's index.json
// names as id, checking its size and hash, and parses it.
func readIndexBlob(bs blobSource, id rawDescriptor, ihex string) ([]byte, rawDoc, error) {
	size, found := bs.size(ihex)
	if !found {
		return nil, rawDoc{}, fail(CodeBlobMissing)
	}
	if size != id.Size {
		return nil, rawDoc{}, fail(CodeManifestInvalid)
	}
	rawIdx, err := bs.doc(ihex)
	if err != nil {
		return nil, rawDoc{}, err
	}
	idx, err := parseDoc(rawIdx)
	if err != nil {
		return nil, rawDoc{}, err
	}
	return rawIdx, idx, nil
}

// layoutBlobSizes lists the blobs of a layout by hex with their sizes; every
// entry must be a regular file named by a sha256 hex.
func layoutBlobSizes(src *os.Root, blobDir string) (map[string]int64, error) {
	entries, err := fs.ReadDir(src.FS(), blobDir)
	if err != nil {
		return nil, fail(CodeManifestInvalid)
	}
	sizes := map[string]int64{}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || !e.Type().IsRegular() || !isHex(e.Name()) {
			return nil, fail(CodeUnexpectedEntry)
		}
		sizes[e.Name()] = info.Size()
	}
	return sizes, nil
}

// layoutBlobSource is the strict blob source of a layout whose blobs have
// sizes; a document it reads is hashed and noted in verified.
func layoutBlobSource(src *os.Root, blobDir string, sizes map[string]int64, lim Limits, verified map[string]bool) blobSource {
	return blobSource{
		size:   func(h string) (int64, bool) { s, ok := sizes[h]; return s, ok },
		strict: true,
		doc: func(h string) ([]byte, error) {
			if sizes[h] > lim.MaxDocBytes {
				return nil, fail(CodeTooLarge)
			}
			b, err := readSmall(src, filepath.Join(blobDir, h), lim)
			if err != nil {
				return nil, err
			}
			if sha256Hex(b) != h {
				return nil, fail(CodeDigestMismatch)
			}
			verified[h] = true
			return b, nil
		},
	}
}

// layoutPlatforms loads the platforms the layout's index lists: each one has
// a platform and is kept, none repeats, and they are sorted by platform.
func layoutPlatforms(idx rawDoc, bs blobSource, lim Limits) ([]PlatformImage, error) {
	var platforms []PlatformImage
	for _, d := range idx.Manifests {
		if d.Platform == nil {
			return nil, fail(CodeManifestInvalid)
		}
		pi, ok, err := loadPlatform(d, bs, lim)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fail(CodeManifestInvalid)
		}
		if slices.ContainsFunc(platforms, func(p PlatformImage) bool { return p.Platform == pi.Platform }) {
			return nil, fail(CodePlatformDuplicate)
		}
		platforms = append(platforms, pi)
	}
	if len(platforms) == 0 {
		return nil, fail(CodeNoPlatform)
	}
	if !slices.IsSortedFunc(platforms, func(a, b PlatformImage) int { return strings.Compare(a.Platform.String(), b.Platform.String()) }) {
		return nil, fail(CodeManifestInvalid)
	}
	return platforms, nil
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// checkLayoutFiles checks the top level of a layout: oci-layout with its
// version, index.json and the blobs directory, nothing else.
func checkLayoutFiles(src *os.Root, dir string) error {
	entries, err := fs.ReadDir(src.FS(), dir)
	if err != nil {
		return fail(CodeManifestInvalid)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{"blobs", layoutIndexFile, layoutMarkerFile}) {
		if slices.ContainsFunc(names, func(n string) bool { return n != "blobs" && n != layoutIndexFile && n != layoutMarkerFile }) {
			return fail(CodeUnexpectedEntry)
		}
		return fail(CodeManifestInvalid)
	}
	blobs, err := fs.ReadDir(src.FS(), filepath.Join(dir, "blobs"))
	if err != nil {
		return fail(CodeManifestInvalid)
	}
	if len(blobs) != 1 || blobs[0].Name() != "sha256" || !blobs[0].IsDir() {
		return fail(CodeUnexpectedEntry)
	}
	b, err := src.ReadFile(filepath.Join(dir, layoutMarkerFile))
	if err != nil || string(b) != OCILayoutJSON {
		return fail(CodeManifestInvalid)
	}
	return nil
}

func readSmall(src *os.Root, name string, lim Limits) ([]byte, error) {
	f, err := src.Open(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fail(CodeBlobMissing)
		}
		return nil, errLayoutRead
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, lim.MaxDocBytes+1))
	if err != nil {
		return nil, errLayoutRead
	}
	if int64(len(b)) > lim.MaxDocBytes {
		return nil, fail(CodeTooLarge)
	}
	return b, nil
}

func verifyBlob(ctx context.Context, src *os.Root, name, h string) error {
	f, err := src.Open(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fail(CodeBlobMissing)
		}
		return errLayoutRead
	}
	defer f.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, ctxReader{ctx, f}); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errLayoutRead
	}
	if hex.EncodeToString(sum.Sum(nil)) != h {
		return fail(CodeDigestMismatch)
	}
	return nil
}
