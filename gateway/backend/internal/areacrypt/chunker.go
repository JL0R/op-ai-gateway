// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areacrypt

import (
	"bufio"
	"errors"
	"io"
)

// Chunk size bounds of the content-defined chunker. The ServerAgent copy must
// cut at the same boundaries, so these and the masks are part of the format.
const (
	MinChunk = 256 << 10
	AvgChunk = 1 << 20
	MaxChunk = 4 << 20
)

// Normalized-chunking masks as in the FastCDC paper: the bits are spread
// over the 64-bit fingerprint (bit 63-i*64/n for i < n). maskS has 22 one-bits
// and applies below AvgChunk, maskL has 18 and applies from AvgChunk on.
const (
	maskS uint64 = 0xa4924924a4924924
	maskL uint64 = 0x9122448891224488
)

// Chunker splits a stream into content-defined chunks. The gear table is
// keyed per area, so boundaries do not leak across areas.
type Chunker struct {
	r    *bufio.Reader
	gear *[256]uint64
}

// NewChunker reads r through a 4 MiB buffer and cuts with the given gear table.
func NewChunker(r io.Reader, gear *[256]uint64) *Chunker {
	return &Chunker{r: bufio.NewReaderSize(r, MaxChunk), gear: gear}
}

// Next returns the next chunk, reusing buf when its capacity allows (cap of
// at least MaxChunk avoids any allocation). It returns io.EOF after the last
// chunk; an empty input has no chunks.
func (c *Chunker) Next(buf []byte) ([]byte, error) {
	data, err := c.r.Peek(MaxChunk)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(data) == 0 {
		return nil, io.EOF
	}
	n := c.cut(data)
	buf = append(buf[:0], data[:n]...)
	if _, err := c.r.Discard(n); err != nil {
		return nil, err
	}
	return buf, nil
}

// cut returns the length of the first chunk of data (len(data) <= MaxChunk).
func (c *Chunker) cut(data []byte) int {
	n := len(data)
	if n <= MinChunk {
		return n
	}
	var fp uint64
	for i := MinChunk; i < n; i++ {
		fp = (fp << 1) + c.gear[data[i]]
		mask := maskS
		if i+1 >= AvgChunk {
			mask = maskL
		}
		if fp&mask == 0 {
			return i + 1
		}
	}
	return n
}
