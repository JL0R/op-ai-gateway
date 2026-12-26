// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build e2e_area

package areas

import (
	"bufio"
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
	"sync"
	"sync/atomic"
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

// lineWatcher is the server's stdout: it signals once a "listening on" line
// has been written.
type lineWatcher struct {
	mu    sync.Mutex
	buf   []byte
	ready chan struct{}
	once  sync.Once
}

func (w *lineWatcher) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	sc := bufio.NewScanner(bytes.NewReader(w.buf))
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), "listening on") && bytes.Contains(w.buf, []byte("\n")) {
			w.once.Do(func() { close(w.ready) })
		}
	}
	return len(p), nil
}

// storeServer is one test server on a fixed address and data dir, so it can
// be killed and started again on the same data.
type storeServer struct {
	bin  string
	addr string
	dir  string
	keys *areacrypt.Keys
	dek  []byte // the area's data key, for a second process that opens the area
	cmd  *exec.Cmd
	done chan struct{}
}

// start runs the server (with extra flags) and waits until it listens.
func (s *storeServer) start(t *testing.T, extra ...string) {
	t.Helper()
	args := append([]string{
		"-addr", s.addr, "-dir", s.dir, "-area", contractAreaID,
		"-admin-key", contractAdmin, "-rw-key", contractRW, "-ro-key", contractRO,
		"-heartbeat", "300ms",
	}, extra...)
	cmd := exec.Command(s.bin, args...)
	out := &lineWatcher{ready: make(chan struct{})}
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = out, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	s.cmd, s.done = cmd, make(chan struct{})
	go func() { _ = cmd.Wait(); close(s.done) }()
	select {
	case <-out.ready:
	case <-s.done:
		t.Fatalf("test server exited: %s", stderr.String())
	case <-time.After(20 * time.Second):
		t.Fatalf("test server did not start: %s", stderr.String())
	}
}

// kill stops the running server, if any.
func (s *storeServer) kill() {
	if s.cmd == nil {
		return
	}
	_ = s.cmd.Process.Kill()
	<-s.done
	s.cmd = nil
}

// newContractServer returns a server of its own (fresh data dir, fresh area
// key), started with extra flags and killed when t ends.
func newContractServer(t *testing.T, bin string, extra ...string) *storeServer {
	t.Helper()
	dek, err := areacrypt.NewDEK()
	if err != nil {
		t.Fatal(err)
	}
	keys, err := areacrypt.Derive(contractAreaID, dek)
	if err != nil {
		t.Fatal(err)
	}
	s := &storeServer{bin: bin, addr: freeAddr(t), dir: t.TempDir(), keys: keys, dek: dek}
	t.Cleanup(s.kill) // before start, so a failed start is cleaned up too
	s.start(t, extra...)
	return s
}

func (s *storeServer) access(secret string) Access {
	return Access{
		AreaID: contractAreaID, Keys: s.keys, Writable: true,
		Target: Target{BaseURL: "http://" + s.addr, ServerName: "storage", Secret: secret},
	}
}

// roundTripFunc lets a test intercept a client's HTTP traffic.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func (s *storeServer) clientWith(t *testing.T, secret string, rt http.RoundTripper) *Client {
	acc := s.access(secret)
	c := New(Options{
		Resolve: func(context.Context, string) (Access, error) { return acc, nil },
		HTTP:    func(Target) *http.Client { return &http.Client{Transport: rt} },
	})
	t.Cleanup(c.Close)
	return c
}

func (s *storeServer) client(t *testing.T, secret string) *Client {
	return s.clientWith(t, secret, http.DefaultTransport)
}

// systemClient is the gateway's own client of the area as an exclusive
// area: the access its lease breaks and compactions run with.
func (s *storeServer) systemClient(t *testing.T, secret string) *Client {
	acc := s.access(secret)
	acc.Exclusive, acc.System = true, true
	c := New(Options{
		Resolve: func(context.Context, string) (Access, error) { return acc, nil },
		HTTP:    func(Target) *http.Client { return &http.Client{} },
	})
	t.Cleanup(c.Close)
	return c
}

func (s *storeServer) transport(secret string) *transport {
	return newTransport(s.access(secret), &http.Client{})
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

func chunkIDs(t *testing.T, tp *transport) map[string]bool {
	t.Helper()
	page, err := tp.listChunks(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, ch := range page.Chunks {
		ids[ch.ID] = true
	}
	return ids
}

func waitFor(t *testing.T, what string, d time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

var shortRetention = Retention{All: time.Hour, Hourly: 2 * time.Hour, Daily: 3 * time.Hour}

// TestAreaStoreContract runs each subtest against a server of its own, so
// any one of them can run alone.
func TestAreaStoreContract(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the ServerAgent test server")
	}
	bin := buildStoreServer(t)
	ctx := context.Background()

	t.Run("write_read", func(t *testing.T) {
		srv := newContractServer(t, bin)
		rw := srv.client(t, contractRW)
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
		if got := readFileC(t, srv.client(t, contractRW), "/docs/a.bin"); !bytes.Equal(got, data) {
			t.Fatal("a fresh client reads other content")
		}
		if _, err := rw.Mkdir(ctx, contractAreaID, "/empty", "w1"); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	})

	t.Run("dedup", func(t *testing.T) {
		srv := newContractServer(t, bin)
		rw, tp := srv.client(t, contractRW), srv.transport(contractAdmin)
		// Under the chunker's 256 KiB minimum: always exactly one chunk.
		data := randomBytes(t, 200<<10)
		putFile(t, rw, "/dedup/one.bin", data, "", "w1")
		first := chunkIDs(t, tp)
		if len(first) != 1 {
			t.Fatalf("a small file stored %d chunks, want 1", len(first))
		}
		putFile(t, rw, "/dedup/two.bin", data, "", "w1")
		if second := chunkIDs(t, tp); len(second) != 1 || !second[srv.keys.ChunkID(data)] {
			t.Fatalf("an identical file changed the chunk set: %v", second)
		}
		if got := readFileC(t, rw, "/dedup/two.bin"); !bytes.Equal(got, data) {
			t.Fatal("deduplicated file reads other content")
		}
	})

	t.Run("conflict_copy", func(t *testing.T) {
		srv := newContractServer(t, bin)
		a, b := srv.client(t, contractRW), srv.client(t, contractRW)
		putFile(t, a, "/conf/doc.txt", []byte("base"), "", "alice")
		na, err := a.Stat(ctx, contractAreaID, "/conf/doc.txt")
		if err != nil {
			t.Fatal(err)
		}
		var nb Node
		waitFor(t, "the second client to see the base", 5*time.Second, func() bool {
			nb, err = b.Stat(ctx, contractAreaID, "/conf/doc.txt")
			return err == nil
		})
		if nb.VersionID != na.VersionID {
			t.Fatal("both clients must share a base")
		}
		first := putFile(t, a, "/conf/doc.txt", []byte("from alice"), na.VersionID, "alice")
		second := putFile(t, b, "/conf/doc.txt", []byte("from bob, longer"), nb.VersionID, "bob")
		if first.ConflictPath != "" {
			t.Fatalf("the first writer must keep the name, got a conflict copy %q", first.ConflictPath)
		}
		if second.ConflictPath == "" || second.ConflictPath == "/conf/doc.txt" || !strings.Contains(second.ConflictPath, "bob") {
			t.Fatalf("the second writer must get a conflict copy, got %q", second.ConflictPath)
		}
		fresh := srv.client(t, contractRW)
		if got := readFileC(t, fresh, "/conf/doc.txt"); string(got) != "from alice" {
			t.Fatalf("the name holds %q", got)
		}
		if got := readFileC(t, fresh, second.ConflictPath); string(got) != "from bob, longer" {
			t.Fatalf("the conflict copy holds %q", got)
		}
	})

	t.Run("subscribe_live", func(t *testing.T) {
		srv := newContractServer(t, bin)
		watcher := srv.client(t, contractRW)
		if _, err := watcher.List(ctx, contractAreaID, "/", 1); err != nil {
			t.Fatal(err)
		}
		putFile(t, srv.client(t, contractRW), "/live/new.txt", []byte("hello"), "", "w2")
		// The watcher never writes (Stat does not refresh): its tree can
		// only learn of the file through the subscription.
		waitFor(t, "the subscription to deliver the file", 10*time.Second, func() bool {
			_, err := watcher.Stat(ctx, contractAreaID, "/live/new.txt")
			return err == nil
		})
	})

	t.Run("restart_recovers", func(t *testing.T) {
		srv := newContractServer(t, bin)
		rw, tp := srv.client(t, contractRW), srv.transport(contractAdmin)
		putFile(t, rw, "/restart/before.txt", []byte("before"), "", "w1")
		beforeTree := listPathsC(t, rw, "/")
		headBefore, err := tp.readJournal(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		srv.kill()
		srv.start(t)
		restarted := srv.client(t, contractRW)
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
		// The long-lived client resubscribes and sees the new write.
		waitFor(t, "the surviving client to see the post-restart write", 15*time.Second, func() bool {
			_, err := rw.Stat(ctx, contractAreaID, "/restart/after.txt")
			return err == nil
		})
	})

	t.Run("compact_then_truncated_reader", func(t *testing.T) {
		srv := newContractServer(t, bin)
		var blockStream atomic.Bool
		var checkpointReads atomic.Int32
		blockStream.Store(true)
		// The reader's subscription is held back (until its request ends)
		// and its checkpoint downloads are counted, so its cached tree
		// stays at an old seq and a reload is visible.
		reader := srv.clientWith(t, contractRW, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/journal/stream") && blockStream.Load():
				<-r.Context().Done()
				return nil, r.Context().Err()
			case strings.HasSuffix(r.URL.Path, "/checkpoints/latest"):
				checkpointReads.Add(1)
			}
			return http.DefaultTransport.RoundTrip(r)
		}))
		writer, admin := srv.client(t, contractRW), srv.client(t, contractAdmin)
		tp := srv.transport(contractAdmin)

		putFile(t, writer, "/compact/x.txt", []byte("one"), "", "w1")
		if got := listPathsC(t, reader, "/"); len(got) == 0 {
			t.Fatal("the reader's first load is empty")
		}
		staleHead, err := tp.readJournal(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		putFile(t, writer, "/compact/x.txt", []byte("two"), "*", "w1")
		putFile(t, writer, "/compact/y.txt", []byte("after"), "", "w1")
		// The reader has not seen them: its tree is at the old seq.
		if _, err := reader.Stat(ctx, contractAreaID, "/compact/y.txt"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("the reader should still hold its old tree, Stat: %v", err)
		}
		// Everything recorded is older than the retention bands, so the
		// compaction checkpoints the head and truncates the journal past
		// the reader's seq.
		res, err := admin.Compact(ctx, contractAreaID, time.Now().Add(100*time.Hour), shortRetention)
		if err != nil {
			t.Fatalf("compact: %v", err)
		}
		if res.CheckpointSeq <= staleHead.HeadSeq {
			t.Fatalf("checkpoint seq %d does not pass the reader's seq %d", res.CheckpointSeq, staleHead.HeadSeq)
		}
		if _, err := tp.readJournal(ctx, staleHead.HeadSeq+1); !errors.Is(err, errTruncated) {
			t.Fatalf("the server must answer 410 area.journal_truncated below the checkpoint: %v", err)
		}
		// A write makes the reader refresh from its old seq: it gets the
		// 410, drops the tree and reloads from the checkpoint.
		before := checkpointReads.Load()
		putFile(t, reader, "/compact/z.txt", []byte("zed"), "", "w3")
		if checkpointReads.Load() <= before {
			t.Fatal("the reader did not reload from the checkpoint")
		}
		fresh := srv.client(t, contractRW)
		want := listPathsC(t, fresh, "/")
		if got := listPathsC(t, reader, "/"); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("reader and server disagree:\n%v\n%v", got, want)
		}
		for p, content := range map[string]string{"/compact/x.txt": "two", "/compact/y.txt": "after", "/compact/z.txt": "zed"} {
			if got := readFileC(t, reader, p); string(got) != content {
				t.Fatalf("%s holds %q, want %q", p, got, content)
			}
		}
	})

	t.Run("gc_deletes_unreferenced", func(t *testing.T) {
		// The server runs three hours in the past while it stores the
		// referenced file and the old orphan, then restarts on its real
		// clock, where those chunks are three hours old.
		srv := newContractServer(t, bin, "-clock-offset", "-3h")
		tp := srv.transport(contractAdmin)
		put := func(plain []byte) string {
			id := srv.keys.ChunkID(plain)
			if err := tp.batchPut(ctx, appendFrame(nil, id, srv.keys.SealChunk(id, plain))); err != nil {
				t.Fatalf("batch put: %v", err)
			}
			return id
		}
		kept := randomBytes(t, 1<<10)
		putFile(t, srv.client(t, contractRW), "/gc/kept.bin", kept, "", "w1")
		oldOrphan := put(randomBytes(t, 1<<10))
		srv.kill()
		srv.start(t)
		freshOrphan := put(randomBytes(t, 1<<10))
		if ids := chunkIDs(t, tp); !ids[oldOrphan] || !ids[freshOrphan] {
			t.Fatalf("both orphans must be stored: %v", ids)
		}
		res, err := srv.client(t, contractAdmin).Compact(ctx, contractAreaID, time.Now().Add(100*time.Hour), shortRetention)
		if err != nil {
			t.Fatalf("compact: %v", err)
		}
		ids := chunkIDs(t, tp)
		if ids[oldOrphan] || res.DeletedChunks != 1 {
			t.Fatalf("the sweep must delete the three-hour-old orphan (deleted %d, listed %v)", res.DeletedChunks, ids[oldOrphan])
		}
		if !ids[freshOrphan] || res.KeptRecent != 1 {
			t.Fatalf("the sweep must keep the fresh orphan (kept recent %d, listed %v)", res.KeptRecent, ids[freshOrphan])
		}
		if !ids[srv.keys.ChunkID(kept)] {
			t.Fatal("a referenced chunk was deleted")
		}
		if got := readFileC(t, srv.client(t, contractRW), "/gc/kept.bin"); !bytes.Equal(got, kept) {
			t.Fatal("a referenced file was damaged by GC")
		}
	})

	t.Run("ro_key_cannot_write", func(t *testing.T) {
		srv := newContractServer(t, bin)
		data := randomBytes(t, 1<<10)
		putFile(t, srv.client(t, contractRW), "/ro/seed.bin", data, "", "w1")
		tp := srv.transport(contractAdmin)
		chunksBefore := chunkIDs(t, tp)
		// Writable is true on purpose: the refusal must come from the
		// server (403), not from the client's own check.
		ro := srv.client(t, contractRO)
		if got := readFileC(t, ro, "/ro/seed.bin"); !bytes.Equal(got, data) {
			t.Fatal("the read-only key cannot read")
		}
		_, err := ro.Write(ctx, contractAreaID, "/ro/denied.txt", bytes.NewReader(randomBytes(t, 2<<10)), WriteOptions{Writer: "ro"})
		if !errors.Is(err, ErrReadOnly) {
			t.Fatalf("write with the ro key: %v, want ErrReadOnly", err)
		}
		fresh := srv.client(t, contractRW)
		if _, err := fresh.Stat(ctx, contractAreaID, "/ro/denied.txt"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("the denied file exists: %v", err)
		}
		if after := chunkIDs(t, tp); len(after) != len(chunksBefore) {
			t.Fatalf("the denied write left chunks behind: %d -> %d", len(chunksBefore), len(after))
		}
	})
	t.Run("exclusive_lease_and_marks", func(t *testing.T) {
		srv := newContractServer(t, bin, "-exclusive")
		admin := srv.systemClient(t, contractAdmin)
		if _, err := admin.Write(ctx, contractAreaID, "/v/a.bin", bytes.NewReader([]byte("a")), WriteOptions{}); !errors.Is(err, ErrLeased) {
			t.Fatalf("write without a lease: %v, want ErrLeased", err)
		}
		l, err := admin.AcquireLease(ctx, contractAreaID, "server-1/instance-1", 30*time.Second)
		if err != nil || l.Epoch == 0 {
			t.Fatalf("acquire: %+v %v", l, err)
		}
		if _, err := admin.AcquireLease(ctx, contractAreaID, "gateway-restore", 30*time.Second); !errors.Is(err, ErrLeased) {
			t.Fatalf("acquire by another holder: %v, want ErrLeased", err)
		}
		held := WithLeaseEpoch(ctx, l.Epoch)
		first, err := admin.Write(held, contractAreaID, "/v/a.bin", bytes.NewReader([]byte("first")), WriteOptions{})
		if err != nil {
			t.Fatalf("write with the lease: %v", err)
		}
		// The storage agent restarts: the lease survives, a break fences
		// the old epoch, and the next epoch is past the break's.
		srv.kill()
		srv.start(t, "-exclusive")
		if _, err := admin.RenewLease(ctx, contractAreaID, l.Epoch); err != nil {
			t.Fatalf("renew after the restart: %v", err)
		}
		if _, err := srv.client(t, contractAdmin).BreakLease(ctx, contractAreaID); !errors.Is(err, ErrReadOnly) {
			t.Fatalf("break by a user caller: %v, want ErrReadOnly", err)
		}
		broken, err := admin.BreakLease(ctx, contractAreaID)
		if err != nil || broken <= l.Epoch {
			t.Fatalf("break: %d %v", broken, err)
		}
		if _, err := admin.Write(held, contractAreaID, "/v/b.bin", bytes.NewReader([]byte("late")), WriteOptions{}); !errors.Is(err, ErrLeased) {
			t.Fatalf("late write of the old holder: %v, want ErrLeased", err)
		}
		next, err := admin.AcquireLease(ctx, contractAreaID, "gateway-restore", 30*time.Second)
		if err != nil || next.Epoch <= broken {
			t.Fatalf("acquire after the break: %+v %v", next, err)
		}
		if got, err := admin.LeaseOf(ctx, contractAreaID); err != nil || got.Holder != "gateway-restore" || got.Epoch != next.Epoch {
			t.Fatalf("lease: %+v %v", got, err)
		}

		// Marks: one named at the first state, one auto at the head. Far in
		// the future the auto mark is outside the retention and goes; the
		// named one and its state stay.
		putMark := func(seq uint64, kind string, epoch uint64) error {
			body := fmt.Sprintf(`{"seq":%d,"kind":%q,"state":"clean","label_sealed":"opaque","epoch":%d}`, seq, kind, epoch)
			resp, err := srv.transport(contractRW).do(ctx, http.MethodPost, "/snapshots", []byte(body), ctypeJSON)
			if err == nil {
				discard(resp)
			}
			return err
		}
		mark := func(seq uint64, kind string) {
			if err := putMark(seq, kind, next.Epoch); err != nil {
				t.Fatalf("put mark: %v", err)
			}
		}
		if err := putMark(1, MarkNamed, broken); !errors.Is(err, ErrLeased) {
			t.Fatalf("mark with a fenced epoch: %v, want ErrLeased (area.fenced)", err)
		}
		mark(1, MarkNamed)
		if _, err := admin.Write(WithLeaseEpoch(ctx, next.Epoch), contractAreaID, "/v/a.bin", bytes.NewReader([]byte("second")), WriteOptions{BaseVersion: "*"}); err != nil {
			t.Fatal(err)
		}
		mark(2, MarkAuto)
		third, err := admin.Write(WithLeaseEpoch(ctx, next.Epoch), contractAreaID, "/v/a.bin", bytes.NewReader([]byte("third")), WriteOptions{BaseVersion: "*"})
		if err != nil {
			t.Fatal(err)
		}
		marks, err := admin.Marks(ctx, contractAreaID)
		if err != nil || len(marks) != 2 || marks[0].Kind != MarkNamed || marks[0].LabelSealed != "opaque" || marks[1].Seq != 2 {
			t.Fatalf("marks: %+v %v", marks, err)
		}
		// The generation over the wire: a compact request or checkpoint
		// planned before the auto mark at 2 was put, for a head past it, is
		// refused; planned for a head at it, it is not (the mark is not
		// below that head). A conditional delete of a mark changed since is
		// a no-op.
		atp := srv.transport(contractAdmin)
		_, gen, err := atp.marks(ctx)
		if err != nil || gen == nil || *gen != 3 {
			t.Fatalf("marks generation %v %v, want 3 (a fresh area's 1, then two marks)", gen, err)
		}
		before := &marksPlan{gen: *gen - 1, head: 3}
		if err := atp.compact(ctx, 0, nil, before); !errors.Is(err, errMarksChanged) {
			t.Fatalf("compact planned before a mark below its head: %v, want errMarksChanged", err)
		}
		if err := atp.putCheckpoint(ctx, 2, []byte("never stored"), before); !errors.Is(err, errMarksChanged) {
			t.Fatalf("checkpoint planned before a mark below its head: %v, want errMarksChanged", err)
		}
		if err := atp.compact(ctx, 0, nil, &marksPlan{gen: *gen - 1, head: 2}); err != nil {
			t.Fatalf("compact planned before a mark at its head: %v", err)
		}
		changed := marks[1]
		changed.Time = changed.Time.Add(-time.Second)
		if err := atp.deleteMark(ctx, changed); err != nil {
			t.Fatal(err)
		}
		if again, err := admin.Marks(ctx, contractAreaID); err != nil || len(again) != 2 {
			t.Fatalf("a conditional delete of a changed mark removed it: %+v %v", again, err)
		}
		res, err := admin.Compact(ctx, contractAreaID, time.Now().Add(1000*time.Hour), shortRetention)
		if err != nil {
			t.Fatalf("compact: %v", err)
		}
		if marks, _ := admin.Marks(ctx, contractAreaID); len(marks) != 1 || marks[0].Seq != 1 || res.DeletedMarks != 1 {
			t.Fatalf("marks after compaction %+v (result %+v)", marks, res)
		}
		ids := chunkIDs(t, srv.transport(contractAdmin))
		if !ids[first.Node.Chunks[0]] || !ids[third.Node.Chunks[0]] {
			t.Fatal("a chunk of the named mark's state or of the head was deleted")
		}
		// A checkpoint whose compaction never ran makes the states below it
		// unrestorable: a mark there is refused (410), though their journal
		// records are still there.
		if err := atp.putCheckpoint(ctx, 3, []byte("sealed tree"), nil); err != nil {
			t.Fatal(err)
		}
		if err := putMark(2, MarkNamed, next.Epoch); !errors.Is(err, errTruncated) {
			t.Fatalf("mark below the newest checkpoint: %v, want errTruncated (410)", err)
		}
	})
}

// TestMovedContainerFencesOldServer runs two ServerAgents' area clients (each a
// writer with the area's rw key and its own holder string) and the gateway's
// system client against one exclusive area on one storage listener, the way a
// container moved from one workload server to another meets it: the new
// server's acquire waits for the old server's release or the gateway's break
// (the instance-lost hook), and the old server's late appends and renewals are
// fenced by the epoch either way.
func TestMovedContainerFencesOldServer(t *testing.T) {
	bin := buildStoreServer(t)
	ctx := context.Background()
	const (
		holderA = "srv_old/ctr_moved"
		holderB = "srv_new/ctr_moved"
	)
	write := func(c *Client, epoch uint64, path, body string) error {
		_, err := c.Write(WithLeaseEpoch(ctx, epoch), contractAreaID, path, bytes.NewReader([]byte(body)), WriteOptions{BaseVersion: "*"})
		return err
	}
	for _, tc := range []struct {
		name string
		// handOver ends the old server's lease the way the case's container
		// left it: a clean stop releases, a lost instance is broken.
		handOver func(t *testing.T, agentA, gateway *Client, a Lease)
	}{
		{"released_by_a_clean_stop", func(t *testing.T, agentA, _ *Client, a Lease) {
			if err := agentA.ReleaseLease(ctx, contractAreaID, a.Epoch); err != nil {
				t.Fatalf("release: %v", err)
			}
		}},
		{"broken_after_the_instance_was_lost", func(t *testing.T, _, gateway *Client, a Lease) {
			epoch, err := gateway.BreakLease(ctx, contractAreaID)
			if err != nil || epoch <= a.Epoch {
				t.Fatalf("break: %d %v", epoch, err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newContractServer(t, bin, "-exclusive")
			agentA, agentB := srv.client(t, contractRW), srv.client(t, contractRW)
			gateway := srv.systemClient(t, contractAdmin)

			a, err := agentA.AcquireLease(ctx, contractAreaID, holderA, 30*time.Second)
			if err != nil {
				t.Fatalf("old server acquire: %v", err)
			}
			if err := write(agentA, a.Epoch, "/data/state.db", "written on the old server"); err != nil {
				t.Fatalf("old server write: %v", err)
			}
			// The container is moved: the new server cannot take the volume
			// while the old server still holds it.
			if _, err := agentB.AcquireLease(ctx, contractAreaID, holderB, 30*time.Second); !errors.Is(err, ErrLeased) {
				t.Fatalf("new server acquire while the old one holds: %v, want ErrLeased", err)
			}
			tc.handOver(t, agentA, gateway, a)
			b, err := agentB.AcquireLease(ctx, contractAreaID, holderB, 30*time.Second)
			if err != nil || b.Epoch <= a.Epoch {
				t.Fatalf("new server acquire after the hand-over: %+v %v (old epoch %d)", b, err, a.Epoch)
			}
			if got, err := gateway.LeaseOf(ctx, contractAreaID); err != nil || got.Holder != holderB || got.Epoch != b.Epoch {
				t.Fatalf("lease %+v %v, want the new server's", got, err)
			}
			if err := write(agentB, b.Epoch, "/data/state.db", "written on the new server"); err != nil {
				t.Fatalf("new server write: %v", err)
			}

			// The old server, still running its loop, is fenced: a late append,
			// a late renewal and a late write of a new file all fail, and
			// nothing of them is in the area.
			if err := write(agentA, a.Epoch, "/data/state.db", "late write of the old server"); !errors.Is(err, ErrLeased) {
				t.Fatalf("late append of the old server: %v, want ErrLeased", err)
			}
			if err := write(agentA, a.Epoch, "/data/late.db", "late file of the old server"); !errors.Is(err, ErrLeased) {
				t.Fatalf("late new file of the old server: %v, want ErrLeased", err)
			}
			if _, err := agentA.RenewLease(ctx, contractAreaID, a.Epoch); !errors.Is(err, ErrLeased) {
				t.Fatalf("late renewal of the old server: %v, want ErrLeased", err)
			}
			if got := string(readFileC(t, gateway, "/data/state.db")); got != "written on the new server" {
				t.Fatalf("state.db = %q", got)
			}
			if paths := listPathsC(t, gateway, "/data"); len(paths) != 1 {
				t.Fatalf("paths %v: the old server's late file is in the area", paths)
			}
			// The old server releasing late does not end the new server's lease.
			if err := agentA.ReleaseLease(ctx, contractAreaID, a.Epoch); err != nil {
				t.Fatalf("late release: %v", err)
			}
			if got, err := gateway.LeaseOf(ctx, contractAreaID); err != nil || got.Epoch != b.Epoch || got.Holder != holderB {
				t.Fatalf("lease after the old server's late release: %+v %v", got, err)
			}
		})
	}
}

// Against the real storage listener: a compare-and-break leaves a lease that a
// new run took after the one observed, an unconditional break (an old caller)
// ends any lease, and the gateway's restored mark is accepted at the head
// under the restore's lease.
func TestContractCompareAndBreakAndRestoredMark(t *testing.T) {
	bin := buildStoreServer(t)
	ctx := context.Background()
	srv := newContractServer(t, bin, "-exclusive")
	agent := srv.client(t, contractRW)
	gateway := srv.systemClient(t, contractAdmin)

	a, err := agent.AcquireLease(ctx, contractAreaID, "srv/ctr", 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := agent.ReleaseLease(ctx, contractAreaID, a.Epoch); err != nil {
		t.Fatal(err)
	}
	b, err := agent.AcquireLease(ctx, contractAreaID, "srv/ctr", 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	epoch, broken, err := gateway.BreakLeaseIf(ctx, contractAreaID, a.Epoch)
	if err != nil || broken || epoch != b.Epoch {
		t.Fatalf("break of the old run's epoch = %d, %v, %v; want the live epoch %d and no break", epoch, broken, err, b.Epoch)
	}
	if got, err := gateway.LeaseOf(ctx, contractAreaID); err != nil || got.Holder != "srv/ctr" || got.Epoch != b.Epoch {
		t.Fatalf("the live lease was touched: %+v %v", got, err)
	}
	if epoch, broken, err = gateway.BreakLeaseIf(ctx, contractAreaID, b.Epoch); err != nil || !broken || epoch <= b.Epoch {
		t.Fatalf("break of the observed epoch = %d, %v, %v", epoch, broken, err)
	}

	// The restore's lease: write, then mark the head restored.
	r, err := gateway.AcquireLease(ctx, contractAreaID, "gateway-restore/job", 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	held := WithLeaseEpoch(ctx, r.Epoch)
	if _, err := gateway.Write(held, contractAreaID, "/v/a.bin", bytes.NewReader([]byte("x")), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	seq, err := gateway.MarkHead(held, contractAreaID, MarkRestored)
	if err != nil || seq == 0 {
		t.Fatalf("MarkHead = %d, %v", seq, err)
	}
	marks, err := gateway.Marks(ctx, contractAreaID)
	if err != nil || len(marks) != 1 || marks[0].Seq != seq || marks[0].State != MarkRestored || marks[0].Kind != MarkNamed {
		t.Fatalf("marks %+v %v", marks, err)
	}
	// A mark without the lease's epoch is fenced.
	if _, err := gateway.MarkHead(ctx, contractAreaID, MarkRestored); err == nil {
		t.Fatal("a mark without the lease's epoch was accepted")
	}
}
