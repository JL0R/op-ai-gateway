// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areas

import (
	"bytes"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/areacrypt"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPayloadFieldNames(t *testing.T) {
	env := newTestEnv(t)
	n := Node{
		Path: "/a.txt", Type: typeFile, Size: 3, MTime: time.Unix(0, 0), Chunks: nil,
		FileID: env.keys.FileID("/a.txt"), VersionID: areacrypt.NewVersionID(),
	}
	e, plain, err := newPut(env.keys, &n, "", "alice")
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(plain, &fields); err != nil {
		t.Fatal(err)
	}
	want := []string{"chunks", "exec", "mtime", "path", "size", "target", "type", "writer"}
	var got []string
	for k := range fields {
		got = append(got, k)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("put payload fields %v, want %v", got, want)
	}
	if string(fields["chunks"]) != "[]" {
		t.Fatalf("an empty file's chunks = %s, want []", fields["chunks"])
	}
	if e.Kind != kindPut || e.BaseVersionID != "" || e.FileID != n.FileID {
		t.Fatalf("entry %+v", e)
	}
	d, err := newDelete(env.keys, "/a.txt", n.VersionID, "alice")
	if err != nil {
		t.Fatal(err)
	}
	dplain, err := env.keys.OpenEntry(d.FileID, d.NewVersionID, d.Payload)
	if err != nil {
		t.Fatal(err)
	}
	fields = nil
	_ = json.Unmarshal(dplain, &fields)
	if len(fields) != 2 || fields["path"] == nil || fields["writer"] == nil {
		t.Fatalf("delete payload %s", dplain)
	}
}

func TestDecodePutRefusesAMovedEntry(t *testing.T) {
	env := newTestEnv(t)
	n := Node{Path: "/secret.txt", Type: typeFile, FileID: env.keys.FileID("/secret.txt"), VersionID: areacrypt.NewVersionID()}
	_, plain, err := newPut(env.keys, &n, "", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodePut(env.keys, n.FileID, n.VersionID, plain); err != nil {
		t.Fatalf("genuine payload: %v", err)
	}
	// The same payload presented under another file id does not open.
	if _, err := decodePut(env.keys, env.keys.FileID("/other.txt"), n.VersionID, plain); !errors.Is(err, errPayload) {
		t.Fatalf("payload under another id: %v", err)
	}
	// A path that is not clean is refused even when sealed correctly.
	bad := "/a/../b"
	n2 := Node{Path: bad, Type: typeFile, FileID: env.keys.FileID(bad), VersionID: areacrypt.NewVersionID()}
	_, plain2, _ := newPut(env.keys, &n2, "", "alice")
	if _, err := decodePut(env.keys, n2.FileID, n2.VersionID, plain2); !errors.Is(err, errPayload) {
		t.Fatalf("unclean path: %v", err)
	}
	// A chunk id that is not 64 lowercase hex never reaches a URL.
	var p putPayload
	_ = json.Unmarshal(plain, &p)
	for _, bad := range []string{"../../x", strings.Repeat("A", 64), strings.Repeat("a", 63)} {
		p.Chunks = []string{bad}
		raw, _ := json.Marshal(p)
		if _, err := decodePut(env.keys, n.FileID, n.VersionID, raw); !errors.Is(err, errPayload) {
			t.Fatalf("chunk id %q: %v", bad, err)
		}
	}
}

func TestCheckpointRoundTrip(t *testing.T) {
	env := newTestEnv(t)
	tr := newTree()
	tr.seq = 42
	for _, p := range []string{"/d", "/d/a.txt", "/b.txt"} {
		typ := typeFile
		if p == "/d" {
			typ = typeDir
		}
		n := Node{Path: p, Type: typ, MTime: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), FileID: env.keys.FileID(p), VersionID: areacrypt.NewVersionID()}
		if typ == typeFile {
			n.Size, n.Chunks = 1, []string{env.keys.ChunkID([]byte("x"))}
		}
		_, plain, err := newPut(env.keys, &n, "", "w")
		if err != nil {
			t.Fatal(err)
		}
		tr.put(n, plain)
	}
	sealed, err := sealCheckpoint(env.keys, tr)
	if err != nil {
		t.Fatal(err)
	}
	got, err := openCheckpoint(env.keys, 42, sealed)
	if err != nil {
		t.Fatal(err)
	}
	if got.seq != 42 || len(got.nodes) != 3 {
		t.Fatalf("seq %d, %d nodes", got.seq, len(got.nodes))
	}
	for p, e := range tr.nodes {
		g := got.nodes[p]
		if g == nil || g.node.VersionID != e.node.VersionID || !g.node.MTime.Equal(e.node.MTime) || !bytes.Equal(g.plain, e.plain) {
			t.Fatalf("%s differs: %+v vs %+v", p, g, e)
		}
	}
	if _, err := openCheckpoint(env.keys, 43, sealed); err == nil {
		t.Fatal("a checkpoint opened under another seq")
	}
}
