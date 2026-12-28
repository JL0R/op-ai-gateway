// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package opguest

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"op-ai-server-agent/internal/vmproto"
	"os"
	"path/filepath"
	"strings"
)

// configDir is the rootfs dir that holds the image config; it is reserved,
// whatever an image puts there is replaced.
const configDir = ".op"

// Prepare applies layers in order onto root and writes cfg as
// /.op/config.json (mode 0644). Each layer is read from
// <blobDir>/sha256/<hex>, the layout of the agent's blob cache. It returns
// the bytes the tree uses: regular files (hard links counted once) and
// symlinks by their apparent size.
func Prepare(root, blobDir string, layers []vmproto.PrepLayer, cfg json.RawMessage, ops FSOps) (int64, error) {
	for i, l := range layers {
		if err := applyBlob(root, blobDir, l, ops); err != nil {
			return 0, fmt.Errorf("opguest: layer %d: %w", i, err)
		}
	}
	if err := writeConfig(root, cfg); err != nil {
		return 0, err
	}
	return bytesUsed(root)
}

func applyBlob(root, blobDir string, l vmproto.PrepLayer, ops FSOps) error {
	h, ok := strings.CutPrefix(l.Digest, "sha256:")
	if !ok || len(h) != 64 || strings.ToLower(h) != h {
		return invalid(fmt.Errorf("bad layer digest %q", l.Digest))
	}
	if _, err := hex.DecodeString(h); err != nil {
		return invalid(fmt.Errorf("bad layer digest %q", l.Digest))
	}
	f, err := os.Open(filepath.Join(blobDir, "sha256", h))
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return ApplyLayer(root, f, l.MediaType, ops)
}

func writeConfig(root string, cfg json.RawMessage) error {
	dir := filepath.Join(root, configDir)
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		return err
	}
	p := filepath.Join(dir, "config.json")
	if err := os.WriteFile(p, cfg, 0o644); err != nil {
		return err
	}
	return os.Chmod(p, 0o644)
}

// bytesUsed sums regular files and symlinks below root. Hard links share a
// size, so only same-size files are compared for identity.
func bytesUsed(root string) (int64, error) {
	var total int64
	seen := hardLinks{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() && d.Type()&fs.ModeSymlink == 0 {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		size := fi.Size()
		if d.Type().IsRegular() && size > 0 && seen.counted(fi) {
			return nil
		}
		total += size
		return nil
	})
	return total, err
}

// hardLinks are the non-empty regular files counted so far, by size.
type hardLinks map[int64][]fs.FileInfo

// counted reports whether fi is a hard link of a file counted already;
// otherwise fi is recorded as counted.
func (h hardLinks) counted(fi fs.FileInfo) bool {
	size := fi.Size()
	for _, other := range h[size] {
		if os.SameFile(fi, other) {
			return true
		}
	}
	h[size] = append(h[size], fi)
	return false
}
