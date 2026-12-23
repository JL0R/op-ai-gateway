// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areas

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"op-ai-gateway/internal/areacrypt"
	"strings"
	"testing"
	"time"
)

// deepDir returns a directory path of exactly n bytes (n >= 2).
func deepDir(n int) string {
	var b strings.Builder
	for b.Len() < n {
		seg := min(200, n-b.Len()-1)
		if seg < 1 { // never leave a 1-byte tail without a name
			break
		}
		b.WriteString("/" + strings.Repeat("d", seg))
	}
	return b.String()
}

// raceToConflict makes bob lose a write race on path against alice.
func raceToConflict(t *testing.T, env *testEnv, path string) (WriteResult, error) {
	t.Helper()
	alice, bob := env.client(true), env.client(true)
	base := mustWrite(t, alice, path, []byte("v1"), WriteOptions{Writer: "alice"})
	if _, err := bob.Stat(context.Background(), testAreaID, path); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, alice, path, []byte("alice"), WriteOptions{BaseVersion: base.Node.VersionID, Writer: "alice"})
	return bob.Write(context.Background(), testAreaID, path, strings.NewReader("bob"),
		WriteOptions{BaseVersion: base.Node.VersionID, Writer: "bob"})
}

func TestConflictCopyNearPathLimit(t *testing.T) {
	env := newTestEnv(t)
	dir := deepDir(3900)
	path := dir + "/" + strings.Repeat("n", 4090-len(dir)-1-4) + ".txt"
	if _, err := CleanPath(path); err != nil || len(path) != 4090 {
		t.Fatalf("fixture: %d bytes, %v", len(path), err)
	}
	res, err := raceToConflict(t, env, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := CleanPath(res.ConflictPath); err != nil || len(res.ConflictPath) > maxPath {
		t.Fatalf("conflict path of %d bytes: %v", len(res.ConflictPath), err)
	}
	if !strings.HasSuffix(res.ConflictPath, " (conflict bob 2026-12-22 101500 UTC).txt") || parentOf(res.ConflictPath) != dir {
		t.Fatalf("conflict path %q", res.ConflictPath[len(dir):])
	}
	// The area still loads, and the copy is there.
	if got := string(readAll(t, env.client(false), res.ConflictPath)); got != "bob" {
		t.Fatalf("copy = %q", got)
	}

	// A directory too deep for any conflict suffix: the write is refused and
	// nothing invalid is appended.
	env2 := newTestEnv(t)
	tight := deepDir(4070) + "/x"
	res, err = raceToConflict(t, env2, tight)
	if !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("no room for a conflict name: %+v %v", res, err)
	}
	if got := string(readAll(t, env2.client(false), tight)); got != "alice" {
		t.Fatalf("file = %q", got)
	}
}

func TestMoveRefusesTooLongDestination(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(true)
	ctx := context.Background()
	child := "/d" + deepDir(4000) + "/f"
	mustWrite(t, c, child, []byte("deep"), WriteOptions{})
	_, _, appendsBefore, _ := env.fake.counters()
	if _, err := c.Move(ctx, testAreaID, "/d", "/"+strings.Repeat("e", 100), "alice"); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("move past 4096 bytes: %v", err)
	}
	if _, _, appendsAfter, _ := env.fake.counters(); appendsAfter != appendsBefore {
		t.Fatalf("%d appends before the refusal", appendsAfter-appendsBefore)
	}
	if got := string(readAll(t, env.client(false), child)); got != "deep" {
		t.Fatalf("source = %q", got)
	}
	// A rename that keeps every path within the limit still works.
	if _, err := c.Move(ctx, testAreaID, "/d", "/e", "alice"); err != nil {
		t.Fatal(err)
	}
}

func TestOversizedEntryRefusedBeforeUpload(t *testing.T) {
	old := payloadLimit
	payloadLimit = putPayloadBound(len("alice"), 2)
	t.Cleanup(func() { payloadLimit = old })
	env := newTestEnv(t)
	c := env.client(true)
	if _, err := c.Stat(context.Background(), testAreaID, "/"); err != nil {
		t.Fatal(err)
	}
	_, missingBefore, appendsBefore, storedBefore := env.fake.counters()
	_, err := c.Write(context.Background(), testAreaID, "/huge.bin", bytes.NewReader(randomBytes(t, 9<<20)), WriteOptions{Writer: "alice"})
	if !errors.Is(err, ErrTooLarge) || Code(err) != "files.too_large" {
		t.Fatalf("oversized entry: %v", err)
	}
	_, missing, appends, stored := env.fake.counters()
	if missing != missingBefore || appends != appendsBefore || stored != storedBefore {
		t.Fatalf("requests before the refusal: missing %d, appends %d, stored %d",
			missing-missingBefore, appends-appendsBefore, stored-storedBefore)
	}
	// A small file still fits.
	mustWrite(t, c, "/small.bin", []byte("x"), WriteOptions{Writer: "alice"})
}

func TestNegativeRangeIsCoded(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(true)
	mustWrite(t, c, "/f", []byte("abc"), WriteOptions{})
	for _, r := range [][2]int64{{-1, 1}, {0, -1}} {
		if _, _, err := c.ReadRange(context.Background(), testAreaID, "/f", r[0], r[1]); Code(err) != "files.invalid_range" {
			t.Fatalf("ReadRange(%d, %d): %v", r[0], r[1], err)
		}
	}
}

func TestStarWriteFallsBackToConflictCopy(t *testing.T) {
	env := newTestEnv(t)
	alice, bob := env.client(true), env.client(true)
	ctx := context.Background()
	mustWrite(t, alice, "/f.txt", []byte("v1"), WriteOptions{Writer: "alice"})
	if _, err := bob.Stat(ctx, testAreaID, "/f.txt"); err != nil {
		t.Fatal(err)
	}
	env.fake.hold(true)
	mustWrite(t, alice, "/f.txt", []byte("v2"), WriteOptions{BaseVersion: "*", Writer: "alice"})
	// Bob's first append is refused (stale tree); before his retry another
	// writer moves the head again, so the retry is refused too.
	calls := 0
	env.fake.mu.Lock()
	env.fake.beforeAppend = func() {
		if calls++; calls == 2 {
			fid := env.keys.FileID("/f.txt")
			env.fake.mu.Lock()
			base := env.fake.heads[fid].version
			env.fake.mu.Unlock()
			n := Node{Path: "/f.txt", Type: typeFile, MTime: time.Now(), FileID: fid, VersionID: areacrypt.NewVersionID()}
			e, _, err := newPut(env.keys, &n, base, "eve")
			if err != nil {
				t.Error(err)
				return
			}
			env.fake.appendRaw(fEntry(e))
		}
	}
	env.fake.mu.Unlock()
	res, err := bob.Write(ctx, testAreaID, "/f.txt", strings.NewReader("bob"), WriteOptions{BaseVersion: "*", Writer: "bob"})
	env.fake.hold(false)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 3 || res.ConflictPath != "/f (conflict bob 2026-12-22 101500 UTC).txt" {
		t.Fatalf("%d appends, result %+v", calls, res)
	}
	reader := env.client(false)
	if got := string(readAll(t, reader, "/f.txt")); got != "" { // eve's empty version
		t.Fatalf("f.txt = %q", got)
	}
	if got := string(readAll(t, reader, res.ConflictPath)); got != "bob" {
		t.Fatalf("copy = %q", got)
	}
}

// A storage server that accepts and never answers must not hold readers
// past their own deadline.
func TestStalledLoadHonoursReaderDeadline(t *testing.T) {
	env := newTestEnv(t)
	env.fake.mu.Lock()
	env.fake.stall = make(chan struct{})
	env.fake.mu.Unlock()
	t.Cleanup(func() { close(env.fake.stall) })
	c := env.client(false)
	// Create the area without loading it, and let its subscription start
	// the (stalling) load, so the readers below have to wait for it.
	if _, err := c.area(context.Background(), testAreaID, false); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for env.fake.checkpointWaiters() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the subscription never started its load")
		}
		time.Sleep(5 * time.Millisecond)
	}
	for range 2 {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		start := time.Now()
		_, err := c.Stat(ctx, testAreaID, "/x")
		cancel()
		if took := time.Since(start); took > time.Second {
			t.Fatalf("Stat took %v", took)
		}
		if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, ErrUnavailable) {
			t.Fatalf("stalled load: %v", err)
		}
	}
}

// Without a caller deadline the stall watchdog ends the load.
func TestStalledLoadIsCutByWatchdog(t *testing.T) {
	old := requestIdle
	requestIdle = 150 * time.Millisecond
	t.Cleanup(func() { requestIdle = old }) // runs after the clients closed
	env := newTestEnv(t)
	env.fake.mu.Lock()
	env.fake.stall = make(chan struct{})
	env.fake.mu.Unlock()
	t.Cleanup(func() { close(env.fake.stall) })
	c := env.client(false)
	start := time.Now()
	_, err := c.Stat(context.Background(), testAreaID, "/x")
	if !errors.Is(err, ErrUnavailable) || time.Since(start) > 2*time.Second {
		t.Fatalf("stalled load: %v after %v", err, time.Since(start))
	}
}

// throttledTransport hands the request body to the real transport in small
// pieces with a pause before each, like a slow link: no kernel buffer
// hides the pace, so the client sees exactly the progress the "link"
// makes. After stopAfter bytes (if > 0) it stops taking the body at all.
type throttledTransport struct {
	next      http.RoundTripper
	piece     int
	pause     time.Duration
	stopAfter int
}

func (t *throttledTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil && req.Body != http.NoBody {
		req = req.Clone(req.Context())
		req.Body = &throttledBody{rc: req.Body, t: t, ctx: req.Context()}
	}
	return t.next.RoundTrip(req)
}

type throttledBody struct {
	rc   io.ReadCloser
	t    *throttledTransport
	ctx  context.Context
	sent int
}

func (b *throttledBody) Read(p []byte) (int, error) {
	if b.t.stopAfter > 0 && b.sent >= b.t.stopAfter {
		<-b.ctx.Done()
		return 0, b.ctx.Err()
	}
	select {
	case <-time.After(b.t.pause):
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	}
	n, err := b.rc.Read(p[:min(len(p), b.t.piece)])
	b.sent += n
	return n, err
}

func (b *throttledBody) Close() error { return b.rc.Close() }

func shortWatchdog(t *testing.T, d time.Duration) {
	old := requestIdle
	requestIdle = d
	t.Cleanup(func() { requestIdle = old }) // registered first: runs after the clients closed
}

func throttledClient(env *testEnv, tt *throttledTransport) *Client {
	acc := env.access(true)
	tt.next = env.fake.srv.Client().Transport
	c := New(Options{
		Resolve: func(context.Context, string) (Access, error) { return acc, nil },
		HTTP:    func(Target) *http.Client { return &http.Client{Transport: tt} },
		Now:     env.clock.Now,
	})
	env.t.Cleanup(c.Close)
	return c
}

// An upload that keeps moving is not cut, however long it takes in total.
// The stall window is five times the pause between pieces, so a scheduler
// hiccup under -race CI load (up to about 400 ms on top of a pause) does not
// look like a stall.
func TestSlowUploadIsNotCut(t *testing.T) {
	shortWatchdog(t, 500*time.Millisecond)
	env := newTestEnv(t)
	c := throttledClient(env, &throttledTransport{piece: 64 << 10, pause: 100 * time.Millisecond})
	data := randomBytes(t, 2<<20) // 32 pieces: about 3.2 s, over six stall windows
	start := time.Now()
	mustWrite(t, c, "/slow.bin", data, WriteOptions{})
	if took := time.Since(start); took < 3*requestIdle {
		t.Fatalf("the upload took %v: not slower than the stall window, so the test proves nothing", took)
	}
	if !bytes.Equal(readAll(t, env.client(false), "/slow.bin"), data) {
		t.Fatal("content differs")
	}
}

// A server that stops taking the body mid-upload is cut off.
func TestStalledUploadIsCut(t *testing.T) {
	shortWatchdog(t, 150*time.Millisecond)
	env := newTestEnv(t)
	c := throttledClient(env, &throttledTransport{piece: 64 << 10, pause: time.Millisecond, stopAfter: 256 << 10})
	if _, err := c.Stat(context.Background(), testAreaID, "/"); err != nil { // bodiless requests pass
		t.Fatal(err)
	}
	start := time.Now()
	_, err := c.Write(context.Background(), testAreaID, "/stuck.bin", bytes.NewReader(randomBytes(t, 1<<20)), WriteOptions{})
	if !errors.Is(err, ErrUnavailable) || time.Since(start) > 3*time.Second {
		t.Fatalf("stalled upload: %v after %v", err, time.Since(start))
	}

	// The same against a real socket: the server never reads the body, so
	// once the kernel buffers fill the client makes no more progress.
	env2 := newTestEnv(t)
	env2.fake.mu.Lock()
	env2.fake.stallBatchPut = true
	env2.fake.mu.Unlock()
	c2 := env2.client(true)
	_, err = c2.Write(context.Background(), testAreaID, "/stuck.bin", bytes.NewReader(randomBytes(t, 40<<20)), WriteOptions{})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("server not reading: %v", err)
	}
}

// A server that sends the headers and part of the answer, then stops, is
// cut off too.
func TestStallMidResponseBodyIsCut(t *testing.T) {
	shortWatchdog(t, 150*time.Millisecond)
	env := newTestEnv(t)
	env.fake.mu.Lock()
	env.fake.ckptSeq, env.fake.ckpt = 1, bytes.Repeat([]byte{1}, 1<<20)
	env.fake.stallCheckpointBody = true
	env.fake.mu.Unlock()
	c := env.client(false)
	start := time.Now()
	_, err := c.Stat(context.Background(), testAreaID, "/x")
	if !errors.Is(err, ErrUnavailable) || time.Since(start) > 3*time.Second {
		t.Fatalf("stall mid-body: %v after %v", err, time.Since(start))
	}
}
