// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areas

import (
	"context"
	"errors"
	"op-ai-gateway/internal/areacrypt"
	"strings"
	"testing"
	"time"
)

func TestTreeBelowDepth(t *testing.T) {
	tr := newTree()
	for _, p := range []string{"/a", "/a/b", "/a/b/c", "/ab", "/z"} {
		tr.put(Node{Path: p, FileID: p}, nil)
	}
	paths := func(ns []Node) string {
		var out []string
		for _, n := range ns {
			out = append(out, n.Path)
		}
		return strings.Join(out, ",")
	}
	for _, tc := range []struct {
		dir   string
		depth int
		want  string
	}{
		{"/", 1, "/a,/ab,/z"},
		{"/", 0, "/a,/a/b,/a/b/c,/ab,/z"},
		{"/a", 1, "/a/b"},
		{"/a", 2, "/a/b,/a/b/c"},
		{"/a/b/c", 0, ""},
	} {
		if got := paths(tr.below(tc.dir, tc.depth)); got != tc.want {
			t.Errorf("below(%q, %d) = %s, want %s", tc.dir, tc.depth, got, tc.want)
		}
	}
}

// A record that does not open is never applied in part: the tree is
// dropped, and with the bad record still in the journal no tree is served.
func TestTreeRefusesABrokenRecord(t *testing.T) {
	env := newTestEnv(t)
	a, b := env.client(false), env.client(true)
	ctx := context.Background()
	mustWrite(t, b, "/ok.txt", []byte("ok"), WriteOptions{})
	if _, err := a.Stat(ctx, testAreaID, "/ok.txt"); err != nil {
		t.Fatal(err)
	}
	fid := env.keys.FileID("/evil.txt")
	env.fake.appendRaw(fEntry{FileID: fid, NewVersionID: areacrypt.NewVersionID(), Kind: "put", Payload: []byte("not sealed at all")})
	deadline := time.Now().Add(2 * time.Second)
	for {
		_, err := a.Stat(ctx, testAreaID, "/ok.txt")
		if errors.Is(err, ErrUnavailable) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the broken record was not refused: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := env.client(false).List(ctx, testAreaID, "/", 0); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("fresh client: %v", err)
	}
}
