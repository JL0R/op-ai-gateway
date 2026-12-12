// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package conda

import (
	"compress/bzip2"
	"errors"
	"io"
	"op-ai-server-agent/internal/mirror"
	"strings"

	"github.com/klauspost/compress/zstd"
)

const (
	// maxDecompressed bounds what one repodata decompresses to (conda-forge
	// linux-64 is about 1 GiB as plain JSON).
	maxDecompressed = 2 << 30
	// maxZstdWindow bounds the window a zstd frame may declare, so a crafted
	// header cannot make the decoder allocate more (zstd -19 uses 8 MiB,
	// --long 128 MiB).
	maxZstdWindow = 128 << 20
)

// errTooLarge: a repodata decompresses to more than the limit.
var errTooLarge = errors.New("conda: decompressed repodata too large")

// decompress returns the decompressed content of r by the file name's
// extension (.zst, .bz2, else as it is), failing with errTooLarge once more
// than limit bytes come out, and the function releasing the decoder.
func decompress(name string, r io.Reader, limit int64) (io.Reader, func(), error) {
	out, release := r, func() {
		// Nothing to release: the plain reader has no decoder to close.
	}
	switch {
	case strings.HasSuffix(name, ".zst"):
		zr, err := zstd.NewReader(r, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(maxZstdWindow))
		if err != nil {
			return nil, nil, err
		}
		out, release = zr, zr.Close
	case strings.HasSuffix(name, ".bz2"):
		out = bzip2.NewReader(r)
	}
	return mirror.BoundedReader(out, limit, errTooLarge), release, nil
}
