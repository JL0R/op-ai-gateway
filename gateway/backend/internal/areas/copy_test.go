// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areas

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"op-ai-gateway/internal/areacrypt"
	"testing"
)

const copyDstAreaID = "far_" + "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

// copyEnv is a client of two areas on two fake storage servers.
type copyEnv struct {
	*testEnv
	dst *fakeStore
	c   *Client
}

func newCopyEnv(t *testing.T) *copyEnv {
	t.Helper()
	env := newTestEnv(t)
	dstKeys, err := areacrypt.Derive(copyDstAreaID, bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	dst := newFakeStore(t, copyDstAreaID)
	srcAcc := env.access(true)
	dstAcc := Access{
		AreaID: copyDstAreaID, Keys: dstKeys, Writable: true,
		Target: Target{BaseURL: dst.srv.URL, ServerName: "storage-dst", Secret: dst.secret},
	}
	c := New(Options{
		Resolve: func(_ context.Context, id string) (Access, error) {
			switch id {
			case testAreaID:
				return srcAcc, nil
			case copyDstAreaID:
				return dstAcc, nil
			}
			return Access{}, ErrNotFound
		},
		HTTP: func(tg Target) *http.Client {
			if tg.ServerName == "storage-dst" {
				return dst.srv.Client()
			}
			return env.fake.srv.Client()
		},
		Now: env.clock.Now,
	})
	t.Cleanup(c.Close)
	return &copyEnv{testEnv: env, dst: dst, c: c}
}

func TestCopyAtStreamsAStateIntoAnotherArea(t *testing.T) {
	e := newCopyEnv(t)
	ctx := context.Background()
	mustWrite(t, e.c, "/db/data.bin", randomBytes(t, 3<<20), WriteOptions{})
	mustWrite(t, e.c, "/run.sh", []byte("#!/bin/sh\n"), WriteOptions{Exec: true})
	if _, err := e.c.Mkdir(ctx, testAreaID, "/empty/dir", "w"); err != nil {
		t.Fatal(err)
	}
	st, err := e.c.area(ctx, testAreaID, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.c.copySymlink(ctx, st, Node{Path: "/link", Target: "run.sh"}, "w"); err != nil {
		t.Fatal(err)
	}
	seq := e.fake.headSeq()
	want := readAll(t, e.c, "/db/data.bin")
	// A later change of the source must not show in the copy of seq.
	mustWrite(t, e.c, "/later.txt", []byte("later"), WriteOptions{})

	res, err := e.c.CopyAt(ctx, testAreaID, seq, copyDstAreaID, "restore")
	if err != nil {
		t.Fatalf("CopyAt: %v", err)
	}
	if res.Files != 2 || res.Symlinks != 1 || res.Dirs < 3 || res.Bytes != int64(len(want))+10 {
		t.Fatalf("result %+v", res)
	}
	got, _, err := e.c.Open(ctx, copyDstAreaID, "/db/data.bin")
	if err != nil {
		t.Fatal(err)
	}
	defer got.Close()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(got); err != nil || !bytes.Equal(buf.Bytes(), want) {
		t.Fatalf("the copied file differs: %v", err)
	}
	if n, err := e.c.Stat(ctx, copyDstAreaID, "/run.sh"); err != nil || !n.Exec {
		t.Fatalf("exec bit lost: %+v %v", n, err)
	}
	if n, err := e.c.Stat(ctx, copyDstAreaID, "/link"); err != nil || n.Type != typeSymlink || n.Target != "run.sh" {
		t.Fatalf("symlink: %+v %v", n, err)
	}
	if _, err := e.c.Stat(ctx, copyDstAreaID, "/empty/dir"); err != nil {
		t.Fatalf("empty directory: %v", err)
	}
	if _, err := e.c.Stat(ctx, copyDstAreaID, "/later.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a later change is in the copy: %v", err)
	}
	// The destination is the new area's: a second copy meets the first.
	if _, err := e.c.CopyAt(ctx, testAreaID, seq, copyDstAreaID, "restore"); !errors.Is(err, ErrExists) {
		t.Fatalf("copy into a used area: %v, want ErrExists", err)
	}
}

func TestCopyAtRefusesTheSameAreaAndUnknownSeq(t *testing.T) {
	e := newCopyEnv(t)
	ctx := context.Background()
	mustWrite(t, e.c, "/a.txt", []byte("a"), WriteOptions{})
	if _, err := e.c.CopyAt(ctx, testAreaID, 1, testAreaID, "w"); err == nil {
		t.Fatal("a copy onto itself was accepted")
	}
	if _, err := e.c.CopyAt(ctx, testAreaID, 999, copyDstAreaID, "w"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown seq: %v, want ErrNotFound", err)
	}
}

// A CopyAt loads the source's history once, not once per file.
func TestCopyAtLoadsTheHistoryOnce(t *testing.T) {
	e := newCopyEnv(t)
	ctx := context.Background()
	for _, p := range []string{"/a.txt", "/b/c.txt", "/b/d.txt", "/e.txt", "/f.txt"} {
		mustWrite(t, e.c, p, []byte("content of "+p), WriteOptions{})
	}
	seq := e.fake.headSeq()
	before := e.fake.journalReadCount()
	res, err := e.c.CopyAt(ctx, testAreaID, seq, copyDstAreaID, "restore")
	if err != nil || res.Files != 5 {
		t.Fatalf("CopyAt: %+v, %v", res, err)
	}
	loads := e.fake.journalReadCount() - before
	if loads != 1 {
		t.Fatalf("a copy of 5 files loaded the history %d times, want once", loads)
	}
}
