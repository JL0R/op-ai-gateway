// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"strings"
	"testing"
	"time"
)

// TestSSEParserSplitsAtEveryBoundary: an event end split across two chunks at
// any position is still found, for LF and CRLF line ends.
func TestSSEParserSplitsAtEveryBoundary(t *testing.T) {
	for _, stream := range []string{
		"event: a\ndata: one\n\n: comment\n\ndata: two\ndata: lines\n\n",
		"event: a\r\ndata: one\r\n\r\n: comment\r\n\r\ndata: two\r\ndata: lines\r\n\r\n",
	} {
		for cut := 0; cut <= len(stream); cut++ {
			var p sseParser
			a, err := p.push([]byte(stream[:cut]))
			if err != nil {
				t.Fatal(err)
			}
			b, err := p.push([]byte(stream[cut:]))
			if err != nil {
				t.Fatal(err)
			}
			got := append(a, b...)
			if len(got) != 2 || got[0].event != "a" || string(got[0].data) != "one" || string(got[1].data) != "two\nlines" {
				t.Fatalf("cut %d of %q: frames %+v", cut, stream, got)
			}
			if rest := p.flush(); rest != nil {
				t.Fatalf("cut %d: left over %+v", cut, rest)
			}
		}
	}
}

// TestSSEParserLargeFrameIsLinear: a frame that grows in small chunks is not
// rescanned from its start on every chunk (7 MiB in 256-byte chunks scanned
// about 200 GB before).
func TestSSEParserLargeFrameIsLinear(t *testing.T) {
	var p sseParser
	chunk := []byte(strings.Repeat("x", 256))
	start := time.Now()
	if _, err := p.push([]byte("data: ")); err != nil {
		t.Fatal(err)
	}
	for range (7 << 20) / len(chunk) {
		if _, err := p.push(chunk); err != nil {
			t.Fatal(err)
		}
	}
	frames, err := p.push([]byte("\n\n"))
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("a 7 MiB frame in 256-byte chunks took %v", took)
	}
	if err != nil || len(frames) != 1 || len(frames[0].data) != 7<<20 {
		t.Fatalf("frames %d, err %v", len(frames), err)
	}
}
