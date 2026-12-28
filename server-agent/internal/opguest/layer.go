// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package opguest is the in-guest init of a workload VM (op-guest). This part
// is the portable rootfs preparation: it applies OCI image layers to a
// directory and writes the image config next to them.
package opguest

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/klauspost/compress/zstd"
)

// The layer media types the agent's puller accepts.
const (
	mediaTypeOCILayer        = "application/vnd.oci.image.layer.v1.tar"
	mediaTypeOCILayerGzip    = "application/vnd.oci.image.layer.v1.tar+gzip"
	mediaTypeOCILayerZstd    = "application/vnd.oci.image.layer.v1.tar+zstd"
	mediaTypeDockerLayerGzip = "application/vnd.docker.image.rootfs.diff.tar.gzip"
)

const (
	whiteoutPrefix = ".wh."
	whiteoutMeta   = ".wh..wh."
	opaqueMarker   = ".wh..wh..opq"

	// maxZstdWindow bounds the window a zstd frame may declare, so a crafted
	// header cannot make the decoder allocate more than the guest has.
	maxZstdWindow = 128 << 20

	// Node type bits for Mknod (the same on Linux and darwin).
	modeFifo  = 0o010000
	modeChar  = 0o020000
	modeBlock = 0o060000

	keptModeBits = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky
)

// ErrLayerInvalid marks a layer that is malformed (an unknown media type, a
// broken stream, an unsupported entry) or names a path it may not: the
// guest's layer_invalid code, told apart from a full rootfs.
var ErrLayerInvalid = errors.New("opguest: invalid layer")

func invalid(err error) error { return fmt.Errorf("%w: %w", ErrLayerInvalid, err) }

// scopeErr marks a name that escapes the root as an invalid layer.
func scopeErr(err error) error {
	if errors.Is(err, ErrEscape) {
		return invalid(err)
	}
	return err
}

// FSOps are the privileged file operations a layer needs beyond plain file
// creation. OSFS is the real implementation; tests record the calls.
type FSOps interface {
	Lchown(path string, uid, gid int) error
	Lsetxattr(path, name string, value []byte) error
	Mknod(path string, mode uint32, dev int) error
}

// ApplyLayer extracts one layer (gzip, zstd or plain tar, by mediaType) onto
// root, applying OCI whiteouts and opaque dirs to what lower layers left
// there. Every entry name and hard-link target goes through ScopedJoin, so
// nothing is written outside root.
func ApplyLayer(root string, r io.Reader, mediaType string, ops FSOps) error {
	zr, release, err := decompress(r, mediaType)
	if err != nil {
		return err
	}
	defer release()
	// A trailing slash would make the cleaned entry path differ from root and
	// defeat the root guards below.
	root = filepath.Clean(root)
	a := &applier{root: root, ops: ops, written: map[string]bool{}, dirs: map[string]dirMeta{}}
	tr := tar.NewReader(zr)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return invalid(fmt.Errorf("read layer: %w", err))
		}
		if err := a.entry(hdr, tr); err != nil {
			return fmt.Errorf("opguest: entry %q: %w", hdr.Name, err)
		}
	}
	return a.finishDirs()
}

// keepOpen is the release func of an uncompressed layer.
func keepOpen() {
	// Nothing to release: the layer is read straight from the caller's
	// reader, which the caller closes.
}

func decompress(r io.Reader, mediaType string) (io.Reader, func(), error) {
	switch mediaType {
	case mediaTypeOCILayer:
		return r, keepOpen, nil
	case mediaTypeOCILayerGzip, mediaTypeDockerLayerGzip:
		zr, err := gzip.NewReader(r)
		if err != nil {
			return nil, nil, invalid(fmt.Errorf("gzip layer: %w", err))
		}
		return zr, func() { _ = zr.Close() }, nil
	case mediaTypeOCILayerZstd:
		zr, err := zstd.NewReader(r, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(maxZstdWindow))
		if err != nil {
			return nil, nil, invalid(fmt.Errorf("zstd layer: %w", err))
		}
		return zr, zr.Close, nil
	default:
		return nil, nil, invalid(fmt.Errorf("unsupported layer media type %q", mediaType))
	}
}

// dirMeta is what the post-pass applies to a dir once its children exist.
type dirMeta struct {
	// name is the entry name, re-resolved by the post-pass.
	name         string
	mode         fs.FileMode
	atime, mtime time.Time
	order        int
}

type applier struct {
	root string
	ops  FSOps
	// written holds every path this layer created, plus its ancestors: an
	// opaque marker removes only what is not in it.
	written map[string]bool
	dirs    map[string]dirMeta
}

func (a *applier) entry(hdr *tar.Header, body io.Reader) error {
	if hdr.Typeflag == tar.TypeXGlobalHeader {
		return nil
	}
	p, err := ScopedJoin(a.root, hdr.Name)
	if err != nil {
		return scopeErr(err)
	}
	base := ""
	if p != a.root {
		base = filepath.Base(p)
	}
	switch {
	case base == opaqueMarker:
		return a.opaque(filepath.Dir(p))
	case strings.HasPrefix(base, whiteoutMeta):
		return nil // other aufs metadata carries no content
	case strings.HasPrefix(base, whiteoutPrefix):
		name := strings.TrimPrefix(base, whiteoutPrefix)
		if name == "" || name == "." || name == ".." {
			return invalid(fmt.Errorf("bad whiteout %q", base))
		}
		return a.whiteout(filepath.Join(filepath.Dir(p), name))
	}
	if p == a.root && hdr.Typeflag != tar.TypeDir {
		return invalid(errors.New("only a dir may stand for the root"))
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	switch hdr.Typeflag {
	case tar.TypeDir:
		err = a.dir(p, hdr)
	case tar.TypeReg:
		err = a.file(p, hdr, body)
	case tar.TypeSymlink:
		err = a.symlink(p, hdr)
	case tar.TypeLink:
		err = a.hardlink(p, hdr)
	case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
		err = a.node(p, hdr)
	default:
		return invalid(fmt.Errorf("unsupported tar entry type %q", hdr.Typeflag))
	}
	if err != nil {
		return err
	}
	a.markWritten(p)
	return nil
}

// clear removes whatever a lower layer left at p, except a dir that a dir
// entry keeps.
func (a *applier) clear(p string, keepDir bool) error {
	fi, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if keepDir && fi.IsDir() {
		return nil
	}
	return os.RemoveAll(p)
}

func (a *applier) dir(p string, hdr *tar.Header) error {
	if err := a.clear(p, true); err != nil {
		return err
	}
	if err := os.Mkdir(p, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	if err := a.owner(p, hdr); err != nil {
		return err
	}
	if err := a.xattrs(p, hdr); err != nil {
		return err
	}
	order := len(a.dirs)
	if old, ok := a.dirs[p]; ok {
		order = old.order
	}
	a.dirs[p] = dirMeta{name: hdr.Name, mode: hdr.FileInfo().Mode() & keptModeBits, atime: hdr.AccessTime, mtime: hdr.ModTime, order: order}
	return nil
}

func (a *applier) file(p string, hdr *tar.Header, body io.Reader) error {
	if err := a.clear(p, false); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, body); err != nil {
		_ = f.Close()
		if _, ok := errors.AsType[*fs.PathError](err); !ok {
			err = invalid(err) // the layer stream broke, not the write
		}
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return a.finish(p, hdr)
}

func (a *applier) symlink(p string, hdr *tar.Header) error {
	if err := a.clear(p, false); err != nil {
		return err
	}
	if err := os.Symlink(hdr.Linkname, p); err != nil {
		return err
	}
	if err := a.owner(p, hdr); err != nil {
		return err
	}
	return a.xattrs(p, hdr)
}

func (a *applier) hardlink(p string, hdr *tar.Header) error {
	target, err := ScopedJoin(a.root, hdr.Linkname)
	if err != nil {
		return scopeErr(err)
	}
	if target == p {
		return nil
	}
	if _, err := os.Lstat(target); err != nil {
		return invalid(err) // a link to nothing the layers made
	}
	if err := a.clear(p, false); err != nil {
		return err
	}
	return os.Link(target, p)
}

func (a *applier) node(p string, hdr *tar.Header) error {
	if err := a.clear(p, false); err != nil {
		return err
	}
	kind := uint32(modeFifo)
	switch hdr.Typeflag {
	case tar.TypeChar:
		kind = modeChar
	case tar.TypeBlock:
		kind = modeBlock
	}
	if err := a.ops.Mknod(p, kind|uint32(hdr.Mode&0o7777), mkdev(hdr.Devmajor, hdr.Devminor)); err != nil {
		return err
	}
	return a.finish(p, hdr)
}

// finish applies owner, mode, xattrs and times to a file or node, in the
// order that keeps them: chown clears setuid/setgid and file capabilities,
// so the mode and the xattrs follow it.
func (a *applier) finish(p string, hdr *tar.Header) error {
	if err := a.owner(p, hdr); err != nil {
		return err
	}
	if err := os.Chmod(p, hdr.FileInfo().Mode()&keptModeBits); err != nil {
		return err
	}
	if err := a.xattrs(p, hdr); err != nil {
		return err
	}
	return os.Chtimes(p, hdr.AccessTime, hdr.ModTime)
}

func (a *applier) owner(p string, hdr *tar.Header) error {
	return a.ops.Lchown(p, hdr.Uid, hdr.Gid)
}

// overlayXattrPrefix names the xattrs overlayfs interprets on its layers
// (opaque, redirect, metacopy, origin). The rootfs is later an overlay lower,
// so an image must not supply them.
const overlayXattrPrefix = "trusted.overlay."

func (a *applier) xattrs(p string, hdr *tar.Header) error {
	const prefix = "SCHILY.xattr."
	var names []string
	for k := range hdr.PAXRecords {
		name, ok := strings.CutPrefix(k, prefix)
		if ok && !strings.HasPrefix(name, overlayXattrPrefix) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		err := a.ops.Lsetxattr(p, name, []byte(hdr.PAXRecords[prefix+name]))
		if errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EOPNOTSUPP) {
			// Docker skips an xattr namespace the filesystem refuses; the
			// same image must not fail here.
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// whiteout removes what lower layers left at target. Entries this layer wrote
// there stay, wherever the whiteout stands among them: below a dir the layer
// wrote into, only the unwritten paths go, as with an opaque marker.
func (a *applier) whiteout(target string) error {
	if !a.written[target] {
		return os.RemoveAll(target)
	}
	fi, err := os.Lstat(target)
	if err != nil || !fi.IsDir() {
		return nil
	}
	return a.pruneUnwritten(target)
}

func (a *applier) markWritten(p string) {
	for q := p; q != a.root && !a.written[q]; q = filepath.Dir(q) {
		a.written[q] = true
		if filepath.Dir(q) == q {
			return
		}
	}
}

// opaque removes every path below dir that this layer has not written,
// wherever the marker stands among the layer's entries.
func (a *applier) opaque(dir string) error {
	fi, err := os.Lstat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		a.markWritten(dir)
		return nil
	case err != nil:
		return err
	case !fi.IsDir():
		return invalid(errors.New("opaque marker in a non-dir"))
	}
	return a.pruneUnwritten(dir)
}

func (a *applier) pruneUnwritten(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		c := filepath.Join(dir, e.Name())
		switch {
		case !a.written[c]:
			if err := os.RemoveAll(c); err != nil {
				return err
			}
		case e.IsDir():
			if err := a.pruneUnwritten(c); err != nil {
				return err
			}
		}
	}
	return nil
}

// finishDirs is the post-pass: dir modes and times, after all children so
// their creation does not bump the mtime, and in reverse layer order (a tar
// lists parents first) so a restrictive parent mode cannot block a child.
// Each dir is re-resolved first: a later entry may have replaced a parent
// with a symlink, and chmod/chtimes on the stored path would then follow it,
// possibly out of root.
func (a *applier) finishDirs() error {
	paths := make([]string, 0, len(a.dirs))
	for p := range a.dirs {
		paths = append(paths, p)
	}
	sort.Slice(paths, func(i, j int) bool { return a.dirs[paths[i]].order > a.dirs[paths[j]].order })
	for _, p := range paths {
		m := a.dirs[p]
		if q, err := ScopedJoin(a.root, m.name); err != nil || q != p {
			continue // a parent was replaced later in the layer
		}
		fi, err := os.Lstat(p)
		if err != nil || !fi.IsDir() {
			continue // replaced or removed later in the layer
		}
		if err := os.Chmod(p, m.mode); err != nil {
			return err
		}
		if err := os.Chtimes(p, m.atime, m.mtime); err != nil {
			return err
		}
	}
	return nil
}

// mkdev encodes a device number the way Linux does; the guest is Linux.
func mkdev(major, minor int64) int {
	return int((minor & 0xff) | (major&0xfff)<<8 | (minor&^0xff)<<12 | (major&^0xfff)<<32)
}
