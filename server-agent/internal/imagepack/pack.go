// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package imagepack packs root filesystems into a deterministic OCI image
// layout: one gzip layer, one config and one manifest per platform, and the
// canonical index of ociimage over them. The same content gives the same
// index digest: entries are sorted, every mtime is Epoch, volatile paths are
// stripped, and neither a build time nor a git revision enters the image.
// Those go into the build manifest (Manifest) only.
package imagepack

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"op-ai-server-agent/internal/ociimage"
	"op-ai-server-agent/internal/ocipull"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Descriptor is the checked-in description of an image
// (images/<name>/image.json): its name, its runtime config and its labels.
type Descriptor struct {
	Name   string            `json:"name"`
	Config ImageConfig       `json:"config"`
	Labels map[string]string `json:"labels"`
}

// ImageConfig is the runtime part of an OCI image config.
type ImageConfig struct {
	User       string   `json:"User"`
	WorkingDir string   `json:"WorkingDir"`
	Entrypoint []string `json:"Entrypoint"`
	Cmd        []string `json:"Cmd,omitempty"`
	Env        []string `json:"Env"`
}

// Input is the root filesystem of one platform ("linux/amd64",
// "linux/arm64" or "linux/arm64/v8"): exactly one of RootfsDir, a
// directory, and RootfsTar, a tar as docker export or docker build --output
// type=tar writes it.
type Input struct{ Platform, RootfsDir, RootfsTar string }

// VolatilePaths are stripped from every layer, with everything below them.
// A pattern is matched against each path and each of its ancestors, relative
// to the root; a "**/" pattern matches a single name at any depth.
var VolatilePaths = []string{
	"var/log/*", "var/cache/apt", "var/lib/apt/lists", "var/cache/debconf/*-old",
	// ldconfig's auxiliary cache records file times of the library dirs, so
	// two builds of the same root filesystem write it differently.
	"var/cache/ldconfig/aux-cache",
	"root/.npm", "tmp/*", "**/__pycache__", "**/*.pyc",
}

// Epoch is the mtime, in Unix seconds, of every layer entry. No entry
// carries an atime or a ctime.
const Epoch = 0

// VersionLabel is the label that names an image's version.
const VersionLabel = "org.opencontainers.image.version"

// Manifest entry error codes.
const (
	CodePackFailed    = "pack.failed"
	CodeRootfsMissing = "pack.rootfs_missing"
)

// ManifestSchema is the schema of Manifest.
const ManifestSchema = 1

// ManifestEntry is one image of the build manifest: either a packed layout
// or an Error code. Dir is the base name of the layout directory, which lies
// next to the manifest (images/<name>/ beside images/manifest.json).
type ManifestEntry struct {
	Name         string             `json:"name"`
	VersionLabel string             `json:"version_label,omitempty"`
	IndexDigest  string             `json:"index_digest,omitempty"`
	IndexSize    int64              `json:"index_size,omitempty"`
	Platforms    []ManifestPlatform `json:"platforms,omitempty"`
	Dir          string             `json:"dir,omitempty"`
	Error        string             `json:"error,omitempty"`
}

// ManifestPlatform is one platform of a packed image.
type ManifestPlatform struct {
	Platform       string `json:"platform"`
	ManifestDigest string `json:"manifest_digest"`
	ConfigDigest   string `json:"config_digest"`
	Bytes          int64  `json:"bytes"`
}

// Manifest is the build manifest (images/manifest.json). It alone carries
// the build time and the git revision.
type Manifest struct {
	Schema      int             `json:"schema"`
	BuiltAt     string          `json:"built_at"`
	GitRevision string          `json:"git_revision"`
	Images      []ManifestEntry `json:"images"`
}

// ErrRootfsMissing is returned by Pack when an input's rootfs does not exist.
var ErrRootfsMissing = errors.New("imagepack: rootfs missing")

var (
	errDescriptor  = errors.New("imagepack: invalid descriptor")
	errInput       = errors.New("imagepack: invalid input")
	errOutNotEmpty = errors.New("imagepack: out dir not empty")
	errRootfs      = errors.New("imagepack: unsupported rootfs entry")
	errChanged     = errors.New("imagepack: rootfs changed while packing")
)

// ReadDescriptor reads an image.json. Unknown fields are refused, so a typo
// cannot silently drop a setting.
func ReadDescriptor(name string) (Descriptor, error) {
	f, err := os.Open(name)
	if err != nil {
		return Descriptor{}, err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	var d Descriptor
	if err := dec.Decode(&d); err != nil {
		return Descriptor{}, fmt.Errorf("%w: %w", errDescriptor, err)
	}
	return d, nil
}

// EntryOf is the manifest entry of a packed image whose layout is dir.
func EntryOf(d Descriptor, img ociimage.Image, dir string) ManifestEntry {
	e := ManifestEntry{
		Name: d.Name, VersionLabel: d.Labels[VersionLabel],
		IndexDigest: img.IndexDigest, IndexSize: img.IndexSize,
		Dir: filepath.Base(filepath.Clean(dir)),
	}
	for _, p := range img.Platforms {
		e.Platforms = append(e.Platforms, ManifestPlatform{
			Platform: p.Platform.String(), ManifestDigest: p.Manifest.Digest, ConfigDigest: p.Config.Digest, Bytes: p.Bytes(),
		})
	}
	return e
}

// ErrorEntry is the manifest entry of an image whose pack failed with err.
func ErrorEntry(name string, err error) ManifestEntry {
	if errors.Is(err, ErrRootfsMissing) {
		return ManifestEntry{Name: name, Error: CodeRootfsMissing}
	}
	return ManifestEntry{Name: name, Error: CodePackFailed}
}

// Pack writes the canonical OCI layout of d over the inputs into outDir,
// which must be absent or empty, and returns the image as ociimage.OpenLayout
// reads it back. On any error nothing is left in outDir.
func Pack(ctx context.Context, d Descriptor, in []Input, outDir string) (img ociimage.Image, err error) {
	if !validName(d.Name) {
		return ociimage.Image{}, errDescriptor
	}
	platforms, err := checkInputs(in)
	if err != nil {
		return ociimage.Image{}, err
	}
	created, err := prepareOut(outDir)
	if err != nil {
		return ociimage.Image{}, err
	}
	defer func() {
		if err != nil {
			cleanup(outDir, created)
		}
	}()
	blobDir := filepath.Join(outDir, "blobs", "sha256")
	images := make([]ociimage.PlatformImage, 0, len(in))
	for i, input := range in {
		pi, err := packPlatform(ctx, d, platforms[i], input, blobDir)
		if err != nil {
			return ociimage.Image{}, err
		}
		images = append(images, pi)
	}
	raw, digest := ociimage.CanonicalIndex(images)
	if _, err := writeBlob(blobDir, raw); err != nil {
		return ociimage.Image{}, err
	}
	if err := os.WriteFile(filepath.Join(outDir, "index.json"), ociimage.LayoutIndexJSON(digest, int64(len(raw))), 0o644); err != nil {
		return ociimage.Image{}, err
	}
	if err := os.WriteFile(filepath.Join(outDir, "oci-layout"), []byte(ociimage.OCILayoutJSON), 0o644); err != nil {
		return ociimage.Image{}, err
	}
	root, err := os.OpenRoot(outDir)
	if err != nil {
		return ociimage.Image{}, err
	}
	defer root.Close()
	return ociimage.OpenLayout(ctx, root, ".", ociimage.DefaultLimits)
}

// validName applies the image name rules of a storage-delivered reference
// (ociimage.ParseImageRef), checked on a reference with a placeholder digest.
func validName(name string) bool {
	_, _, ok := ociimage.ParseImageRef(ociimage.ImageRef(name, ocipull.DigestPrefix+strings.Repeat("0", 64)))
	return ok
}

// checkInputs validates the inputs before anything is written and returns
// their normalised platforms.
func checkInputs(in []Input) ([]ociimage.Platform, error) {
	if len(in) == 0 {
		return nil, errInput
	}
	platforms := make([]ociimage.Platform, 0, len(in))
	for _, input := range in {
		p, ok := parsePlatform(input.Platform)
		if !ok || slices.Contains(platforms, p) || (input.RootfsDir == "") == (input.RootfsTar == "") {
			return nil, errInput
		}
		platforms = append(platforms, p)
		src, wantDir := input.RootfsTar, false
		if input.RootfsDir != "" {
			src, wantDir = input.RootfsDir, true
		}
		info, err := os.Stat(src)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrRootfsMissing
		}
		if err != nil {
			return nil, err
		}
		if info.IsDir() != wantDir || (!wantDir && !info.Mode().IsRegular()) {
			return nil, errInput
		}
	}
	return platforms, nil
}

func parsePlatform(s string) (ociimage.Platform, bool) {
	parts := strings.Split(s, "/")
	if len(parts) != 2 && len(parts) != 3 {
		return ociimage.Platform{}, false
	}
	p := ociimage.Platform{OS: parts[0], Architecture: parts[1]}
	if len(parts) == 3 {
		if parts[2] == "" {
			return ociimage.Platform{}, false
		}
		p.Variant = parts[2]
	}
	return ociimage.NormalizePlatform(p)
}

// prepareOut creates outDir/blobs/sha256. outDir must be absent or empty;
// created reports whether Pack created it.
func prepareOut(outDir string) (created bool, err error) {
	names, err := os.ReadDir(outDir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		created = true
	case err != nil:
		return false, err
	case len(names) > 0:
		return false, errOutNotEmpty
	}
	if err := os.MkdirAll(filepath.Join(outDir, "blobs", "sha256"), 0o755); err != nil {
		if created {
			_ = os.RemoveAll(outDir)
		}
		return false, err
	}
	return created, nil
}

// cleanup removes what Pack wrote: outDir if it created it, otherwise its
// content.
func cleanup(outDir string, created bool) {
	if created {
		_ = os.RemoveAll(outDir)
		return
	}
	names, _ := os.ReadDir(outDir)
	for _, n := range names {
		_ = os.RemoveAll(filepath.Join(outDir, n.Name()))
	}
}

// configDoc is an OCI image config with no created time and no history.
type configDoc struct {
	ociimage.Platform
	Config struct {
		ImageConfig
		Labels map[string]string `json:"Labels,omitempty"`
	} `json:"config"`
	RootFS struct {
		Type    string   `json:"type"`
		DiffIDs []string `json:"diff_ids"`
	} `json:"rootfs"`
}

type manifestDoc struct {
	SchemaVersion int                   `json:"schemaVersion"`
	MediaType     string                `json:"mediaType"`
	Config        ociimage.Descriptor   `json:"config"`
	Layers        []ociimage.Descriptor `json:"layers"`
}

func packPlatform(ctx context.Context, d Descriptor, p ociimage.Platform, in Input, blobDir string) (ociimage.PlatformImage, error) {
	var (
		entries []entry
		closeFn func()
		err     error
	)
	if in.RootfsDir != "" {
		entries, closeFn, err = collectDir(ctx, in.RootfsDir)
	} else {
		entries, closeFn, err = collectTar(ctx, in.RootfsTar)
	}
	if err != nil {
		return ociimage.PlatformImage{}, err
	}
	defer closeFn()
	layer, diffID, err := writeLayer(ctx, entries, blobDir)
	if err != nil {
		return ociimage.PlatformImage{}, err
	}
	var cfg configDoc
	cfg.Platform = p
	cfg.Config.ImageConfig = d.Config
	cfg.Config.Labels = d.Labels
	cfg.RootFS.Type = "layers"
	cfg.RootFS.DiffIDs = []string{diffID}
	cfgRaw, err := json.Marshal(cfg)
	if err != nil {
		return ociimage.PlatformImage{}, err
	}
	cfgDesc, err := writeBlob(blobDir, cfgRaw)
	if err != nil {
		return ociimage.PlatformImage{}, err
	}
	cfgDesc.MediaType = ocipull.MediaTypeOCIConfig
	manRaw, err := json.Marshal(manifestDoc{
		SchemaVersion: 2, MediaType: ocipull.MediaTypeOCIManifest, Config: cfgDesc, Layers: []ociimage.Descriptor{layer},
	})
	if err != nil {
		return ociimage.PlatformImage{}, err
	}
	manDesc, err := writeBlob(blobDir, manRaw)
	if err != nil {
		return ociimage.PlatformImage{}, err
	}
	manDesc.MediaType = ocipull.MediaTypeOCIManifest
	return ociimage.PlatformImage{Platform: p, Manifest: manDesc, Config: cfgDesc, Layers: []ociimage.Descriptor{layer}}, nil
}

// writeBlob stores raw under its digest and returns its descriptor without a
// media type.
func writeBlob(blobDir string, raw []byte) (ociimage.Descriptor, error) {
	sum := sha256.Sum256(raw)
	h := hex.EncodeToString(sum[:])
	if err := os.WriteFile(filepath.Join(blobDir, h), raw, 0o644); err != nil {
		return ociimage.Descriptor{}, err
	}
	return ociimage.Descriptor{Digest: ocipull.DigestPrefix + h, Size: int64(len(raw))}, nil
}

// entry is one file of a rootfs, as it goes into the layer.
type entry struct {
	name     string // slash-separated, relative, no leading or trailing slash
	typ      byte   // tar.TypeReg, TypeDir, TypeSymlink or TypeFifo
	mode     int64  // permission, setuid, setgid and sticky bits
	uid, gid int
	link     string // the raw target of a symlink
	size     int64
	inode    string // the identity of a file with several paths; "" for one path
	open     func() (io.ReadCloser, error)
}

// volatile reports whether name or one of its ancestors matches a
// VolatilePaths pattern.
func volatile(name string) bool {
	parts := strings.Split(name, "/")
	for i := range parts {
		prefix := strings.Join(parts[:i+1], "/")
		for _, pat := range VolatilePaths {
			if base, anyDepth := strings.CutPrefix(pat, "**/"); anyDepth {
				if ok, _ := path.Match(base, parts[i]); ok {
					return true
				}
			} else if ok, _ := path.Match(pat, prefix); ok {
				return true
			}
		}
	}
	return false
}

// tarMode is the tar mode of a file mode: the permission bits plus setuid,
// setgid and sticky.
func tarMode(m fs.FileMode) int64 {
	mode := int64(m.Perm())
	if m&fs.ModeSetuid != 0 {
		mode |= 0o4000
	}
	if m&fs.ModeSetgid != 0 {
		mode |= 0o2000
	}
	if m&fs.ModeSticky != 0 {
		mode |= 0o1000
	}
	return mode
}

// collectDir lists a rootfs directory without following symlinks. Owner and
// mode come from the files; a file with several links is one inode, known by
// its device and inode number.
func collectDir(ctx context.Context, dir string) ([]entry, func(), error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, nil, err
	}
	var out []entry
	err = fs.WalkDir(root.FS(), ".", func(name string, de fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if skip, err := skipRootfsName(name, de); skip {
			return err
		}
		e, keep, err := dirEntryOf(root, name)
		if err != nil {
			return err
		}
		if keep {
			out = append(out, e)
		}
		return nil
	})
	if err != nil {
		_ = root.Close()
		return nil, nil, err
	}
	return out, func() { _ = root.Close() }, nil
}

// skipRootfsName reports whether the walk of a rootfs leaves the file name
// out: the root itself, or a volatile file, whose directory is skipped with
// fs.SkipDir as err.
func skipRootfsName(name string, de fs.DirEntry) (skip bool, err error) {
	if name == "." {
		return true, nil
	}
	if !volatile(name) {
		return false, nil
	}
	if de.IsDir() {
		return true, fs.SkipDir
	}
	return true, nil
}

// dirEntryOf is the entry of the file name in root, read without following
// a symlink. keep is false for a device or socket, which does not belong in
// an image layer; a file of another kind is errRootfs.
func dirEntryOf(root *os.Root, name string) (e entry, keep bool, err error) {
	info, err := root.Lstat(name)
	if err != nil {
		return entry{}, false, err
	}
	e = entry{name: name, mode: tarMode(info.Mode())}
	e.uid, e.gid, e.inode = fileOwner(info)
	m := info.Mode()
	switch {
	case m.IsRegular():
		e.typ, e.size = tar.TypeReg, info.Size()
		e.open = func() (io.ReadCloser, error) { return root.Open(name) }
	case m.IsDir():
		e.typ, e.inode = tar.TypeDir, ""
	case m&fs.ModeSymlink != 0:
		e.typ = tar.TypeSymlink
		if e.link, err = root.Readlink(name); err != nil {
			return entry{}, false, err
		}
	case m&fs.ModeNamedPipe != 0:
		e.typ = tar.TypeFifo
	case m&(fs.ModeDevice|fs.ModeCharDevice|fs.ModeSocket) != 0:
		return entry{}, false, nil // devices and sockets do not belong in an image layer
	default:
		return entry{}, false, errRootfs
	}
	return e, true, nil
}

// cleanTarName normalises a tar entry name to a relative slash path. It
// refuses a name that climbs out of the root; "" is the root itself.
func cleanTarName(name string) (string, bool) {
	for part := range strings.SplitSeq(name, "/") {
		if part == ".." {
			return "", false
		}
	}
	return strings.TrimPrefix(path.Clean("/"+name), "/"), true
}

// collectTar lists a rootfs tar. Regular file content is spooled to a
// temporary file so that the entries can be re-ordered; a hard link shares
// its target's content and identity. A later entry of the same name replaces
// an earlier one, as on extraction.
func collectTar(ctx context.Context, name string) ([]entry, func(), error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	spool, err := os.CreateTemp("", "op-image-pack-*")
	if err != nil {
		return nil, nil, err
	}
	closeSpool := func() {
		_ = spool.Close()
		_ = os.Remove(spool.Name())
	}
	entries, err := readTarEntries(ctx, tar.NewReader(f), spool)
	if err != nil {
		closeSpool()
		return nil, nil, err
	}
	return entries, closeSpool, nil
}

func readTarEntries(ctx context.Context, tr *tar.Reader, spool *os.File) ([]entry, error) {
	c := &tarCollector{spool: spool, byName: map[string]int{}}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if err := c.add(h, tr); err != nil {
			return nil, err
		}
	}
	return slices.DeleteFunc(c.out, func(e entry) bool { return volatile(e.name) }), nil
}

// tarCollector gathers the entries of a rootfs tar; the content of regular
// files is spooled to spool.
type tarCollector struct {
	spool     *os.File
	out       []entry
	byName    map[string]int
	offset    int64
	nextInode int
}

// add takes the tar entry h, whose content tr reads. A later entry of the
// same name replaces an earlier one.
func (c *tarCollector) add(h *tar.Header, tr *tar.Reader) error {
	name, ok := cleanTarName(h.Name)
	if !ok {
		return errRootfs
	}
	if name == "" {
		return nil // the root directory itself
	}
	e := entry{name: name, mode: h.Mode & 0o7777, uid: h.Uid, gid: h.Gid}
	switch h.Typeflag {
	case tar.TypeReg, tar.TypeGNUSparse:
		n, err := io.Copy(c.spool, tr)
		if err != nil {
			return err
		}
		e.typ, e.size = tar.TypeReg, n
		e.open = sectionOpener(c.spool, c.offset, n)
		c.offset += n
	case tar.TypeDir:
		e.typ = tar.TypeDir
	case tar.TypeSymlink:
		e.typ, e.link = tar.TypeSymlink, h.Linkname
	case tar.TypeFifo:
		e.typ = tar.TypeFifo
	case tar.TypeLink:
		linked, err := c.hardLink(h.Linkname)
		if err != nil {
			return err
		}
		e = linked
		e.name = name
	case tar.TypeChar, tar.TypeBlock:
		return nil // devices do not belong in an image layer
	default:
		return errRootfs
	}
	if i, dup := c.byName[name]; dup {
		c.out[i] = e
	} else {
		c.byName[name] = len(c.out)
		c.out = append(c.out, e)
	}
	return nil
}

// hardLink is the entry a hard link to linkname shares: its target's, which
// must be an earlier entry that is no directory, and now has an inode
// identity.
func (c *tarCollector) hardLink(linkname string) (entry, error) {
	target, ok := cleanTarName(linkname)
	i, found := c.byName[target]
	if !ok || !found || c.out[i].typ == tar.TypeDir {
		return entry{}, errRootfs
	}
	if c.out[i].inode == "" {
		c.nextInode++
		c.out[i].inode = fmt.Sprintf("tar:%d", c.nextInode)
	}
	return c.out[i], nil
}

func sectionOpener(f *os.File, off, n int64) func() (io.ReadCloser, error) {
	return func() (io.ReadCloser, error) { return io.NopCloser(io.NewSectionReader(f, off, n)), nil }
}

// writeLayer writes the sorted entries as a gzip tar blob and returns its
// descriptor and the digest of the uncompressed tar (the diff ID).
func writeLayer(ctx context.Context, entries []entry, blobDir string) (desc ociimage.Descriptor, diffID string, err error) {
	slices.SortFunc(entries, func(a, b entry) int { return strings.Compare(a.name, b.name) })
	tmp, err := os.CreateTemp(blobDir, ".layer-*")
	if err != nil {
		return ociimage.Descriptor{}, "", err
	}
	defer func() {
		if tmp != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	// CreateTemp makes a 0600 file; every other file of the layout is 0644, and the layout is
	// read by another user (the gateway runs as nonroot, the packer as root).
	if err := tmp.Chmod(0o644); err != nil {
		return ociimage.Descriptor{}, "", err
	}
	blobHash, diffHash := sha256.New(), sha256.New()
	counter := &countWriter{}
	gz, err := gzip.NewWriterLevel(io.MultiWriter(tmp, blobHash, counter), gzip.BestCompression)
	if err != nil {
		return ociimage.Descriptor{}, "", err
	}
	gz.Header = gzip.Header{OS: 255} // no name, no mtime, unknown OS
	tw := tar.NewWriter(io.MultiWriter(gz, diffHash))
	firstPath := map[string]string{}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return ociimage.Descriptor{}, "", err
		}
		if err := writeEntry(tw, e, firstPath); err != nil {
			return ociimage.Descriptor{}, "", err
		}
	}
	if err := tw.Close(); err != nil {
		return ociimage.Descriptor{}, "", err
	}
	if err := gz.Close(); err != nil {
		return ociimage.Descriptor{}, "", err
	}
	if err := tmp.Close(); err != nil {
		return ociimage.Descriptor{}, "", err
	}
	h := hex.EncodeToString(blobHash.Sum(nil))
	if err := os.Rename(tmp.Name(), filepath.Join(blobDir, h)); err != nil {
		return ociimage.Descriptor{}, "", err
	}
	tmp = nil
	return ociimage.Descriptor{MediaType: ocipull.MediaTypeOCILayerGzip, Digest: ocipull.DigestPrefix + h, Size: counter.n},
		ocipull.DigestPrefix + hex.EncodeToString(diffHash.Sum(nil)), nil
}

// writeEntry writes one entry. The second and later paths of an inode become
// hard links to the first.
func writeEntry(tw *tar.Writer, e entry, firstPath map[string]string) error {
	h := &tar.Header{
		Name: e.name, Typeflag: e.typ, Mode: e.mode, Uid: e.uid, Gid: e.gid,
		ModTime: time.Unix(Epoch, 0), Format: tar.FormatPAX,
	}
	switch e.typ {
	case tar.TypeDir:
		h.Name += "/"
	case tar.TypeSymlink:
		h.Linkname = e.link
	}
	if e.inode != "" {
		if first, seen := firstPath[e.inode]; seen {
			h.Typeflag, h.Linkname = tar.TypeLink, first
			return tw.WriteHeader(h)
		}
		firstPath[e.inode] = e.name
	}
	if e.typ != tar.TypeReg {
		return tw.WriteHeader(h)
	}
	h.Size = e.size
	if err := tw.WriteHeader(h); err != nil {
		return err
	}
	rc, err := e.open()
	if err != nil {
		return err
	}
	defer rc.Close()
	n, err := io.Copy(tw, io.LimitReader(rc, e.size))
	if err != nil {
		return err
	}
	if n != e.size {
		return errChanged
	}
	return nil
}

type countWriter struct{ n int64 }

func (c *countWriter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return len(p), nil
}
