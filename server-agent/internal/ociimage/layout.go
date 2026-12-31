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
	// index.json -> exactly one OCI index.
	rawTop, err := readSmall(src, filepath.Join(dir, "index.json"), lim)
	if err != nil {
		return Image{}, err
	}
	top, err := parseDoc(rawTop)
	if err != nil {
		return Image{}, err
	}
	if len(top.Manifests) != 1 || top.Manifests[0].MediaType != ocipull.MediaTypeOCIIndex {
		return Image{}, fail(CodeManifestInvalid)
	}
	id := top.Manifests[0]
	ihex, ok := digestHex(id.Digest)
	if !ok {
		return Image{}, fail(CodeManifestInvalid)
	}
	sizes := map[string]int64{}
	entries, err := fs.ReadDir(src.FS(), blobDir)
	if err != nil {
		return Image{}, fail(CodeManifestInvalid)
	}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || !e.Type().IsRegular() || !isHex(e.Name()) {
			return Image{}, fail(CodeUnexpectedEntry)
		}
		sizes[e.Name()] = info.Size()
	}
	verified := map[string]bool{}
	bs := blobSource{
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
	if size, found := sizes[ihex]; !found {
		return Image{}, fail(CodeBlobMissing)
	} else if size != id.Size {
		return Image{}, fail(CodeManifestInvalid)
	}
	rawIdx, err := bs.doc(ihex)
	if err != nil {
		return Image{}, err
	}
	idx, err := parseDoc(rawIdx)
	if err != nil {
		return Image{}, err
	}
	var platforms []PlatformImage
	for _, d := range idx.Manifests {
		if d.Platform == nil {
			return Image{}, fail(CodeManifestInvalid)
		}
		pi, ok, err := loadPlatform(d, bs, lim)
		if err != nil {
			return Image{}, err
		}
		if !ok {
			return Image{}, fail(CodeManifestInvalid)
		}
		if slices.ContainsFunc(platforms, func(p PlatformImage) bool { return p.Platform == pi.Platform }) {
			return Image{}, fail(CodePlatformDuplicate)
		}
		platforms = append(platforms, pi)
	}
	if len(platforms) == 0 {
		return Image{}, fail(CodeNoPlatform)
	}
	if !slices.IsSortedFunc(platforms, func(a, b PlatformImage) int { return strings.Compare(a.Platform.String(), b.Platform.String()) }) {
		return Image{}, fail(CodeManifestInvalid)
	}
	if raw, digest := CanonicalIndex(platforms); digest != id.Digest || string(raw) != string(rawIdx) {
		return Image{}, fail(CodeManifestInvalid)
	}
	keep := map[string]bool{ihex: true}
	for _, p := range platforms {
		for _, h := range p.blobHexes() {
			keep[h] = true
		}
	}
	for h := range sizes {
		if !keep[h] {
			return Image{}, fail(CodeUnexpectedEntry)
		}
	}
	for h := range keep {
		if verified[h] {
			continue
		}
		if err := verifyBlob(ctx, src, filepath.Join(blobDir, h), h); err != nil {
			return Image{}, err
		}
	}
	return Image{IndexDigest: id.Digest, IndexSize: id.Size, Platforms: platforms}, nil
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
	if !slices.Equal(names, []string{"blobs", "index.json", "oci-layout"}) {
		if slices.ContainsFunc(names, func(n string) bool { return n != "blobs" && n != "index.json" && n != "oci-layout" }) {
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
	b, err := src.ReadFile(filepath.Join(dir, "oci-layout"))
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
