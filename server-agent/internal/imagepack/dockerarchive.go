// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package imagepack

import (
	"context"
	"errors"
	"io"
	"op-ai-server-agent/internal/ociimage"
	"os"
)

var errArchiveInput = errors.New("imagepack: invalid docker-archive input")

// WriteDockerArchive writes one platform ("linux/amd64", "linux/arm64" or
// "linux/arm64/v8") of the canonical layout in dir to w as the
// docker-archive docker load reads on the classic image store, tagged tag
// (ociimage.WriteDockerArchive, the format the agent's import writes).
// OpenPlatform re-hashes the platform's blobs first.
func WriteDockerArchive(ctx context.Context, dir, platform, tag string, w io.Writer) error {
	p, ok := parsePlatform(platform)
	if !ok || tag == "" {
		return errArchiveInput
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	pi, err := ociimage.OpenPlatform(ctx, root, ".", p.String(), ociimage.DefaultLimits)
	if err != nil {
		return err
	}
	return ociimage.WriteDockerArchive(w, root, ".", pi, tag)
}
