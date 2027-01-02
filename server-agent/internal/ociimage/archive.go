package ociimage

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"op-ai-server-agent/internal/ocipull"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

const (
	annotationReferenceType = "vnd.docker.reference.type"
	attestationManifest     = "attestation-manifest"
)

// The files of an OCI layout besides its blobs.
const (
	layoutIndexFile  = "index.json"
	layoutMarkerFile = "oci-layout"
)

// layerTypes are the layer media types an image may carry. zstd is left out on
// purpose: Docker's classic image store (and any daemon before 25) cannot load
// a zstd layer, so the copy to such a host would fail late and opaquely; an
// image with one is refused at ingest with image.media_type instead.
var layerTypes = []string{
	ocipull.MediaTypeOCILayer, ocipull.MediaTypeOCILayerGzip, ocipull.MediaTypeDockerLayerGzip,
}

func fail(code string) error { return &ImageError{Code: code} }

// errLayoutWrite is the text of a failed layout write: it names neither the
// path nor the OS text.
var errLayoutWrite = errors.New("ociimage: layout write failed")

// layoutWriteError is a failed layout write. Its text is errLayoutWrite's;
// it unwraps to errLayoutWrite and to the OS error number of the failure
// (when there is one), never to the path, so a caller can tell a full volume
// apart (errors.Is(err, syscall.ENOSPC)).
type layoutWriteError struct{ errno syscall.Errno }

func (e *layoutWriteError) Error() string { return errLayoutWrite.Error() }

func (e *layoutWriteError) Unwrap() []error {
	if e.errno == 0 {
		return []error{errLayoutWrite}
	}
	return []error{errLayoutWrite, e.errno}
}

// layoutWrite is the error of a layout write that failed with err.
func layoutWrite(err error) error {
	var errno syscall.Errno
	errors.As(err, &errno)
	return &layoutWriteError{errno: errno}
}

// errDirNotEmpty is a caller error: ReadArchive needs an absent or empty dir.
var errDirNotEmpty = errors.New("ociimage: layout dir not empty")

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

// ParseManifestBlobs parses a platform manifest and applies the checks of
// ReadArchive: schema version, config and layer media types, sha256 digests,
// sizes within lim and no external URLs. It returns the config and the layers
// in order; it does not look at any blob.
func ParseManifestBlobs(raw []byte, lim Limits) (config Descriptor, layers []Descriptor, err error) {
	m, err := parseDoc(raw)
	if err != nil {
		return Descriptor{}, nil, err
	}
	if err := checkManifest(m, lim); err != nil {
		return Descriptor{}, nil, err
	}
	config = Descriptor{MediaType: m.Config.MediaType, Digest: m.Config.Digest, Size: m.Config.Size}
	for _, l := range m.Layers {
		layers = append(layers, Descriptor{MediaType: l.MediaType, Digest: l.Digest, Size: l.Size})
	}
	return config, layers, nil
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
	plat, mhex, ok, err := describePlatform(d, lim)
	if err != nil || !ok {
		return PlatformImage{}, false, err
	}
	cfgDesc, layers, ok, err := loadManifestBlobs(d, mhex, src, lim)
	if err != nil || !ok {
		return PlatformImage{}, false, err
	}
	chex, _ := digestHex(cfgDesc.Digest)
	craw, err := src.doc(chex)
	if err != nil {
		return PlatformImage{}, false, err
	}
	var cfg rawConfig
	if err := json.Unmarshal(craw, &cfg); err != nil {
		return PlatformImage{}, false, fail(CodeManifestInvalid)
	}
	if plat, ok, err = configPlatform(d.Platform, plat, cfg.Platform); err != nil || !ok {
		return PlatformImage{}, false, err
	}
	pi = PlatformImage{
		Platform: plat,
		Manifest: Descriptor{MediaType: d.MediaType, Digest: d.Digest, Size: d.Size},
		Config:   cfgDesc,
		Created:  cfg.Created,
	}
	if len(cfg.Config.Labels) > 0 {
		pi.Labels = cfg.Config.Labels
	}
	pi.Layers = layers
	return pi, true, nil
}

// describePlatform checks the descriptor d of an image manifest and returns
// the platform it declares (zero without one) and the hex of its digest. ok
// is false, with no error, for an entry that is skipped: an attestation, or
// a platform that is not supported.
func describePlatform(d rawDescriptor, lim Limits) (plat Platform, mhex string, ok bool, err error) {
	if d.Annotations[annotationReferenceType] == attestationManifest {
		return plat, "", false, nil
	}
	if !isManifest(d.MediaType) {
		return plat, "", false, fail(CodeMediaType)
	}
	if d.Platform != nil {
		if plat, ok = NormalizePlatform(*d.Platform); !ok {
			return plat, "", false, nil
		}
	}
	mhex, valid := digestHex(d.Digest)
	if !valid || d.Size < 0 {
		return plat, "", false, fail(CodeManifestInvalid)
	}
	if d.Size > lim.MaxDocBytes {
		return plat, "", false, fail(CodeTooLarge)
	}
	return plat, mhex, true, nil
}

// loadManifestBlobs reads the manifest d (digest hex mhex) from src and
// checks that the blobs of its config and layers exist with the sizes it
// names. ok is false, with no error, when a blob is missing in a source that
// is not strict: the platform is skipped.
func loadManifestBlobs(d rawDescriptor, mhex string, src blobSource, lim Limits) (cfgDesc Descriptor, layers []Descriptor, ok bool, err error) {
	if present, err := checkBlobSize(src, mhex, d.Size); err != nil || !present {
		return Descriptor{}, nil, false, err
	}
	raw, err := src.doc(mhex)
	if err != nil {
		return Descriptor{}, nil, false, err
	}
	cfgDesc, layers, err = ParseManifestBlobs(raw, lim)
	if err != nil {
		return Descriptor{}, nil, false, err
	}
	for _, b := range append([]Descriptor{cfgDesc}, layers...) {
		h, _ := digestHex(b.Digest)
		if present, err := checkBlobSize(src, h, b.Size); err != nil || !present {
			return Descriptor{}, nil, false, err
		}
	}
	return cfgDesc, layers, true, nil
}

// checkBlobSize checks that the blob h exists in src with the size want.
// present is false, with no error, for a missing blob of a source that is
// not strict: the platform is skipped.
func checkBlobSize(src blobSource, h string, want int64) (present bool, err error) {
	size, found := src.size(h)
	if !found {
		return false, missing(src)
	}
	if size != want {
		return false, fail(CodeManifestInvalid)
	}
	return true, nil
}

// configPlatform settles the platform of an image from its descriptor's
// (declared, when the descriptor has one, as plat) and its config's
// (cfgRaw). Without a declared platform the config's is taken, or the image
// is skipped (ok false) when the config has none; a declared platform the
// config does not match is an invalid manifest.
func configPlatform(declared *Platform, plat Platform, cfgRaw Platform) (Platform, bool, error) {
	cfgPlat, cfgOK := NormalizePlatform(cfgRaw)
	if declared == nil {
		return cfgPlat, cfgOK, nil
	}
	if !cfgOK || cfgPlat != plat {
		return Platform{}, false, fail(CodeManifestInvalid)
	}
	return plat, true, nil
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
	created, err := checkArchiveDir(dst, dir)
	if err != nil {
		return Image{}, err
	}
	blobDir := filepath.Join(dir, "blobs", "sha256")
	defer func() {
		if err != nil {
			cleanup(dst, dir, created)
		}
	}()
	if err := dst.MkdirAll(blobDir, 0o755); err != nil {
		return Image{}, layoutWrite(err)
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
	pc := &platformCollector{lim: lim, blobs: blobs, src: archiveBlobSource(dst, blobDir, blobs, lim)}
	for _, d := range idx.Manifests {
		if err := pc.addManifest(d); err != nil {
			return Image{}, err
		}
	}
	if len(pc.platforms) == 0 {
		return Image{}, fail(CodeNoPlatform)
	}
	platforms := pc.platforms
	slices.SortFunc(platforms, func(a, b PlatformImage) int { return strings.Compare(a.Platform.String(), b.Platform.String()) })
	if err := removeUnusedBlobs(dst, blobDir, blobs, platforms); err != nil {
		return Image{}, err
	}
	return writeLayout(ctx, dst, dir, platforms)
}

// archiveBlobSource is the blob source of the blobs just written below
// blobDir of dst.
func archiveBlobSource(dst *os.Root, blobDir string, blobs map[string]int64, lim Limits) blobSource {
	return blobSource{
		size: func(h string) (int64, bool) { s, ok := blobs[h]; return s, ok },
		doc: func(h string) ([]byte, error) {
			if blobs[h] > lim.MaxDocBytes {
				return nil, fail(CodeTooLarge)
			}
			b, err := dst.ReadFile(filepath.Join(blobDir, h))
			if err != nil {
				return nil, layoutWrite(err)
			}
			return b, nil
		},
	}
}

// checkArchiveDir checks that dir below dst is absent or empty; created is
// true when it is absent.
func checkArchiveDir(dst *os.Root, dir string) (created bool, err error) {
	f, oerr := dst.Open(dir)
	if oerr != nil {
		return true, nil
	}
	names, rerr := f.Readdirnames(1)
	_ = f.Close()
	if rerr != nil && !errors.Is(rerr, io.EOF) || len(names) > 0 {
		return false, errDirNotEmpty
	}
	return false, nil
}

// platformCollector gathers the platform images an archive's index lists,
// directly or through a nested index, from the blobs the archive carried.
type platformCollector struct {
	lim       Limits
	blobs     map[string]int64
	src       blobSource
	platforms []PlatformImage
}

// add loads the platform of the manifest descriptor d and keeps it, when
// the entry is not skipped; a second image of the same platform is refused.
func (c *platformCollector) add(d rawDescriptor) error {
	pi, ok, err := loadPlatform(d, c.src, c.lim)
	if err != nil || !ok {
		return err
	}
	if slices.ContainsFunc(c.platforms, func(p PlatformImage) bool { return p.Platform == pi.Platform }) {
		return fail(CodePlatformDuplicate)
	}
	c.platforms = append(c.platforms, pi)
	return nil
}

// addManifest adds the platform of the index entry d, or, for an entry that
// is itself an index, the platforms of its manifests (one level only).
func (c *platformCollector) addManifest(d rawDescriptor) error {
	if !isIndex(d.MediaType) {
		return c.add(d)
	}
	if d.Annotations[annotationReferenceType] == attestationManifest {
		return nil
	}
	h, ok := digestHex(d.Digest)
	if !ok || d.Size < 0 {
		return fail(CodeManifestInvalid)
	}
	size, found := c.blobs[h]
	if !found {
		return fail(CodeBlobMissing)
	}
	if size != d.Size {
		return fail(CodeManifestInvalid)
	}
	raw, err := c.src.doc(h)
	if err != nil {
		return err
	}
	nested, err := parseDoc(raw)
	if err != nil {
		return err
	}
	for _, nd := range nested.Manifests {
		if isIndex(nd.MediaType) {
			return fail(CodeManifestInvalid)
		}
		if err := c.add(nd); err != nil {
			return err
		}
	}
	return nil
}

// removeUnusedBlobs removes the blobs of blobs that no platform needs.
func removeUnusedBlobs(dst *os.Root, blobDir string, blobs map[string]int64, platforms []PlatformImage) error {
	keep := map[string]bool{}
	for _, p := range platforms {
		for _, h := range p.blobHexes() {
			keep[h] = true
		}
	}
	for h := range blobs {
		if !keep[h] {
			if err := dst.Remove(filepath.Join(blobDir, h)); err != nil {
				return layoutWrite(err)
			}
		}
	}
	return nil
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
		{filepath.Join(dir, layoutIndexFile), LayoutIndexJSON(digest, int64(len(raw)))},
		{filepath.Join(dir, layoutMarkerFile), []byte(OCILayoutJSON)},
	}
	for _, f := range files {
		if err := dst.WriteFile(f.name, f.data, 0o644); err != nil {
			return Image{}, layoutWrite(err)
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
	in := &tarIngest{
		tr: tar.NewReader(ctxReader{ctx, r}), dst: dst, blobDir: blobDir, lim: lim,
		seen: map[string]bool{}, blobs: map[string]int64{},
	}
	for {
		hdr, err := in.tr.Next()
		if errors.Is(err, io.EOF) {
			return in.blobs, in.indexRaw, nil
		}
		if err != nil {
			return nil, nil, fail(CodeArchiveCorrupt)
		}
		if err := in.entry(hdr); err != nil {
			return nil, nil, err
		}
	}
}

// tarIngest is the state of readTar's single pass over an archive.
type tarIngest struct {
	tr       *tar.Reader
	dst      *os.Root
	blobDir  string
	lim      Limits
	seen     map[string]bool
	blobs    map[string]int64
	indexRaw []byte
	total    int64
}

// entry handles the tar entry hdr, whose content is the reader's current.
func (in *tarIngest) entry(hdr *tar.Header) error {
	if hdr.Typeflag == tar.TypeXGlobalHeader {
		return nil
	}
	name := normalizeEntryName(hdr.Name, hdr.Typeflag == tar.TypeDir)
	if hdr.Typeflag == tar.TypeDir && (name == "" || name == ".") {
		return nil
	}
	if in.seen[name] {
		return fail(CodeUnexpectedEntry)
	}
	in.seen[name] = true
	switch hdr.Typeflag {
	case tar.TypeDir:
		if name != "blobs" && name != "blobs/sha256" {
			return fail(CodeUnexpectedEntry)
		}
		return nil
	case tar.TypeReg:
		return in.regular(hdr, name)
	}
	return fail(CodeUnexpectedEntry)
}

// regular handles a regular file entry: the index, a document that is
// checked and discarded, or a blob.
func (in *tarIngest) regular(hdr *tar.Header, name string) error {
	if strings.HasSuffix(hdr.Name, "/") {
		return fail(CodeUnexpectedEntry)
	}
	switch {
	case name == layoutIndexFile:
		var err error
		in.indexRaw, err = readDoc(in.tr, hdr.Size, in.lim)
		return err
	case name == layoutMarkerFile || name == "manifest.json" || name == "repositories":
		_, err := readDoc(in.tr, hdr.Size, in.lim)
		return err
	}
	h, ok := strings.CutPrefix(name, "blobs/sha256/")
	if !ok || !isHex(h) {
		return fail(CodeUnexpectedEntry)
	}
	if len(in.blobs)+1 > in.lim.MaxBlobs {
		return fail(CodeTooManyBlobs)
	}
	if hdr.Size > in.lim.MaxTotalBytes-in.total {
		return fail(CodeTooLarge)
	}
	in.total += hdr.Size
	if err := writeBlob(in.tr, hdr.Size, in.dst, in.blobDir, h); err != nil {
		return err
	}
	in.blobs[h] = hdr.Size
	return nil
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
func writeBlob(tr io.Reader, size int64, dst *os.Root, blobDir, h string) error {
	tmp := filepath.Join(blobDir, h+".tmp")
	f, err := dst.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return layoutWrite(err)
	}
	sum := sha256.New()
	ew := &errWriter{w: f}
	_, cerr := io.Copy(io.MultiWriter(sum, ew), io.LimitReader(tr, size))
	if clerr := f.Close(); cerr == nil && clerr != nil {
		cerr = clerr
		ew.err = clerr
	}
	if cerr != nil {
		if ew.err != nil {
			return layoutWrite(ew.err)
		}
		return fail(CodeArchiveCorrupt)
	}
	if hex.EncodeToString(sum.Sum(nil)) != h {
		return fail(CodeDigestMismatch)
	}
	if err := dst.Rename(tmp, filepath.Join(blobDir, h)); err != nil {
		return layoutWrite(err)
	}
	return nil
}
