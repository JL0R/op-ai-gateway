// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import (
	"context"
	"errors"
	"log/slog"
	"op-ai-server-agent/internal/ocipull"
)

// ImageConfig is the run configuration of an image.
type ImageConfig = ocipull.Config

// Rootfs is a prepared, read-only root filesystem: the ext4 image at Path
// built from the image pinned to Digest, and that image's run configuration.
type Rootfs struct {
	Path, Digest string
	Config       ImageConfig
}

// ImageSource turns an image reference into a prepared rootfs. It is the
// seam a later "disk" source implements.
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
