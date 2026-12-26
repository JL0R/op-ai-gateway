// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areas

import (
	"context"
	"fmt"
)

// MaxCopyNodes bounds the entries (files, directories and symlinks) one
// CopyAt takes; a state with more is ErrTooLarge before anything is written.
const MaxCopyNodes = 100_000

// CopyResult counts what a CopyAt wrote.
type CopyResult struct {
	Files, Dirs, Symlinks int
	Bytes                 int64
}

// CopyAt writes the state of area srcID at seq into the area dstID, which is
// a different area with its own keys: every file is read from the source and
// stored again (new chunks, sealed with dstID's keys), one file in flight at
// a time and streamed, so neither the gateway's memory nor its disk holds
// more than a chunk or two of content. The destination must not hold any of
// the paths (a taken one is ErrExists), so a new, empty area is what it
// wants. The caller's access to dstID must be writable; an exclusive
// destination needs the epoch of the caller's lease in ctx (WithLeaseEpoch).
// A state with more than MaxCopyNodes entries is ErrTooLarge. A failure
// leaves what was written so far in dstID; the caller discards the area.
func (c *Client) CopyAt(ctx context.Context, srcID string, seq uint64, dstID, writer string) (CopyResult, error) {
	var res CopyResult
	if srcID == dstID {
		return res, ErrInvalidPath
	}
	src, err := c.area(ctx, srcID, false)
	if err != nil {
		return res, err
	}
	// The state at seq is built once; every file streams from its chunk ids.
	t, err := treeAtSeq(ctx, src, seq)
	if err != nil {
		return res, err
	}
	if len(t.nodes) > MaxCopyNodes { // checked before the entries are listed
		return res, fmt.Errorf("%w: the state holds %d entries, at most %d are copied", ErrTooLarge, len(t.nodes), MaxCopyNodes)
	}
	nodes := t.below("/", 0)
	dst, err := c.area(ctx, dstID, true)
	if err != nil {
		return res, err
	}
	for _, n := range nodes { // sorted by path: a directory before its entries
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if err := c.copyNode(ctx, src, dst, dstID, n, writer, &res); err != nil {
			return res, err
		}
	}
	return res, nil
}

// copyNode stores the entry n of the source tree in the destination and
// counts it in res once it is stored.
func (c *Client) copyNode(ctx context.Context, src, dst *areaState, dstID string, n Node, writer string, res *CopyResult) error {
	switch n.Type {
	case typeDir:
		if _, err := c.mkdir(ctx, dstID, n.Path, writer, n); err != nil {
			return err
		}
		res.Dirs++
	case typeSymlink:
		if err := c.copySymlink(ctx, dst, n, writer); err != nil {
			return err
		}
		res.Symlinks++
	default:
		if err := c.copyFile(ctx, src, dstID, n, writer); err != nil {
			return err
		}
		res.Files++
		res.Bytes += n.Size
	}
	return nil
}

// copyFile streams the file n of the source tree into the destination from
// its chunk ids.
func (c *Client) copyFile(ctx context.Context, src *areaState, dstID string, n Node, writer string) error {
	rc := &fileReader{ctx: ctx, c: c, st: src, ids: n.Chunks, size: n.Size}
	defer func() { _ = rc.Close() }()
	res, err := c.Write(ctx, dstID, n.Path, rc, WriteOptions{
		Exec: n.Exec, MTime: n.MTime, Writer: writer, Mode: n.Mode, UID: n.UID, GID: n.GID,
	})
	if err != nil {
		return err
	}
	if res.ConflictPath != "" { // another writer took the path meanwhile
		return ErrExists
	}
	return nil
}

// copySymlink stores the symlink n in the destination.
func (c *Client) copySymlink(ctx context.Context, dst *areaState, n Node, writer string) error {
	base, err := c.writeBase(ctx, dst, n.Path, "")
	if err != nil {
		return err
	}
	up := &upload{c: c, st: dst, seen: map[string]bool{}}
	m := Node{Path: n.Path, Type: typeSymlink, Target: n.Target, MTime: n.MTime}
	res, err := c.commitFile(ctx, dst, up, m, "", base, writer)
	if err != nil {
		return err
	}
	if res.ConflictPath != "" {
		return ErrExists
	}
	return nil
}
