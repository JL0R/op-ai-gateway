package ociimage

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"op-ai-server-agent/internal/ocipull"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	annotationReferenceType = "vnd.docker.reference.type"
	attestationManifest     = "attestation-manifest"
)

var layerTypes = []string{
	ocipull.MediaTypeOCILayer, ocipull.MediaTypeOCILayerGzip, ocipull.MediaTypeOCILayerZstd, ocipull.MediaTypeDockerLayerGzip,
}

func fail(code string) error { return &ImageError{Code: code} }

// errLayoutWrite hides the path and the OS text of a failed layout write.
var errLayoutWrite = errors.New("ociimage: layout write failed")

// rawDescriptor is a descriptor as found in documents of an archive.
type rawDescriptor struct {
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	URLs        []string          `json:"urls"`
	Platform    *Platform         `json:"platform"`
	Annotations map[string]string `json:"annotations"`
}

// rawDoc is the union of an index and a manifest.
type rawDoc struct {
	SchemaVersion int             `json:"schemaVersion"`
	Manifests     []rawDescriptor `json:"manifests"`
	Config        rawDescriptor   `json:"config"`
	Layers        []rawDescriptor `json:"layers"`
}

type rawConfig struct {
	Platform
	Created string `json:"created"`
	Config  struct {
		Labels map[string]string `json:"Labels"`
	} `json:"config"`
}

func isIndex(mt string) bool {
	return mt == ocipull.MediaTypeOCIIndex || mt == ocipull.MediaTypeDockerManifestList
}

func isManifest(mt string) bool {
	return mt == ocipull.MediaTypeOCIManifest || mt == ocipull.MediaTypeDockerManifest
}

func isHex(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// digestHex returns the hex of a sha256 digest.
func digestHex(d string) (string, bool) {
	h, ok := strings.CutPrefix(d, ocipull.DigestPrefix)
	return h, ok && isHex(h)
}

func parseDoc(raw []byte) (rawDoc, error) {
	var d rawDoc
	if err := json.Unmarshal(raw, &d); err != nil {
		return rawDoc{}, fail(CodeManifestInvalid)
	}
	return d, nil
}

// checkManifest applies the rules of ocipull.checkManifest to a platform
// manifest: config and layer media types, sha256 digests, sizes and no
// external URLs.
func checkManifest(m rawDoc, lim Limits) error {
	if m.SchemaVersion != 2 {
		return fail(CodeManifestInvalid)
	}
	c := m.Config
	if c.MediaType != ocipull.MediaTypeOCIConfig && c.MediaType != ocipull.MediaTypeDockerConfig {
		return fail(CodeMediaType)
	}
	if len(c.URLs) > 0 {
		return fail(CodeForeignLayer)
	}
	if _, ok := digestHex(c.Digest); !ok {
		return fail(CodeManifestInvalid)
	}
	if c.Size < 0 {
		return fail(CodeManifestInvalid)
	}
	if c.Size > lim.MaxDocBytes {
		return fail(CodeTooLarge)
	}
	for _, l := range m.Layers {
		if len(l.URLs) > 0 {
			return fail(CodeForeignLayer)
		}
		if !slices.Contains(layerTypes, l.MediaType) {
			return fail(CodeMediaType)
		}
		if _, ok := digestHex(l.Digest); !ok || l.Size < 0 {
			return fail(CodeManifestInvalid)
		}
	}
	return nil
}

// blobSource gives access to the blobs of an archive or a layout.
type blobSource struct {
	// size reports the size of a blob and whether it exists.
	size func(hex string) (int64, bool)
	// doc reads a small blob whose hash has been verified.
	doc func(hex string) ([]byte, error)
	// strict makes a missing blob an error instead of a skipped platform.
	strict bool
}

// loadPlatform resolves one manifest descriptor into a platform image. ok is
// false when the entry is skipped.
func loadPlatform(d rawDescriptor, src blobSource, lim Limits) (pi PlatformImage, ok bool, err error) {
	if d.Annotations[annotationReferenceType] == attestationManifest {
		return PlatformImage{}, false, nil
	}
	if !isManifest(d.MediaType) {
		return PlatformImage{}, false, fail(CodeMediaType)
	}
	var plat Platform
	if d.Platform != nil {
		if plat, ok = NormalizePlatform(*d.Platform); !ok {
			return PlatformImage{}, false, nil
		}
	}
	mhex, valid := digestHex(d.Digest)
	if !valid || d.Size < 0 {
		return PlatformImage{}, false, fail(CodeManifestInvalid)
	}
	if d.Size > lim.MaxDocBytes {
		return PlatformImage{}, false, fail(CodeTooLarge)
	}
	if size, found := src.size(mhex); !found {
		return PlatformImage{}, false, missing(src)
	} else if size != d.Size {
		return PlatformImage{}, false, fail(CodeManifestInvalid)
	}
	raw, err := src.doc(mhex)
	if err != nil {
		return PlatformImage{}, false, err
	}
	m, err := parseDoc(raw)
	if err != nil {
		return PlatformImage{}, false, err
	}
	if err := checkManifest(m, lim); err != nil {
		return PlatformImage{}, false, err
	}
	for _, b := range append([]rawDescriptor{m.Config}, m.Layers...) {
		h, _ := digestHex(b.Digest)
		if size, found := src.size(h); !found {
			return PlatformImage{}, false, missing(src)
		} else if size != b.Size {
			return PlatformImage{}, false, fail(CodeManifestInvalid)
		}
	}
	chex, _ := digestHex(m.Config.Digest)
	craw, err := src.doc(chex)
	if err != nil {
		return PlatformImage{}, false, err
	}
	var cfg rawConfig
	if err := json.Unmarshal(craw, &cfg); err != nil {
		return PlatformImage{}, false, fail(CodeManifestInvalid)
	}
	if d.Platform == nil {
		if plat, ok = NormalizePlatform(cfg.Platform); !ok {
			return PlatformImage{}, false, nil
		}
	}
	pi = PlatformImage{
		Platform: plat,
		Manifest: Descriptor{MediaType: d.MediaType, Digest: d.Digest, Size: d.Size},
		Config:   Descriptor{MediaType: m.Config.MediaType, Digest: m.Config.Digest, Size: m.Config.Size},
		Created:  cfg.Created,
	}
	if len(cfg.Config.Labels) > 0 {
		pi.Labels = cfg.Config.Labels
	}
	for _, l := range m.Layers {
		pi.Layers = append(pi.Layers, Descriptor{MediaType: l.MediaType, Digest: l.Digest, Size: l.Size})
	}
	return pi, true, nil
}

func missing(src blobSource) error {
	if src.strict {
		return fail(CodeBlobMissing)
	}
	return nil
}

// blobHexes lists the blobs a platform image needs.
func (p PlatformImage) blobHexes() []string {
	out := make([]string, 0, 2+len(p.Layers))
	for _, d := range append([]Descriptor{p.Manifest, p.Config}, p.Layers...) {
		h, _ := digestHex(d.Digest)
		out = append(out, h)
	}
	return out
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// errWriter remembers the first write error so that it can be told apart
// from a read error of the archive.
type errWriter struct {
	w   io.Writer
	err error
}

func (e *errWriter) Write(p []byte) (int, error) {
	n, err := e.w.Write(p)
	if err != nil && e.err == nil {
		e.err = err
	}
	return n, err
}

func normalizeEntryName(name string, dir bool) string {
	name = strings.TrimPrefix(name, "./")
	if dir {
		name = strings.TrimSuffix(name, "/")
	}
	return name
}

// ReadArchive reads a tar of an OCI image layout (docker buildx --output
// type=oci, or docker save of Docker 25+) from r and writes a canonical layout
// into dir below dst:
// dir/oci-layout, dir/index.json (LayoutIndexJSON), dir/blobs/sha256/<hex> for
// the canonical index blob and every blob of every accepted platform. Blobs of
// skipped platforms are not kept. On any error nothing is left below dir.
func ReadArchive(ctx context.Context, r io.Reader, dst *os.Root, dir string, lim Limits) (img Image, err error) {
	_, serr := dst.Stat(dir)
	created := errors.Is(serr, fs.ErrNotExist)
	blobDir := filepath.Join(dir, "blobs", "sha256")
	defer func() {
		if err != nil {
			cleanup(dst, dir, created)
		}
	}()
	if err := dst.MkdirAll(blobDir, 0o755); err != nil {
		return Image{}, errLayoutWrite
	}
	blobs, indexRaw, err := readTar(ctx, r, dst, blobDir, lim)
	if err != nil {
		if ctx.Err() != nil {
			return Image{}, ctx.Err()
		}
		return Image{}, err
	}
	if indexRaw == nil {
		return Image{}, fail(CodeManifestInvalid)
	}
	idx, err := parseDoc(indexRaw)
	if err != nil {
		return Image{}, err
	}
	src := blobSource{
		size: func(h string) (int64, bool) { s, ok := blobs[h]; return s, ok },
		doc: func(h string) ([]byte, error) {
			if blobs[h] > lim.MaxDocBytes {
				return nil, fail(CodeTooLarge)
			}
			b, err := dst.ReadFile(filepath.Join(blobDir, h))
			if err != nil {
				return nil, errLayoutWrite
			}
			return b, nil
		},
	}
	var platforms []PlatformImage
	add := func(d rawDescriptor) error {
		pi, ok, err := loadPlatform(d, src, lim)
		if err != nil || !ok {
			return err
		}
		if slices.ContainsFunc(platforms, func(p PlatformImage) bool { return p.Platform == pi.Platform }) {
			return fail(CodePlatformDuplicate)
		}
		platforms = append(platforms, pi)
		return nil
	}
	for _, d := range idx.Manifests {
		if !isIndex(d.MediaType) {
			if err := add(d); err != nil {
				return Image{}, err
			}
			continue
		}
		if d.Annotations[annotationReferenceType] == attestationManifest {
			continue
		}
		h, ok := digestHex(d.Digest)
		if !ok || d.Size < 0 {
			return Image{}, fail(CodeManifestInvalid)
		}
		size, found := blobs[h]
		if !found {
			return Image{}, fail(CodeBlobMissing)
		}
		if size != d.Size {
			return Image{}, fail(CodeManifestInvalid)
		}
		raw, err := src.doc(h)
		if err != nil {
			return Image{}, err
		}
		nested, err := parseDoc(raw)
		if err != nil {
			return Image{}, err
		}
		for _, nd := range nested.Manifests {
			if isIndex(nd.MediaType) {
				return Image{}, fail(CodeManifestInvalid)
			}
			if err := add(nd); err != nil {
				return Image{}, err
			}
		}
	}
	if len(platforms) == 0 {
		return Image{}, fail(CodeNoPlatform)
	}
	slices.SortFunc(platforms, func(a, b PlatformImage) int { return strings.Compare(a.Platform.String(), b.Platform.String()) })
	keep := map[string]bool{}
	for _, p := range platforms {
		for _, h := range p.blobHexes() {
			keep[h] = true
		}
	}
	for h := range blobs {
		if !keep[h] {
			if err := dst.Remove(filepath.Join(blobDir, h)); err != nil {
				return Image{}, errLayoutWrite
			}
		}
	}
	return writeLayout(ctx, dst, dir, platforms)
}

func writeLayout(ctx context.Context, dst *os.Root, dir string, platforms []PlatformImage) (Image, error) {
	if err := ctx.Err(); err != nil {
		return Image{}, err
	}
	raw, digest := CanonicalIndex(platforms)
	h, _ := digestHex(digest)
	files := []struct {
		name string
		data []byte
	}{
		{filepath.Join(dir, "blobs", "sha256", h), raw},
		{filepath.Join(dir, "index.json"), LayoutIndexJSON(digest, int64(len(raw)))},
		{filepath.Join(dir, "oci-layout"), []byte(OCILayoutJSON)},
	}
	for _, f := range files {
		if err := dst.WriteFile(f.name, f.data, 0o644); err != nil {
			return Image{}, errLayoutWrite
		}
	}
	return Image{IndexDigest: digest, IndexSize: int64(len(raw)), Platforms: platforms}, nil
}

// cleanup removes what ReadArchive wrote: the whole dir if it created it,
// otherwise only its content.
func cleanup(dst *os.Root, dir string, created bool) {
	if created {
		_ = dst.RemoveAll(dir)
		return
	}
	f, err := dst.Open(dir)
	if err != nil {
		return
	}
	names, _ := f.Readdirnames(-1)
	_ = f.Close()
	for _, n := range names {
		_ = dst.RemoveAll(filepath.Join(dir, n))
	}
}

// readTar makes the single streaming pass: blobs go to blobDir (verified and
// renamed), index.json is returned, the other allowed entries are checked and
// discarded. It returns the size of every blob written.
func readTar(ctx context.Context, r io.Reader, dst *os.Root, blobDir string, lim Limits) (map[string]int64, []byte, error) {
	tr := tar.NewReader(ctxReader{ctx, r})
	seen := map[string]bool{}
	blobs := map[string]int64{}
	var indexRaw []byte
	var total int64
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return blobs, indexRaw, nil
		}
		if err != nil {
			return nil, nil, fail(CodeArchiveCorrupt)
		}
		name := normalizeEntryName(hdr.Name, hdr.Typeflag == tar.TypeDir)
		if seen[name] {
			return nil, nil, fail(CodeUnexpectedEntry)
		}
		seen[name] = true
		switch hdr.Typeflag {
		case tar.TypeDir:
			if name != "blobs" && name != "blobs/sha256" {
				return nil, nil, fail(CodeUnexpectedEntry)
			}
		case tar.TypeReg:
			if strings.HasSuffix(hdr.Name, "/") {
				return nil, nil, fail(CodeUnexpectedEntry)
			}
			switch {
			case name == "index.json":
				if indexRaw, err = readDoc(tr, hdr.Size, lim); err != nil {
					return nil, nil, err
				}
			case name == "oci-layout" || name == "manifest.json" || name == "repositories":
				if _, err = readDoc(tr, hdr.Size, lim); err != nil {
					return nil, nil, err
				}
			default:
				h, ok := strings.CutPrefix(name, "blobs/sha256/")
				if !ok || !isHex(h) {
					return nil, nil, fail(CodeUnexpectedEntry)
				}
				if len(blobs)+1 > lim.MaxBlobs {
					return nil, nil, fail(CodeTooManyBlobs)
				}
				if total+hdr.Size > lim.MaxTotalBytes {
					return nil, nil, fail(CodeTooLarge)
				}
				total += hdr.Size
				if err := writeBlob(tr, dst, blobDir, h); err != nil {
					return nil, nil, err
				}
				blobs[h] = hdr.Size
			}
		default:
			return nil, nil, fail(CodeUnexpectedEntry)
		}
	}
}

func readDoc(tr *tar.Reader, size int64, lim Limits) ([]byte, error) {
	if size > lim.MaxDocBytes {
		return nil, fail(CodeTooLarge)
	}
	b, err := io.ReadAll(tr)
	if err != nil {
		return nil, fail(CodeArchiveCorrupt)
	}
	return b, nil
}

// writeBlob streams the current entry to <hex>.tmp while hashing it and
// renames it to <hex> when the hash is the name.
func writeBlob(tr *tar.Reader, dst *os.Root, blobDir, h string) error {
	tmp := filepath.Join(blobDir, h+".tmp")
	f, err := dst.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return errLayoutWrite
	}
	sum := sha256.New()
	ew := &errWriter{w: f}
	_, cerr := io.Copy(io.MultiWriter(sum, ew), tr)
	if clerr := f.Close(); cerr == nil && clerr != nil {
		cerr = clerr
		ew.err = clerr
	}
	if cerr != nil {
		if ew.err != nil {
			return errLayoutWrite
		}
		return fail(CodeArchiveCorrupt)
	}
	if hex.EncodeToString(sum.Sum(nil)) != h {
		return fail(CodeDigestMismatch)
	}
	if err := dst.Rename(tmp, filepath.Join(blobDir, h)); err != nil {
		return errLayoutWrite
	}
	return nil
}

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
		return nil, errLayoutWrite
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, lim.MaxDocBytes+1))
	if err != nil {
		return nil, errLayoutWrite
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
		return errLayoutWrite
	}
	defer f.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, ctxReader{ctx, f}); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errLayoutWrite
	}
	if hex.EncodeToString(sum.Sum(nil)) != h {
		return fail(CodeDigestMismatch)
	}
	return nil
}
