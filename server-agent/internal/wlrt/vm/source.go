// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"op-ai-server-agent/internal/ociimage"
	"op-ai-server-agent/internal/ocipull"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// ImageConfig is the run configuration of an image.
type ImageConfig = ocipull.Config

// Rootfs is a prepared, read-only root filesystem: the ext4 image at Path
// built from the image pinned to Digest, and that image's run configuration.
type Rootfs struct {
	Path, Digest string
	Config       ImageConfig
}

// ImageSource turns an image reference into a prepared rootfs: the OCI
// source pulls, the disk source serves storage-delivered images.
type ImageSource interface {
	// Resolve fetches ref with the registry credential auth ("" =
	// anonymous) and prepares its rootfs. Every error is an *Error.
	Resolve(ctx context.Context, ref, auth string) (Rootfs, error)
	// Lookup returns the rootfs of ref if it is already prepared.
	Lookup(ref string) (Rootfs, bool)
}

// ociSource resolves digest-pinned OCI references: a registry pull into the
// blob store, then a preparation VM through the rootfs cache.
type ociSource struct {
	puller *ocipull.Puller
	cache  *rootfsCache
	// warn logs a warning (slog.Warn; tests record it).
	warn func(msg string, args ...any)
}

var _ ImageSource = (*ociSource)(nil)

func newOCISource(p *ocipull.Puller, c *rootfsCache) *ociSource {
	return &ociSource{puller: p, cache: c, warn: slog.Warn}
}

// Resolve pulls ref and ensures its rootfs. A pull error travels on as its
// reason code alone: its text names the registry URL, which must not reach
// a caller that forwards errors.
func (s *ociSource) Resolve(ctx context.Context, ref, auth string) (Rootfs, error) {
	// The blobs are unpinned once Pull returns; holding the resolve keeps
	// GC from collecting them until Ensure has registered the preparation.
	done := s.cache.beginResolve()
	img, err := s.puller.Pull(ctx, ref, auth)
	if err != nil {
		done()
		if errors.Is(err, ocipull.ErrUnpinned) {
			return Rootfs{}, &Error{Reason: ReasonImageDigestRequired}
		}
		// The pull's own code goes to the agent log, with the digest
		// only: the reference names the registry.
		code, digest := "unknown", ""
		if pe, ok := errors.AsType[*ocipull.PullError](err); ok {
			code = pe.Code
		}
		if r, perr := ocipull.ParseRef(ref); perr == nil {
			digest = r.Digest
		}
		s.warn("workload: an image pull for a VM failed", "image", digest, "code", code)
		return Rootfs{}, &Error{Reason: ReasonImagePullFailed}
	}
	return s.cache.ensure(ctx, img, done)
}

// Lookup returns the prepared rootfs of a digest-pinned ref.
func (s *ociSource) Lookup(ref string) (Rootfs, bool) {
	r, err := ocipull.ParseRef(ref)
	if err != nil {
		return Rootfs{}, false
	}
	return s.cache.lookup(r.Digest)
}

// LocalImages is the image store's side of the disk source (wlrt/images).
type LocalImages interface {
	// LocalImage returns the platform image of a storage-delivered ref
	// (Digest = the index digest) and, by layer digest, the absolute path
	// of each verified layer blob.
	LocalImage(ref string) (img ocipull.Image, layers map[string]string, ok bool)
}

// diskSource resolves the storage-delivered images on the reserved host
// ociimage.RegistryHost from the image store's verified layouts and every
// other reference through oci, unchanged. It never pulls the reserved host:
// an image the store does not give is image_not_delivered.
//
// The layers of a delivered image are hard-linked (copied across
// filesystems) into the puller's blob store, and the rootfs is prepared
// from there as after a pull. The blob store then holds its own link of
// each layer: the cache's GC keeps it while a rootfs needs it and removes it
// with the last such rootfs, whatever the image store does with its layout.
// The bytes stay until both links are gone; that is the intended sharing,
// not a leak.
type diskSource struct {
	oci   *ociSource
	local LocalImages
	// mu serialises the linking, so a resolve never takes a blob another
	// one is still copying for a truncated one.
	mu sync.Mutex
}

var _ ImageSource = (*diskSource)(nil)

// newDiskSource wraps oci; local nil gives no delivered image.
func newDiskSource(oci *ociSource, local LocalImages) *diskSource {
	return &diskSource{oci: oci, local: local}
}

// isDelivered reports whether ref names the reserved host, whatever follows
// it (wlrt's rule): such a ref is never pulled.
func isDelivered(ref string) bool {
	return strings.HasPrefix(ref, ociimage.RegistryHost+"/")
}

// Resolve prepares the rootfs of a delivered ref from the image store's
// layout, and hands every other ref to the OCI source.
func (s *diskSource) Resolve(ctx context.Context, ref, auth string) (Rootfs, error) {
	if !isDelivered(ref) {
		return s.oci.Resolve(ctx, ref, auth)
	}
	notDelivered := &Error{Reason: ReasonImageNotDelivered}
	if s.local == nil {
		return Rootfs{}, notDelivered
	}
	img, layers, ok := s.local.LocalImage(ref)
	if !ok {
		return Rootfs{}, notDelivered
	}
	if r, err := ocipull.ParseRef(ref); err != nil || r.Digest != img.Digest {
		return Rootfs{}, notDelivered
	}
	// As after a pull: GC keeps every blob until the preparation is
	// registered.
	done := s.oci.cache.beginResolve()
	if err := s.linkLayers(img, layers); err != nil {
		done()
		return Rootfs{}, err
	}
	return s.oci.cache.ensure(ctx, img, done)
}

// linkLayers puts each layer of img into the puller's blob store from its
// path in layers. A blob already there with the layer's size is kept (the
// puller's own rule); another file there is replaced. A layer without its
// file is image_not_delivered; any other failure rootfs_prepare_failed.
func (s *diskSource) linkLayers(img ocipull.Image, layers map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.oci.cache
	for _, l := range img.Layers {
		src, dst := layers[l.Digest], c.puller.BlobPath(l.Digest)
		if src == "" || !filepath.IsAbs(src) || dst == "" {
			s.oci.warn("workload: a delivered image lacks a layer", "image", img.Digest, "layer", l.Digest)
			return &Error{Reason: ReasonImageNotDelivered}
		}
		err := linkBlob(c.link, src, dst, l.Size)
		if errors.Is(err, fs.ErrNotExist) {
			s.oci.warn("workload: a delivered image lacks a layer", "image", img.Digest, "layer", l.Digest)
			return &Error{Reason: ReasonImageNotDelivered}
		}
		if err != nil {
			s.oci.warn("workload: a delivered layer could not be linked", "image", img.Digest, "layer", l.Digest)
			return prepFailed()
		}
	}
	return nil
}

// linkBlob makes dst a link (or a read-only copy) of src unless dst already
// is a regular file of size bytes. A different file at dst, such as the
// truncated copy of an interrupted agent, is removed first.
func linkBlob(link func(oldname, newname string) error, src, dst string, size int64) error {
	if fi, err := os.Lstat(dst); err == nil {
		if fi.Mode().IsRegular() && fi.Size() == size {
			return nil
		}
		if err := os.Remove(dst); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	// Only a regular file is linked: a symlink would be linked as itself.
	if fi, err := os.Lstat(src); err != nil {
		return err
	} else if !fi.Mode().IsRegular() {
		return fs.ErrNotExist
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	err := linkOrCopy(link, src, dst)
	switch {
	case err == nil, errors.Is(err, fs.ErrExist):
		// Present: a pull of the same layer won the race.
		return nil
	case !errors.Is(err, fs.ErrNotExist):
		_ = os.Remove(dst) // an interrupted copy
	}
	return err
}

// Lookup is the OCI source's: the prepared rootfs of the ref's digest.
func (s *diskSource) Lookup(ref string) (Rootfs, bool) {
	return s.oci.Lookup(ref)
}
