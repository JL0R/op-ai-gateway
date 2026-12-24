// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areacrypt

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"testing"
)

func randomData(seed uint64, n int) []byte {
	b := make([]byte, n)
	rng := rand.New(rand.NewPCG(seed, seed))
	for i := 0; i < n; i += 8 {
		v := rng.Uint64()
		for j := 0; j < 8 && i+j < n; j++ {
			b[i+j] = byte(v >> (8 * j))
		}
	}
	return b
}

// chunkAll returns every chunk of data (copied) cut with gear.
func chunkAll(t *testing.T, data []byte, gear *[256]uint64) [][]byte {
	t.Helper()
	c := NewChunker(bytes.NewReader(data), gear)
	buf := make([]byte, 0, MaxChunk)
	var out [][]byte
	for {
		ch, err := c.Next(buf)
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, append([]byte(nil), ch...))
	}
}

func TestChunkerBounds(t *testing.T) {
	data := randomData(7, 64<<20)
	chunks := chunkAll(t, data, mustKeys(t, "far_a").Gear())
	var joined []byte
	for i, ch := range chunks {
		if i < len(chunks)-1 && (len(ch) < MinChunk || len(ch) > MaxChunk) {
			t.Fatalf("chunk %d has %d bytes", i, len(ch))
		}
		joined = append(joined, ch...)
	}
	if !bytes.Equal(joined, data) {
		t.Fatal("concatenation differs from input")
	}
	mean := float64(len(data)) / float64(len(chunks))
	if mean < 0.6*(1<<20) || mean > 1.6*(1<<20) {
		t.Fatalf("mean chunk %.0f bytes outside 0.6-1.6 MiB", mean)
	}
}

func TestChunkerSmallAndEmpty(t *testing.T) {
	g := mustKeys(t, "far_a").Gear()
	if _, err := NewChunker(bytes.NewReader(nil), g).Next(nil); !errors.Is(err, io.EOF) {
		t.Fatalf("empty: err = %v, want EOF", err)
	}
	if got := chunkAll(t, randomData(1, 100<<10), g); len(got) != 1 || len(got[0]) != 100<<10 {
		t.Fatalf("100 KiB gave %d chunks", len(got))
	}
}

func TestChunkerShiftResistance(t *testing.T) {
	k := mustKeys(t, "far_a")
	orig := randomData(3, 32<<20)
	const at = 5 << 20
	edited := append(append(append([]byte(nil), orig[:at]...), []byte("0123456789")...), orig[at:]...)
	ids := func(data []byte) map[string]bool {
		m := map[string]bool{}
		for _, ch := range chunkAll(t, data, k.Gear()) {
			m[k.ChunkID(ch)] = true
		}
		return m
	}
	a, b := ids(orig), ids(edited)
	changed := 0
	for id := range b {
		if !a[id] {
			changed++
		}
	}
	if changed > 3 {
		t.Fatalf("%d of %d chunks changed after a 10-byte insert", changed, len(b))
	}
}

func TestChunkerKeyed(t *testing.T) {
	data := randomData(5, 8<<20)
	sizes := func(area string) []int {
		var s []int
		for _, ch := range chunkAll(t, data, mustKeys(t, area).Gear()) {
			s = append(s, len(ch))
		}
		return s
	}
	a, b := sizes("far_a"), sizes("far_b")
	same := len(a) == len(b)
	for i := 0; same && i < len(a); i++ {
		same = a[i] == b[i]
	}
	if same {
		t.Fatal("different gear tables gave identical boundaries")
	}
}

// chunkerVectors pins the boundaries of a fixed input so the ServerAgent copy
// cuts at the same offsets.
type chunkerVectors struct {
	Seed       uint64 `json:"seed"`
	Size       int    `json:"size"`
	Boundaries []int  `json:"boundaries"`
}

func boundaries(t *testing.T, data []byte, gear *[256]uint64) []int {
	var out []int
	end := 0
	for _, ch := range chunkAll(t, data, gear) {
		end += len(ch)
		out = append(out, end)
	}
	return out
}

func TestChunkerVectors(t *testing.T) {
	const path = "testdata/vectors.json"
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var v vectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	dek, _ := hex.DecodeString(v.DEKHex)
	k, err := Derive(v.AreaID, dek)
	if err != nil {
		t.Fatal(err)
	}
	const seed, size = 1, 16 << 20
	got := boundaries(t, randomData(seed, size), k.Gear())
	if os.Getenv("AREACRYPT_WRITE_VECTORS") == "1" {
		v.Chunker = &chunkerVectors{Seed: seed, Size: size, Boundaries: got}
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	w := v.Chunker
	if w == nil || w.Seed != seed || w.Size != size {
		t.Fatalf("vectors.json lacks the chunker vector: %+v", w)
	}
	if len(got) != len(w.Boundaries) {
		t.Fatalf("got %d boundaries, want %d", len(got), len(w.Boundaries))
	}
	for i := range got {
		if got[i] != w.Boundaries[i] {
			t.Fatalf("boundary %d = %d, want %d", i, got[i], w.Boundaries[i])
		}
	}
}
