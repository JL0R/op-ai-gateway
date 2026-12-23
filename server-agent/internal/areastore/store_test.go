// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areastore

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// cid is a chunk id (64 lowercase hex) derived from name.
func cid(name string) string {
	sum := sha256.Sum256([]byte("chunk:" + name))
	return hex.EncodeToString(sum[:])
}

func putChunk(t *testing.T, s *Store, id string, body []byte, quota int64) {
	t.Helper()
	if err := s.PutChunk(id, bytes.NewReader(body), int64(len(body)), quota); err != nil {
		t.Fatalf("PutChunk(%s): %v", id[:8], err)
	}
}

func chunkMTime(t *testing.T, dir, id string) time.Time {
	t.Helper()
	fi, err := os.Stat(filepath.Join(dir, testArea, "chunks", id[:2], id))
	if err != nil {
		t.Fatal(err)
	}
	return fi.ModTime()
}

func TestOpenValidatesAreaID(t *testing.T) {
	for _, id := range []string{"", "far_", "far_0123", "FAR_0123456789abcdef0123456789abcdef", "far_0123456789ABCDEF0123456789abcdef", "../x"} {
		if _, err := Open(t.TempDir(), id, nil); !errors.Is(err, ErrInvalid) {
			t.Errorf("Open(%q): %v, want ErrInvalid", id, err)
		}
	}
}

func TestChunkRoundTrip(t *testing.T) {
	s, dir, c := newStore(t)
	id := cid("one")
	body := []byte("sealed chunk bytes")
	putChunk(t, s, id, body, 0)

	f, size, err := s.GetChunk(id)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(f)
	_ = f.Close()
	if size != int64(len(body)) || !bytes.Equal(got, body) {
		t.Fatalf("GetChunk = %q (%d)", got, size)
	}
	if _, _, err := s.GetChunk(cid("absent")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetChunk(absent): %v", err)
	}
	if _, _, err := s.GetChunk("../../meta.json"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("GetChunk(bad id): %v", err)
	}

	// A repeated put is idempotent and only refreshes the mtime.
	first := chunkMTime(t, dir, id)
	c.add(time.Hour)
	if err := s.PutChunk(id, strings.NewReader("other"), 5, 0); err != nil {
		t.Fatal(err)
	}
	if m := chunkMTime(t, dir, id); !m.After(first) {
		t.Fatalf("mtime not refreshed: %v -> %v", first, m)
	}
	if u := s.Usage(); u.ChunkCount != 1 || u.StoredBytes != int64(len(body)) {
		t.Fatalf("usage = %+v", u)
	}

	// A short body is refused and leaves nothing behind.
	if err := s.PutChunk(cid("short"), strings.NewReader("abc"), 10, 0); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("short body: %v", err)
	}
	if err := s.PutChunk(cid("big"), strings.NewReader(""), MaxChunkSize+1, 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("oversized chunk: %v", err)
	}
	if m, _ := s.Missing([]string{cid("short")}); len(m) != 1 {
		t.Fatalf("short chunk present: %v", m)
	}
}

func TestMissingAndListChunks(t *testing.T) {
	s, dir, c := newStore(t)
	ids := []string{cid("a"), cid("b"), cid("c"), cid("d"), cid("e")}
	for _, id := range ids {
		putChunk(t, s, id, []byte(id), 0)
	}
	before := chunkMTime(t, dir, ids[0])
	c.add(time.Minute)
	missing, err := s.Missing([]string{ids[0], cid("x"), ids[1], cid("y")})
	if err != nil {
		t.Fatal(err)
	}
	if len(missing) != 2 || missing[0] != cid("x") || missing[1] != cid("y") {
		t.Fatalf("missing = %v", missing)
	}
	if m := chunkMTime(t, dir, ids[0]); !m.After(before) {
		t.Fatalf("Missing did not refresh the mtime")
	}
	if _, err := s.Missing([]string{"nothex"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Missing(bad id): %v", err)
	}

	var listed []string
	after := ""
	for {
		page, next, err := s.ListChunks(after, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, ci := range page {
			listed = append(listed, ci.ID)
			if ci.Size != int64(len(ci.ID)) || ci.MTime.IsZero() {
				t.Fatalf("chunk info = %+v", ci)
			}
		}
		if next == "" {
			break
		}
		after = next
	}
	if len(listed) != len(ids) {
		t.Fatalf("listed %d chunks, want %d", len(listed), len(ids))
	}
	for i := 1; i < len(listed); i++ {
		if listed[i-1] >= listed[i] {
			t.Fatalf("list not ordered: %v", listed)
		}
	}
}

func TestQuotaRefusesChunksNotAppends(t *testing.T) {
	s, _, _ := newStore(t)
	mustAppend(t, s, put("a", "", "a1"))

	big := make([]byte, 2048)
	if err := s.PutChunk(cid("big"), bytes.NewReader(big), int64(len(big)), 1024); !errors.Is(err, ErrQuota) {
		t.Fatalf("2 KiB chunk under a 1 KiB quota: %v, want ErrQuota", err)
	}
	if err := s.PutCheckpoint(1, bytes.NewReader(big), int64(len(big)), 1024); !errors.Is(err, ErrQuota) {
		t.Fatalf("checkpoint over quota: %v, want ErrQuota", err)
	}
	// Quota 0 is unlimited.
	putChunk(t, s, cid("big"), big, 0)
	// Over quota now, but a delete append still succeeds.
	if u := s.Usage(); u.StoredBytes <= 1024 {
		t.Fatalf("stored = %d", u.StoredBytes)
	}
	mustAppend(t, s, del("a", "a1", "a2"))
	// An already stored chunk is accepted (mtime refresh) even over quota.
	if err := s.PutChunk(cid("big"), bytes.NewReader(big), int64(len(big)), 1024); err != nil {
		t.Fatalf("idempotent put over quota: %v", err)
	}
}

func TestNoSpace(t *testing.T) {
	old := freeSpace
	freeSpace = func(string) (uint64, error) { return 1 << 20, nil }
	t.Cleanup(func() { freeSpace = old })

	s, _, _ := newStore(t)
	if err := s.PutChunk(cid("a"), strings.NewReader("abc"), 3, 0); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("PutChunk on a full volume: %v, want ErrNoSpace", err)
	}
	mustAppend(t, s, put("a", "", "a1"))
	if err := s.PutCheckpoint(1, strings.NewReader("abc"), 3, 0); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("PutCheckpoint on a full volume: %v, want ErrNoSpace", err)
	}
}

func TestDeleteChunksHonoursMTimeCutoff(t *testing.T) {
	s, _, c := newStore(t)
	old, fresh := cid("old"), cid("fresh")
	putChunk(t, s, old, []byte("old"), 0)
	putChunk(t, s, fresh, []byte("fresh"), 0)

	c.add(2 * time.Hour)
	cutoff := c.now().Add(-time.Hour)
	// The writer's missing check refreshes fresh after the cutoff.
	if m, err := s.Missing([]string{fresh}); err != nil || len(m) != 0 {
		t.Fatalf("Missing: %v %v", m, err)
	}
	deleted, keptRecent, err := s.DeleteChunks([]string{old, fresh, cid("absent")}, cutoff)
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 1 || keptRecent != 1 {
		t.Fatalf("deleted=%d keptRecent=%d, want 1 and 1", deleted, keptRecent)
	}
	if m, _ := s.Missing([]string{old, fresh}); len(m) != 1 || m[0] != old {
		t.Fatalf("missing after delete = %v", m)
	}
	if u := s.Usage(); u.ChunkCount != 1 || u.StoredBytes != int64(len("fresh")) {
		t.Fatalf("usage = %+v", u)
	}
	if _, _, err := s.DeleteChunks([]string{"bad"}, cutoff); !errors.Is(err, ErrInvalid) {
		t.Fatalf("DeleteChunks(bad id): %v", err)
	}
}

func TestCheckpoints(t *testing.T) {
	s, _, _ := newStore(t)
	if _, _, _, err := s.LatestCheckpoint(); !errors.Is(err, ErrNotFound) {
		t.Fatalf("LatestCheckpoint on empty: %v", err)
	}
	if err := s.PutCheckpoint(1, strings.NewReader("x"), 1, 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("checkpoint past head: %v", err)
	}
	mustAppend(t, s, put("a", "", "a1"))
	mustAppend(t, s, put("b", "", "b1"), put("c", "", "c1"))
	mustAppend(t, s, put("d", "", "d1"))
	if err := s.PutCheckpoint(2, strings.NewReader("tree at 2"), 9, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.PutCheckpoint(1, strings.NewReader("tree 1"), 6, 0); err != nil {
		t.Fatal(err)
	}
	seq, f, size, err := s.LatestCheckpoint()
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(f)
	_ = f.Close()
	if seq != 2 || size != 9 || string(got) != "tree at 2" {
		t.Fatalf("latest = %d %d %q", seq, size, got)
	}
	u := s.Usage()
	if u.CheckpointSeq != 2 || u.EntriesSinceCheckpoint != 1 || u.HeadSeq != 3 || u.OldestSeq != 1 {
		t.Fatalf("usage = %+v", u)
	}
	// Replacing a checkpoint keeps the byte count right.
	if err := s.PutCheckpoint(2, strings.NewReader("t2"), 2, 0); err != nil {
		t.Fatal(err)
	}
	if u2 := s.Usage(); u2.StoredBytes != u.StoredBytes-7 {
		t.Fatalf("stored after replace = %d, want %d", u2.StoredBytes, u.StoredBytes-7)
	}
}

func TestUsageSurvivesReopenAndPurge(t *testing.T) {
	dir := t.TempDir()
	c := newClock()
	s := openStore(t, dir, c)
	putChunk(t, s, cid("a"), []byte("aaaa"), 0)
	putChunk(t, s, cid("b"), []byte("bb"), 0)
	mustAppend(t, s, put("a", "", "a1"))
	mustAppend(t, s, put("b", "", "b1"))
	if err := s.PutCheckpoint(1, strings.NewReader("ck"), 2, 0); err != nil {
		t.Fatal(err)
	}
	u := s.Usage()
	_ = s.Close()

	// A temp file a crash left is swept at open.
	stray := filepath.Join(dir, testArea, "chunks", cid("c")[:2], "."+cid("c")+".tmp-abc")
	_ = os.MkdirAll(filepath.Dir(stray), 0o700)
	if err := os.WriteFile(stray, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}

	s = openStore(t, dir, c)
	if got := s.Usage(); got != u {
		t.Fatalf("usage after reopen = %+v, want %+v", got, u)
	}
	if u.ChunkCount != 2 || u.StoredBytes <= 6+2 || u.EntriesSinceCheckpoint != 1 {
		t.Fatalf("usage = %+v", u)
	}
	if _, err := os.Stat(stray); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stray temp file kept: %v", err)
	}

	if err := s.Purge(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, testArea)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("area dir after purge: %v", err)
	}
	if _, _, err := s.Append([]Entry{put("x", "", "x1")}); !errors.Is(err, ErrClosed) {
		t.Fatalf("Append after purge: %v", err)
	}
}

func TestOpenRefusesForeignArea(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, testArea, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	other := "far_ffffffffffffffffffffffffffffffff"
	if err := os.Rename(filepath.Join(dir, testArea), filepath.Join(dir, other)); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir, other, nil); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Open with a foreign meta.json: %v, want ErrCorrupt", err)
	}
}

func TestConcurrentPutChunkNeverExceedsQuota(t *testing.T) {
	s, _, _ := newStore(t)
	const size, fits, workers = 100, 10, 50
	const quota = size * fits
	body := bytes.Repeat([]byte{'x'}, size)
	var mu sync.Mutex
	stored, refused := 0, 0
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			err := s.PutChunk(cid(fmt.Sprint(i)), bytes.NewReader(body), size, quota)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				stored++
			case errors.Is(err, ErrQuota):
				refused++
			default:
				t.Errorf("PutChunk: %v, want nil or ErrQuota", err)
			}
		})
	}
	wg.Wait()
	u := s.Usage()
	if u.StoredBytes > quota {
		t.Fatalf("stored %d bytes past the quota of %d", u.StoredBytes, quota)
	}
	if stored != fits || refused != workers-fits || u.ChunkCount != fits {
		t.Fatalf("stored=%d refused=%d chunks=%d, want %d, %d, %d", stored, refused, u.ChunkCount, fits, workers-fits, fits)
	}
}
