// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vmguest

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"strings"
)

// ExtractAPK reads an Alpine package (a concatenation of gzip members, each
// a tar segment: signature, control, data) and returns the content of every
// regular file whose name want accepts, keyed by its name in the package
// ("boot/vmlinuz-virt"). Each segment is read as a tar stream of its own,
// so it does not matter whether a segment ends with end-of-archive blocks
// (apk's signature and control segments do not). The package is trusted
// input (its hash is pinned); ExtractAPK does not verify the signature.
func ExtractAPK(r io.Reader, want func(name string) bool) (map[string][]byte, error) {
	br := bufio.NewReader(r)
	zr, err := gzip.NewReader(br)
	if err != nil {
		return nil, fmt.Errorf("apk: %w", err)
	}
	defer func() { _ = zr.Close() }()
	out := map[string][]byte{}
	for {
		zr.Multistream(false)
		if err := extractSegment(zr, want, out); err != nil {
			return nil, err
		}
		// Drain what the tar reader left of this member (padding, end
		// blocks), then move on to the next one.
		if _, err := io.Copy(io.Discard, zr); err != nil {
			return nil, fmt.Errorf("apk: %w", err)
		}
		if err := zr.Reset(br); err != nil {
			if errors.Is(err, io.EOF) {
				return out, nil
			}
			return nil, fmt.Errorf("apk: %w", err)
		}
	}
}

// extractSegment reads the tar entries of one segment into out.
func extractSegment(r io.Reader, want func(string) bool, out map[string][]byte) error {
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("apk: %w", err)
		}
		name := strings.TrimPrefix(h.Name, "./")
		if h.Typeflag != tar.TypeReg || !want(name) {
			continue
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			return fmt.Errorf("apk: %s: %w", name, err)
		}
		out[name] = b
	}
}
