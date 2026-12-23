// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build e2e_area

package areas

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"op-ai-gateway/internal/areacrypt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// The contract test runs the gateway's real area client against the real
// ServerAgent area store. It builds the agent's test server (module
// server-agent, package internal/areastore/areastoretest), starts it on
// loopback with one area and three keys, and drives the client over plain
// HTTP. A failure here is a wire mismatch between the two modules.

const (
	contractAreaID = "far_0123456789abcdef0123456789abcdef"
	contractAdmin  = "admin-secret-for-the-contract-test"
	contractRW     = "rw-secret-for-the-contract-test"
	contractRO     = "ro-secret-for-the-contract-test"
)

// repoRoot walks up from this file to the directory holding
// server-agent/go.mod.
func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate the test file")
	}
	for dir := filepath.Dir(file); ; dir = filepath.Dir(dir) {
		if _, err := os.Stat(filepath.Join(dir, "server-agent", "go.mod")); err == nil {
			return dir
		}
		if dir == filepath.Dir(dir) {
			t.Fatal("server-agent/go.mod not found above " + file)
		}
	}
}

func buildStoreServer(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "areastoretest")
	out, err := exec.Command("go", "build", "-C", filepath.Join(repoRoot(t), "server-agent"),
		"-o", bin, "./internal/areastore/areastoretest").CombinedOutput()
	if err != nil {
		t.Fatalf("building the test server: %v\n%s", err, out)
	}
	return bin
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// storeServer is one running test server on a fixed address and data dir,
// so it can be killed and started again on the same data.
type storeServer struct {
	t    *testing.T
	bin  string
	addr string
	dir  string
	cmd  *exec.Cmd
	done chan struct{}
}

func (s *storeServer) start() {
	s.t.Helper()
	cmd := exec.Command(s.bin, "-addr", s.addr, "-dir", s.dir, "-area", contractAreaID,
		"-admin-key", contractAdmin, "-rw-key", contractRW, "-ro-key", contractRO,
		"-heartbeat", "300ms")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		s.t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		s.t.Fatal(err)
	}
	s.cmd, s.done = cmd, make(chan struct{})
	go func() { _ = cmd.Wait(); close(s.done) }()
	ready := make(chan struct{})
	go func() {
		buf := make([]byte, 256)
		n, _ := stdout.Read(buf)
		if strings.Contains(string(buf[:n]), "listening on") {
			close(ready)
		}
		_, _ = io.Copy(io.Discard, stdout)
	}()
	select {
	case <-ready:
	case <-s.done:
		s.t.Fatalf("test server exited: %s", stderr.String())
	case <-time.After(20 * time.Second):
		s.t.Fatalf("test server did not start: %s", stderr.String())
	}
}

func (s *storeServer) kill() {
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
		<-s.done
	}
}

func contractEnv(t *testing.T) (*storeServer, *areacrypt.Keys) {
	t.Helper()
	dek, err := areacrypt.NewDEK()
	if err != nil {
		t.Fatal(err)
	}
	keys, err := areacrypt.Derive(contractAreaID, dek)
	if err != nil {
		t.Fatal(err)
	}
	s := &storeServer{t: t, bin: buildStoreServer(t), addr: freeAddr(t), dir: t.TempDir()}
	s.start()
	t.Cleanup(s.kill)
	return s, keys
}

func (s *storeServer) access(keys *areacrypt.Keys, secret string, writable bool) Access {
	return Access{
		AreaID: contractAreaID, Keys: keys, Writable: writable,
		Target: Target{BaseURL: "http://" + s.addr, ServerName: "storage", Secret: secret},
	}
}

func (s *storeServer) client(keys *areacrypt.Keys, secret string, writable bool) *Client {
	acc := s.access(keys, secret, writable)
	c := New(Options{
		Resolve: func(context.Context, string) (Access, error) { return acc, nil },
		HTTP:    func(Target) *http.Client { return &http.Client{} },
	})
	s.t.Cleanup(c.Close)
	return c
}

func readFileC(t *testing.T, c *Client, path string) []byte {
	t.Helper()
	rc, _, err := c.Open(context.Background(), contractAreaID, path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}

func listPathsC(t *testing.T, c *Client, dir string) []string {
	t.Helper()
	nodes, err := c.List(context.Background(), contractAreaID, dir, 0)
	if err != nil {
		t.Fatalf("list %s: %v", dir, err)
	}
	var out []string
	for _, n := range nodes {
		out = append(out, n.Path)
	}
	return out
}

func putFile(t *testing.T, c *Client, path string, data []byte, base, writer string) WriteResult {
	t.Helper()
	res, err := c.Write(context.Background(), contractAreaID, path, bytes.NewReader(data), WriteOptions{BaseVersion: base, Writer: writer})
	if err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return res
}

func TestAreaStoreContract(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the ServerAgent test server")
	}
	srv, keys := contractEnv(t)
	ctx := context.Background()
	rw := srv.client(keys, contractRW, true)
	// Compaction, GC and purge need the admin key.
	admin := srv.client(keys, contractAdmin, true)
	tp := newTransport(srv.access(keys, contractAdmin, true), &http.Client{})

	t.Run("write_read", func(t *testing.T) {
		data := randomBytes(t, 700<<10)
		putFile(t, rw, "/docs/a.bin", data, "", "w1")
		if got := readFileC(t, rw, "/docs/a.bin"); !bytes.Equal(got, data) {
			t.Fatal("content differs after a round trip")
		}
		part, _, err := rw.ReadRange(ctx, contractAreaID, "/docs/a.bin", 1000, 5000)
		if err != nil || !bytes.Equal(part, data[1000:6000]) {
			t.Fatalf("range read: %v", err)
		}
		// A second client, with nothing cached, sees the same tree.
		other := srv.client(keys, contractRW, true)
		if got := readFileC(t, other, "/docs/a.bin"); !bytes.Equal(got, data) {
			t.Fatal("a fresh client reads other content")
		}
		if _, err := rw.Mkdir(ctx, contractAreaID, "/empty", "w1"); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	})

	t.Run("dedup", func(t *testing.T) {
		data := randomBytes(t, 300<<10)
		before, err := tp.listChunks(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		putFile(t, rw, "/dedup/one.bin", data, "", "w1")
		mid, _ := tp.listChunks(ctx, "")
		putFile(t, rw, "/dedup/two.bin", data, "", "w1")
		after, _ := tp.listChunks(ctx, "")
		if len(mid.Chunks) != len(before.Chunks)+1 {
			t.Fatalf("first copy stored %d new chunks, want 1", len(mid.Chunks)-len(before.Chunks))
		}
		if len(after.Chunks) != len(mid.Chunks) {
			t.Fatalf("second identical file stored %d new chunks, want 0", len(after.Chunks)-len(mid.Chunks))
		}
		if got := readFileC(t, rw, "/dedup/two.bin"); !bytes.Equal(got, data) {
			t.Fatal("deduplicated file reads other content")
		}
	})

	t.Run("conflict_copy", func(t *testing.T) {
		a, b := srv.client(keys, contractRW, true), srv.client(keys, contractRW, true)
		putFile(t, a, "/conf/doc.txt", []byte("base"), "", "alice")
		na, err := a.Stat(ctx, contractAreaID, "/conf/doc.txt")
		if err != nil {
			t.Fatal(err)
		}
		var nb Node
		deadline := time.Now().Add(5 * time.Second)
		for {
			if nb, err = b.Stat(ctx, contractAreaID, "/conf/doc.txt"); err == nil || time.Now().After(deadline) {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if err != nil || nb.VersionID != na.VersionID {
			t.Fatalf("both clients must share a base: %v", err)
		}
		first := putFile(t, a, "/conf/doc.txt", []byte("from alice"), na.VersionID, "alice")
		second := putFile(t, b, "/conf/doc.txt", []byte("from bob, longer"), nb.VersionID, "bob")
		if first.ConflictPath != "" {
			t.Fatalf("the first writer must keep the name, got a conflict copy %q", first.ConflictPath)
		}
		if second.ConflictPath == "" || second.ConflictPath == "/conf/doc.txt" || !strings.Contains(second.ConflictPath, "bob") {
			t.Fatalf("the second writer must get a conflict copy, got %q", second.ConflictPath)
		}
		fresh := srv.client(keys, contractRW, true)
		if got := readFileC(t, fresh, "/conf/doc.txt"); string(got) != "from alice" {
			t.Fatalf("the name holds %q", got)
		}
		if got := readFileC(t, fresh, second.ConflictPath); string(got) != "from bob, longer" {
			t.Fatalf("the conflict copy holds %q", got)
		}
	})

	t.Run("subscribe_live", func(t *testing.T) {
		watcher := srv.client(keys, contractRW, true)
		if _, err := watcher.List(ctx, contractAreaID, "/", 1); err != nil {
			t.Fatal(err)
		}
		writer := srv.client(keys, contractRW, true)
		putFile(t, writer, "/live/new.txt", []byte("hello"), "", "w2")
		// The watcher never writes: its tree can only learn of the file
		// through the subscription.
		deadline := time.Now().Add(10 * time.Second)
		for {
			if _, err := watcher.Stat(ctx, contractAreaID, "/live/new.txt"); err == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("the subscription did not deliver the new file")
			}
			time.Sleep(50 * time.Millisecond)
		}
	})

	t.Run("restart_recovers", func(t *testing.T) {
		putFile(t, rw, "/restart/before.txt", []byte("before"), "", "w1")
		beforeTree := listPathsC(t, rw, "/")
		headBefore, err := tp.readJournal(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		srv.kill()
		srv.start()
		restarted := srv.client(keys, contractRW, true)
		if got := listPathsC(t, restarted, "/"); fmt.Sprint(got) != fmt.Sprint(beforeTree) {
			t.Fatalf("tree changed over a restart:\n%v\n%v", beforeTree, got)
		}
		putFile(t, restarted, "/restart/after.txt", []byte("after"), "", "w1")
		page, err := tp.readJournal(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		if page.HeadSeq <= headBefore.HeadSeq {
			t.Fatalf("head did not advance: %d -> %d", headBefore.HeadSeq, page.HeadSeq)
		}
		for i, rec := range page.Records {
			if want := page.Records[0].Seq + uint64(i); rec.Seq != want {
				t.Fatalf("journal has a hole: record %d has seq %d, want %d", i, rec.Seq, want)
			}
		}
		if last := page.Records[len(page.Records)-1].Seq; last != page.HeadSeq {
			t.Fatalf("journal ends at %d, head is %d", last, page.HeadSeq)
		}
		if got := readFileC(t, restarted, "/restart/before.txt"); string(got) != "before" {
			t.Fatalf("before.txt holds %q", got)
		}
		// The long-lived client resubscribes and sees the file written
		// by the new connection.
		deadline := time.Now().Add(15 * time.Second)
		for {
			if _, err := rw.Stat(ctx, contractAreaID, "/restart/after.txt"); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the surviving client never saw the post-restart write")
			}
			time.Sleep(100 * time.Millisecond)
		}
	})

	t.Run("compact_then_truncated_reader", func(t *testing.T) {
		reader := srv.client(keys, contractRW, true)
		before := listPathsC(t, reader, "/")
		putFile(t, rw, "/compact/x.txt", []byte("one"), "", "w1")
		putFile(t, rw, "/compact/x.txt", []byte("two"), "*", "w1")
		// Everything recorded so far is older than the retention bands, so
		// the compaction checkpoints the head and truncates the journal.
		far := time.Now().Add(100 * time.Hour)
		res, err := admin.Compact(ctx, contractAreaID, far, Retention{All: time.Hour, Hourly: 2 * time.Hour, Daily: 3 * time.Hour})
		if err != nil {
			t.Fatalf("compact: %v", err)
		}
		if res.CheckpointSeq == 0 {
			t.Fatal("compaction stored no checkpoint")
		}
		// The reader still holds its pre-compaction tree. Writing makes
		// the area move on; it must reload from the checkpoint and show
		// the full, current tree.
		putFile(t, rw, "/compact/y.txt", []byte("after"), "", "w1")
		deadline := time.Now().Add(15 * time.Second)
		for {
			if _, err := reader.Stat(ctx, contractAreaID, "/compact/y.txt"); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the reader never caught up after the truncation")
			}
			time.Sleep(100 * time.Millisecond)
		}
		for _, p := range before {
			if _, err := reader.Stat(ctx, contractAreaID, p); err != nil {
				t.Fatalf("%s missing after the reload: %v", p, err)
			}
		}
		if got := readFileC(t, reader, "/compact/x.txt"); string(got) != "two" {
			t.Fatalf("x.txt holds %q after compaction", got)
		}
		// A brand-new client loads checkpoint plus journal tail and agrees.
		fresh := srv.client(keys, contractRW, true)
		if a, b := listPathsC(t, reader, "/"), listPathsC(t, fresh, "/"); fmt.Sprint(a) != fmt.Sprint(b) {
			t.Fatalf("trees differ:\n%v\n%v", a, b)
		}
		// A reader that asks for a seq below the truncation gets the
		// server's 410 area.journal_truncated, not a partial journal.
		if _, err := tp.readJournal(ctx, 1); !errors.Is(err, errTruncated) {
			t.Fatalf("reading from seq 1 after truncation: %v, want errTruncated", err)
		}
	})

	t.Run("gc_deletes_unreferenced", func(t *testing.T) {
		// A chunk no entry references: uploaded, never committed.
		orphan := randomBytes(t, 1<<10)
		id := keys.ChunkID(orphan)
		sealed := keys.SealChunk(id, orphan)
		if err := tp.batchPut(ctx, appendFrame(nil, id, sealed)); err != nil {
			t.Fatalf("batch put: %v", err)
		}
		hasChunk := func(want string) bool {
			page, err := tp.listChunks(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			for _, ch := range page.Chunks {
				if ch.ID == want {
					return true
				}
			}
			return false
		}
		if !hasChunk(id) {
			t.Fatal("uploaded chunk is not listed")
		}
		// Compaction's GC grace is one hour on the storage server's own
		// clock, which a test cannot move: the fresh orphan survives, and
		// is counted as kept.
		res, err := admin.Compact(ctx, contractAreaID, time.Now().Add(100*time.Hour), Retention{All: time.Hour, Hourly: 2 * time.Hour, Daily: 3 * time.Hour})
		if err != nil {
			t.Fatalf("compact: %v", err)
		}
		if res.KeptRecent < 1 || !hasChunk(id) {
			t.Fatalf("a chunk touched seconds ago must survive the grace (kept %d)", res.KeptRecent)
		}
		// With a zero grace the server deletes it, over the same wire
		// request compaction uses.
		out, err := tp.deleteChunks(ctx, []string{id}, 0)
		if err != nil || out.Deleted != 1 {
			t.Fatalf("delete with zero grace: %+v, %v", out, err)
		}
		if hasChunk(id) {
			t.Fatal("the chunk is still listed after its deletion")
		}
		// Referenced chunks are untouched by all of this.
		if got := readFileC(t, rw, "/docs/a.bin"); len(got) != 700<<10 {
			t.Fatal("a referenced file was damaged by GC")
		}
	})

	t.Run("ro_key_cannot_write", func(t *testing.T) {
		// Writable is true on purpose: the refusal must come from the
		// server (403), not from the client's own check.
		ro := srv.client(keys, contractRO, true)
		if got := readFileC(t, ro, "/docs/a.bin"); len(got) != 700<<10 {
			t.Fatal("the read-only key cannot read")
		}
		_, err := ro.Write(ctx, contractAreaID, "/ro/denied.txt", strings.NewReader("x"), WriteOptions{Writer: "ro"})
		if !errors.Is(err, ErrReadOnly) {
			t.Fatalf("write with the ro key: %v, want ErrReadOnly", err)
		}
	})
}
