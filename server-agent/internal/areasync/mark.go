// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areasync

import (
	"context"
	"errors"
	"op-ai-server-agent/internal/areaclient"
)

// Mark puts a snapshot mark of kind (areaclient.SnapshotAuto or
// SnapshotNamed) and consistency state (SnapshotClean, SnapshotPaused or
// SnapshotTorn) at the area's head, under the copy's lease epoch, and returns
// the marked seq. An empty area (head 0) gets no mark: the answer is 0 and
// nil. Only an exclusive area takes marks (areaclient.ErrNotExclusive
// otherwise), and only from the current lease holder (ErrFenced).
//
// The head is read right before the mark: called after a Push of the only
// writer, it is that push's last append. The caller marks a pushed seq before
// it starts the next append, so a compaction planned meanwhile sees the mark
// below a head that no longer moves.
func (c *Copy) Mark(ctx context.Context, kind, state string) (uint64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.begin(); err != nil {
		return 0, err
	}
	var seq uint64
	err := c.refreshTree(ctx)
	if err == nil && c.tree != nil {
		seq = c.tree.Seq
	}
	if err == nil && seq > 0 {
		m := areaclient.Snapshot{Seq: seq, Kind: kind, State: state}
		err = c.do(ctx, func(cl *areaclient.Client) error { return cl.PutSnapshot(ctx, m, c.epoch()) })
	}
	c.finish(err, nil)
	if err != nil {
		return 0, err
	}
	return seq, nil
}

// BaseSeq is the journal seq the copy's view of the area is at: what its last
// pull or push brought it to (0 before the first load). A kept working copy
// records it, so a later start can tell whether the area was restored since.
func (c *Copy) BaseSeq() uint64 { return c.treeSeq() }

// ReadSnapshots returns the snapshot marks of the area s describes, ascending
// by seq, from its first reachable target, without opening a working copy
// (a start reads them before it decides what to do with a kept one).
func ReadSnapshots(ctx context.Context, s Spec) ([]areaclient.Snapshot, error) {
	clients, err := clientsOf(s)
	if err != nil {
		return nil, err
	}
	for _, cl := range clients {
		marks, _, err := cl.Snapshots(ctx)
		if !errors.Is(err, areaclient.ErrUnavailable) || ctx.Err() != nil {
			return marks, err
		}
	}
	return nil, areaclient.ErrUnavailable
}
