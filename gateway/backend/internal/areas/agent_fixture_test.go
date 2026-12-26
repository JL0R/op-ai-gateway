// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areas

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math/rand/v2"
	"os"
	"testing"
	"time"
)

// TestWriteAgentFixture records a real gateway-written area for the
// ServerAgent's area client (server-agent/internal/areaclient). It is a
// generator, not a check: it does nothing unless AREAS_WRITE_AGENT_FIXTURE
// names the output file. Regenerate with
//
//	AREAS_WRITE_AGENT_FIXTURE=$PWD/../../server-agent/internal/areaclient/testdata/gateway-area.json \
//	  go test ./internal/areas/ -run TestWriteAgentFixture
//
// from gateway/backend, and commit the result. The key below is a test-only
// constant. The area holds a checkpoint (the compacted first half of the
// history) and a journal tail after it.
func TestWriteAgentFixture(t *testing.T) {
	out := os.Getenv("AREAS_WRITE_AGENT_FIXTURE")
	if out == "" {
		t.Skip("set AREAS_WRITE_AGENT_FIXTURE to regenerate the ServerAgent fixture")
	}
	ctx := context.Background()
	env := newTestEnv(t)
	c := env.client(true)
	mtime := time.Date(2026, 12, 20, 9, 30, 0, 123456789, time.UTC)
	big := make([]byte, 300<<10)
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range big {
		big[i] = byte(rng.Uint32())
	}
	contents := map[string][]byte{}
	write := func(path string, data []byte, base string, exec bool) {
		t.Helper()
		if _, err := c.Write(ctx, testAreaID, path, bytes.NewReader(data), WriteOptions{BaseVersion: base, Exec: exec, MTime: mtime, Writer: "gateway"}); err != nil {
			t.Fatalf("Write %s: %v", path, err)
		}
		contents[path] = data
	}
	write("/docs/a.txt", []byte("alpha\n"), "", false)
	write("/docs/big.bin", big, "", false)
	write("/notes.txt", []byte("first draft\n"), "", false)
	write("/bin/run.sh", []byte("#!/bin/sh\necho hi\n"), "", true)
	write("/docs/gone.txt", []byte("short lived\n"), "", false)
	if err := c.Delete(ctx, testAreaID, "/docs/gone.txt", "*", "gateway"); err != nil {
		t.Fatal(err)
	}
	delete(contents, "/docs/gone.txt")
	if _, err := c.Mkdir(ctx, testAreaID, "/empty/dir", "gateway"); err != nil {
		t.Fatal(err)
	}
	// Compact far in the future: the whole history so far becomes a checkpoint.
	if _, err := c.Compact(ctx, testAreaID, env.clock.Now().Add(90*24*time.Hour), DefaultRetention); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	write("/docs/b.txt", []byte("beta\n"), "", false)
	write("/notes.txt", []byte("second draft, longer\n"), "*", false)
	if err := c.Delete(ctx, testAreaID, "/docs/a.txt", "*", "gateway"); err != nil {
		t.Fatal(err)
	}
	delete(contents, "/docs/a.txt")

	recs, ckptSeq, ckpt, _ := env.fake.state()
	if ckptSeq == 0 || len(recs) == 0 || recs[0].Seq != ckptSeq+1 {
		t.Fatalf("want a checkpoint followed by a journal tail, got checkpoint %d, %d records", ckptSeq, len(recs))
	}
	nodes, err := c.List(ctx, testAreaID, "/", 0)
	if err != nil {
		t.Fatal(err)
	}
	fx := agentFixture{
		AreaID: testAreaID, DEKHex: hex.EncodeToString(bytes.Repeat([]byte{7}, 32)),
		CheckpointSeq: ckptSeq, Checkpoint: ckpt,
		HeadSeq: recs[len(recs)-1].Seq, OldestSeq: ckptSeq + 1,
		Chunks: map[string][]byte{}, SHA256: map[string]string{},
	}
	for _, r := range recs {
		fx.Records = append(fx.Records, toWire(t, r))
	}
	env.fake.mu.Lock()
	for id, b := range env.fake.chunks {
		fx.Chunks[id] = b
	}
	env.fake.mu.Unlock()
	for p, b := range contents {
		sum := sha256.Sum256(b)
		fx.SHA256[p] = hex.EncodeToString(sum[:])
	}
	for _, n := range nodes {
		fx.Expected = append(fx.Expected, fixtureNode{
			Path: n.Path, Type: n.Type, Size: n.Size, Exec: n.Exec, MTime: n.MTime, Target: n.Target,
			VersionID: n.VersionID, FileID: n.FileID, Chunks: n.Chunks, Sizes: n.Sizes,
		})
	}
	b, err := json.MarshalIndent(fx, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

// agentFixture is the file the ServerAgent's TestTreeFromGatewayWrittenArea
// replays: the sealed checkpoint, the journal tail and every chunk of the
// area as the storage server held them, plus what the gateway client saw (SHA256 is the digest of each live
// file's content).
type agentFixture struct {
	AreaID        string            `json:"area_id"`
	DEKHex        string            `json:"dek_hex"`
	CheckpointSeq uint64            `json:"checkpoint_seq"`
	Checkpoint    []byte            `json:"checkpoint"`
	HeadSeq       uint64            `json:"head_seq"`
	OldestSeq     uint64            `json:"oldest_seq"`
	Records       []wireRecord      `json:"records"`
	Chunks        map[string][]byte `json:"chunks"`
	SHA256        map[string]string `json:"sha256"`
	Expected      []fixtureNode     `json:"expected"`
}

type fixtureNode struct {
	Path      string    `json:"path"`
	Type      string    `json:"type"`
	Size      int64     `json:"size"`
	Exec      bool      `json:"exec"`
	MTime     time.Time `json:"mtime"`
	Target    string    `json:"target"`
	VersionID string    `json:"version_id"`
	FileID    string    `json:"file_id"`
	Chunks    []string  `json:"chunks"`
	Sizes     []int64   `json:"sizes"`
}
