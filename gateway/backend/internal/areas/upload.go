// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areas

import (
	"context"
	"errors"
	"fmt"
	"io"
	"op-ai-gateway/internal/areacrypt"
	"time"

	"golang.org/x/sync/errgroup"
)

// Upload sizing: a batch-put body stays within 16 MiB, and one missing
// check covers at most maxIDs chunks and UploadParallel batches of data.
const (
	maxBatchPut = 16 << 20
	// missingTTL is how long a missing check vouches for the chunks it
	// found: garbage collection spares a chunk for its 1 h grace after a
	// check refreshed it, so a writer re-checks after 30 min.
	missingTTL = 30 * time.Minute
)

// upload chunks and uploads one file's content.
type upload struct {
	c         *Client
	st        *areaState
	writerLen int             // the entry's writer name, for the payload bound
	ids       []string        // every chunk id, in file order
	sizes     []int64         // every chunk's plaintext size, in file order
	size      int64           // plaintext bytes
	seen      map[string]bool // distinct ids so far
	done      []string        // distinct ids already checked (and uploaded)
	// checkedAt is the time of the oldest missing check still vouching
	// for done; zero before the first.
	checkedAt time.Time
	// held is the content of the last group, kept so a re-check can
	// upload it again.
	held map[string][]byte
}

type pendingChunk struct {
	id   string
	data []byte
}

// run chunks r and uploads the chunks the server lacks, a group at a time.
func (u *upload) run(ctx context.Context, r io.Reader) error {
	ch := areacrypt.NewChunker(r, u.st.keys.Gear())
	groupLimit := int64(u.c.o.UploadParallel) * maxBatchPut
	var group []pendingChunk
	var groupBytes int64
	for {
		data, err := ch.Next(nil)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		id := u.st.keys.ChunkID(data)
		u.ids = append(u.ids, id)
		// Refuse before uploading a group whose file could never be
		// appended (earlier groups, if any, are left to GC).
		if putPayloadBound(u.writerLen, len(u.ids)) > payloadLimit {
			return ErrTooLarge
		}
		u.sizes = append(u.sizes, int64(len(data)))
		u.size += int64(len(data))
		if u.seen[id] {
			continue
		}
		u.seen[id] = true
		group = append(group, pendingChunk{id: id, data: data})
		groupBytes += int64(len(data))
		if len(group) >= maxIDs || groupBytes >= groupLimit {
			if err := u.flush(ctx, group, false); err != nil {
				return err
			}
			group, groupBytes = nil, 0
		}
	}
	return u.flush(ctx, group, true)
}

// flush checks a group against the server and uploads what it lacks.
func (u *upload) flush(ctx context.Context, group []pendingChunk, last bool) error {
	if len(group) == 0 {
		return nil
	}
	if err := u.fresh(ctx); err != nil { // keep the earlier groups vouched for
		return err
	}
	at := u.c.now()
	ids := make([]string, len(group))
	for i := range group {
		ids[i] = group[i].id
	}
	missing, err := u.missing(ctx, ids)
	if err != nil {
		return err
	}
	if u.checkedAt.IsZero() {
		u.checkedAt = at
	}
	byID := make(map[string][]byte, len(group))
	for _, p := range group {
		byID[p.id] = p.data
	}
	if err := u.put(ctx, missing, byID); err != nil {
		return err
	}
	u.done = append(u.done, ids...)
	if last {
		u.held = byID
	}
	return nil
}

// fresh re-runs the missing check over every chunk checked so far once the
// oldest check is more than missingTTL old, and uploads again what the
// server no longer holds. A chunk no longer in memory that vanished fails
// the write as unavailable; the caller may retry it.
func (u *upload) fresh(ctx context.Context) error {
	if u.checkedAt.IsZero() || u.c.now().Sub(u.checkedAt) <= missingTTL {
		return nil
	}
	at := u.c.now()
	missing, err := u.missing(ctx, u.done)
	if err != nil {
		return err
	}
	for _, id := range missing {
		if _, ok := u.held[id]; !ok {
			return fmt.Errorf("%w: uploaded content vanished before the write completed", ErrUnavailable)
		}
	}
	if err := u.put(ctx, missing, u.held); err != nil {
		return err
	}
	u.checkedAt = at
	return nil
}

// missing runs the missing check over ids in requests of at most maxIDs.
func (u *upload) missing(ctx context.Context, ids []string) ([]string, error) {
	var out []string
	for len(ids) > 0 {
		page := ids[:min(maxIDs, len(ids))]
		ids = ids[len(page):]
		m, err := u.st.tp.missing(ctx, page)
		if err != nil {
			return nil, err
		}
		out = append(out, m...)
	}
	return out, nil
}

// put seals and uploads the chunks ids (from data) in batch-puts of at most
// maxBatchPut bytes, UploadParallel in flight.
func (u *upload) put(ctx context.Context, ids []string, data map[string][]byte) error {
	var batches [][]string
	var cur []string
	size := 0
	for _, id := range ids {
		if _, ok := data[id]; !ok {
			continue // not one we asked about
		}
		n := batchFrameHeader + chunkIDLen + len(data[id]) + sealOverhead
		if len(cur) > 0 && size+n > maxBatchPut {
			batches = append(batches, cur)
			cur, size = nil, 0
		}
		cur = append(cur, id)
		size += n
	}
	if len(cur) > 0 {
		batches = append(batches, cur)
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(u.c.o.UploadParallel)
	for _, b := range batches {
		g.Go(func() error {
			var body []byte
			for _, id := range b {
				body = appendFrame(body, id, u.st.keys.SealChunk(id, data[id]))
			}
			return u.st.tp.batchPut(gctx, body)
		})
	}
	return g.Wait()
}
