// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areaclient

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/areacrypt"
	"op-ai-server-agent/internal/areastore"
	"op-ai-server-agent/internal/transfer"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testArea  = "far_0123456789abcdef0123456789abcdef"
	testRW    = "rw-secret-for-the-areaclient-test"
	testRO    = "ro-secret-for-the-areaclient-test"
	testAdmin = "admin-secret-for-the-areaclient-test"
)

func testKeys(t *testing.T) *areacrypt.Keys {
	t.Helper()
	k, err := areacrypt.Derive(testArea, bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// realStore serves one area from the real storage server code (in process)
// and returns a read-write and a read-only client for it.
func realStore(t *testing.T) (rw, ro *Client) {
	t.Helper()
	svc := areastore.New(t.TempDir(), time.Now)
	t.Cleanup(func() { _ = svc.Close() })
	svc.SetHeartbeat(20 * time.Millisecond)
	grant := transfer.AreaGrant{AreaID: testArea}
	for _, k := range []struct{ secret, access string }{{testAdmin, "admin"}, {testRW, "rw"}, {testRO, "ro"}} {
		sum := sha256.Sum256([]byte(k.secret))
		grant.Keys = append(grant.Keys, transfer.AreaKey{SecretSHA256: hex.EncodeToString(sum[:]), Access: k.access})
	}
	svc.Apply(transfer.Document{Storage: &transfer.StorageSection{Areas: []transfer.AreaGrant{grant}}})
	srv := httptest.NewServer(svc.Handler())
	t.Cleanup(srv.Close)
	keys := testKeys(t)
	return New(Target{BaseURL: srv.URL, Secret: testRW}, keys, nil), New(Target{BaseURL: srv.URL, Secret: testRO}, keys, nil)
}

func pemOf(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// otherCA returns the PEM of a self-signed CA unrelated to httptest's.
func otherCA(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "other ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pemOf(der)
}

func TestNewHTTPClient(t *testing.T) {
	if hc, err := NewHTTPClient(Target{BaseURL: "http://127.0.0.1:1"}); err != nil || hc == nil {
		t.Fatalf("plain: %v", err)
	}
	if _, err := NewHTTPClient(Target{BaseURL: "https://127.0.0.1:1", TLS: true, CA: []byte("not pem")}); err == nil {
		t.Fatal("a CA that does not parse must be refused")
	}
	if hc, err := NewHTTPClient(Target{BaseURL: "https://127.0.0.1:1", TLS: true, ServerName: "storage"}); err != nil || hc.Transport == nil {
		t.Fatalf("tls: %v", err)
	}
}

// TestNewHTTPClientRefusesSchemeMismatch: TLS=true with http:// would send the
// secret in cleartext; TLS=false with https:// would skip the pinned CA.
func TestNewHTTPClientRefusesSchemeMismatch(t *testing.T) {
	for _, tg := range []Target{
		{BaseURL: "http://127.0.0.1:1", TLS: true},
		{BaseURL: "https://127.0.0.1:1", TLS: false},
		{BaseURL: "127.0.0.1:1"},
		{BaseURL: ""},
	} {
		if hc, err := NewHTTPClient(tg); err == nil {
			t.Errorf("%+v: got a client (%v), want an error", tg, hc != nil)
		}
	}
}

// TestTLSPinning handshakes against a TLS server: the pinned CA is trusted, a
// different CA is rejected and so is a server name the certificate lacks.
func TestTLSPinning(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"stored_bytes":7}`)
	}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0) // the rejected handshakes are expected
	srv.StartTLS()
	defer srv.Close()
	good := pemOf(srv.Certificate().Raw)
	usage := func(t *testing.T, tg Target) error {
		t.Helper()
		tg.BaseURL, tg.TLS = srv.URL, true
		hc, err := NewHTTPClient(tg)
		if err != nil {
			t.Fatal(err)
		}
		u, err := New(tg, testKeys(t), hc).Usage(context.Background())
		if err == nil && u.StoredBytes != 7 {
			t.Fatalf("usage = %+v", u)
		}
		return err
	}
	// httptest's certificate is valid for example.com and 127.0.0.1.
	if err := usage(t, Target{CA: good, ServerName: "example.com"}); err != nil {
		t.Fatalf("matching CA and name: %v", err)
	}
	if err := usage(t, Target{CA: otherCA(t), ServerName: "example.com"}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("wrong CA: err = %v, want ErrUnavailable", err)
	}
	if err := usage(t, Target{CA: good, ServerName: "storage.invalid"}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("wrong server name: err = %v, want ErrUnavailable", err)
	}
}

func TestClientDoesNotFollowRedirects(t *testing.T) {
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere.Add(1) }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/v1/areas/x/usage", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	tg := Target{BaseURL: srv.URL, Secret: "s3cret"}
	hc, err := NewHTTPClient(tg)
	if err != nil {
		t.Fatal(err)
	}
	_, err = New(tg, testKeys(t), hc).Usage(context.Background())
	var se *StorageError
	if !errors.As(err, &se) || se.Status != http.StatusTemporaryRedirect || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Usage over a redirect = %v, want a 307 refusal", err)
	}
	if elsewhere.Load() != 0 {
		t.Fatal("the redirect target was contacted")
	}
}

// TestRealStoreRoundTrip drives every call against the real storage server.
func TestRealStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	rw, ro := realStore(t)
	k := rw.Keys()

	data := []byte("hello from the agent\n")
	id := k.ChunkID(data)
	missing, err := rw.Missing(ctx, []string{id})
	if err != nil || !slices.Equal(missing, []string{id}) {
		t.Fatalf("Missing = %v, %v", missing, err)
	}
	if err := rw.PutBatch(ctx, []Chunk{{ID: id, Plain: data}}); err != nil {
		t.Fatalf("PutBatch: %v", err)
	}
	if missing, err = rw.Missing(ctx, []string{id}); err != nil || len(missing) != 0 {
		t.Fatalf("Missing after put = %v, %v", missing, err)
	}
	got, err := ro.GetBatch(ctx, []string{id})
	if err != nil || len(got) != 1 || !bytes.Equal(got[0], data) {
		t.Fatalf("GetBatch = %q, %v", got, err)
	}
	if _, err := ro.GetBatch(ctx, []string{strings.Repeat("0", 64)}); !errors.Is(err, ErrChunkMissing) {
		t.Fatalf("GetBatch of an absent chunk = %v, want ErrChunkMissing", err)
	}

	mtime := time.Date(2026, 12, 20, 9, 30, 0, 5, time.UTC)
	put, err := rw.PutEntry("/docs/a.txt", Node{
		Type: TypeFile, Size: int64(len(data)), Exec: true, MTime: mtime,
		Chunks: []string{id}, Sizes: []int64{int64(len(data))},
	}, "", "agent 01234567")
	if err != nil {
		t.Fatal(err)
	}
	if seq, conflicts, err := rw.Append(ctx, []Entry{put}, 0); err != nil || seq != 1 || conflicts != nil {
		t.Fatalf("Append = %d, %v, %v", seq, conflicts, err)
	}
	// The same file again with a stale (empty) base conflicts, naming the head.
	again, _ := rw.PutEntry("/docs/a.txt", Node{Type: TypeFile}, "", "agent 01234567")
	seq, conflicts, err := rw.Append(ctx, []Entry{again}, 0)
	if !errors.Is(err, ErrConflict) || seq != 0 || len(conflicts) != 1 ||
		conflicts[0].FileID != put.FileID || conflicts[0].HeadVersionID != put.NewVersionID {
		t.Fatalf("Append over a head = %d, %+v, %v", seq, conflicts, err)
	}
	if _, _, err := ro.Append(ctx, []Entry{again}, 0); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("Append with a read-only key = %v, want ErrReadOnly", err)
	}

	tree, err := ro.LoadTree(ctx)
	if err != nil {
		t.Fatalf("LoadTree: %v", err)
	}
	n, ok := tree.Nodes["/docs/a.txt"]
	if !ok || tree.Seq != 1 || len(tree.Nodes) != 1 {
		t.Fatalf("tree = seq %d %+v", tree.Seq, tree.Nodes)
	}
	if n.Type != TypeFile || n.Size != int64(len(data)) || !n.Exec || !n.MTime.Equal(mtime) ||
		n.VersionID != put.NewVersionID || n.FileID != put.FileID ||
		!slices.Equal(n.Chunks, []string{id}) || !slices.Equal(n.Sizes, []int64{int64(len(data))}) {
		t.Fatalf("node = %+v", n)
	}

	del, err := rw.DeleteEntry("/docs/a.txt", put.NewVersionID, "agent 01234567")
	if err != nil {
		t.Fatal(err)
	}
	if seq, _, err := rw.Append(ctx, []Entry{del}, 0); err != nil || seq != 2 {
		t.Fatalf("Append delete = %d, %v", seq, err)
	}
	page, err := ro.Read(ctx, 1)
	if err != nil || len(page.Records) != 2 || page.HeadSeq != 2 || page.Records[0].Seq != 1 {
		t.Fatalf("Read = %+v, %v", page, err)
	}
	if err := tree.Apply(page.Records[1]); err != nil || len(tree.Nodes) != 0 || tree.Seq != 2 {
		t.Fatalf("Apply delete: %v, %+v", err, tree)
	}
	if err := tree.Apply(page.Records[1]); !errors.Is(err, ErrGap) {
		t.Fatalf("Apply of a seen record = %v, want ErrGap", err)
	}

	u, err := ro.Usage(ctx)
	if err != nil || u.HeadSeq != 2 || u.ChunkCount != 1 || u.StoredBytes == 0 {
		t.Fatalf("Usage = %+v, %v", u, err)
	}
	if _, err := ro.LatestCheckpoint(ctx); !errors.Is(err, ErrNoCheckpoint) {
		t.Fatalf("LatestCheckpoint of an area without one = %v", err)
	}
}

func TestPutBatchSplitsLargeUploads(t *testing.T) {
	var bodies []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, len(b))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	k := testKeys(t)
	c := New(Target{BaseURL: srv.URL}, k, nil)
	var chunks []Chunk
	for i := range 6 { // 6 x ~3 MiB, over one 16 MiB batch
		plain := bytes.Repeat([]byte{byte(i)}, 3<<20)
		chunks = append(chunks, Chunk{ID: k.ChunkID(plain), Plain: plain})
	}
	if err := c.PutBatch(context.Background(), chunks); err != nil {
		t.Fatal(err)
	}
	if len(bodies) != 2 || bodies[0] > maxBatchPut || bodies[1] > maxBatchPut {
		t.Fatalf("batch bodies = %v, want two within 16 MiB", bodies)
	}
}

func TestAppendWireShape(t *testing.T) {
	var gotAuth, gotType string
	var raw map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotType = r.Header.Get("Authorization"), r.Header.Get("Content-Type")
		raw = nil
		_ = json.NewDecoder(r.Body).Decode(&raw)
		_, _ = io.WriteString(w, `{"seq":9,"time":"2026-12-20T10:00:00Z"}`)
	}))
	defer srv.Close()
	c := New(Target{BaseURL: srv.URL + "/", Secret: "s3"}, testKeys(t), nil)
	e, _ := c.DeleteEntry("/x", "v1", "w")
	if seq, _, err := c.Append(context.Background(), []Entry{e}, 0); err != nil || seq != 9 {
		t.Fatalf("Append = %d, %v", seq, err)
	}
	if gotAuth != "Bearer s3" || gotType != "application/json" {
		t.Fatalf("headers = %q, %q", gotAuth, gotType)
	}
	if _, ok := raw["epoch"]; ok {
		t.Fatal("epoch 0 (unfenced) must be omitted on the wire")
	}
	var es []map[string]any
	if err := json.Unmarshal(raw["entries"], &es); err != nil || len(es) != 1 ||
		es[0]["kind"] != "delete" || es[0]["base_version_id"] != "v1" || es[0]["file_id"] != e.FileID {
		t.Fatalf("entries = %s", raw["entries"])
	}
	if _, _, err := c.Append(context.Background(), []Entry{e}, 4); err != nil || string(raw["epoch"]) != "4" {
		t.Fatalf("epoch 4 = %s, %v", raw["epoch"], err)
	}
}

func TestStorageErrorMapping(t *testing.T) {
	cases := []struct {
		status int
		code   string
		want   error
	}{
		{http.StatusForbidden, "area.read_only", ErrReadOnly},
		{http.StatusInsufficientStorage, "area.quota", ErrQuota},
		{http.StatusGone, "area.journal_truncated", ErrTruncated},
		{http.StatusGone, "area.purged", ErrUnavailable},
		{http.StatusRequestEntityTooLarge, "area.too_large", ErrTooLarge},
		{http.StatusUnauthorized, "area.unauthorized", ErrUnavailable},
		{http.StatusInternalServerError, "", ErrUnavailable},
	}
	for _, tc := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = fmt.Fprintf(w, `{"code":%q}`, tc.code)
		}))
		c := New(Target{BaseURL: srv.URL}, testKeys(t), nil)
		_, err := c.Usage(context.Background())
		srv.Close()
		var se *StorageError
		if !errors.Is(err, tc.want) || !errors.As(err, &se) || se.Status != tc.status || se.Code != tc.code {
			t.Errorf("%d %q: err = %v, want %v", tc.status, tc.code, err, tc.want)
		}
	}
	c := New(Target{BaseURL: "http://127.0.0.1:1"}, testKeys(t), nil)
	if _, err := c.Usage(context.Background()); !errors.Is(err, ErrUnavailable) {
		t.Errorf("unreachable server: %v", err)
	}
}

func TestStream(t *testing.T) {
	ctx := context.Background()
	rw, ro := realStore(t)
	e, _ := rw.PutEntry("/s.txt", Node{Type: TypeDir}, "", "w")
	if _, _, err := rw.Append(ctx, []Entry{e}, 0); err != nil {
		t.Fatal(err)
	}
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var seqs []uint64
	err := ro.Stream(sctx, 1, func(r Record) error {
		seqs = append(seqs, r.Seq)
		if len(seqs) == 1 { // a second record arrives while subscribed
			go func() {
				d, _ := rw.DeleteEntry("/s.txt", e.NewVersionID, "w")
				_, _, _ = rw.Append(ctx, []Entry{d}, 0)
			}()
		}
		if len(seqs) == 2 {
			cancel()
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) || !slices.Equal(seqs, []uint64{1, 2}) {
		t.Fatalf("Stream = %v after %v", err, seqs)
	}
	stop := errors.New("stop")
	if err := ro.Stream(ctx, 1, func(Record) error { return stop }); !errors.Is(err, stop) {
		t.Fatalf("Stream with a failing fn = %v", err)
	}
}

func TestStreamLines(t *testing.T) {
	lines := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, lines)
	}))
	defer srv.Close()
	c := New(Target{BaseURL: srv.URL}, testKeys(t), nil)
	run := func(body string) ([]uint64, error) {
		lines = body
		var seqs []uint64
		err := c.Stream(context.Background(), 1, func(r Record) error { seqs = append(seqs, r.Seq); return nil })
		return seqs, err
	}
	seqs, err := run(`{"heartbeat":true}` + "\n" + `{"seq":1,"time":"2026-12-20T10:00:00Z","entries":[]}` + "\n")
	if !errors.Is(err, io.EOF) || !slices.Equal(seqs, []uint64{1}) {
		t.Fatalf("heartbeat then record = %v, %v", seqs, err)
	}
	if _, err := run(`{"code":"area.journal_truncated"}` + "\n"); !errors.Is(err, ErrTruncated) {
		t.Fatalf("truncated = %v", err)
	}
	if _, err := run(`{"code":"area.purged"}` + "\n"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("other code = %v", err)
	}
	if _, err := run("garbage\n"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("garbage = %v", err)
	}
}

func TestStreamIdle(t *testing.T) {
	old := streamIdle
	streamIdle = 50 * time.Millisecond
	defer func() { streamIdle = old }()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	c := New(Target{BaseURL: srv.URL}, testKeys(t), nil)
	err := c.Stream(context.Background(), 1, func(Record) error { return nil })
	if !errors.Is(err, ErrStreamIdle) {
		t.Fatalf("a silent stream = %v, want ErrStreamIdle", err)
	}
}

// sealedCheckpoint builds a sealed checkpoint document like the gateway does.
func sealedCheckpoint(t *testing.T, k *areacrypt.Keys, seq uint64, doc any) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if err := json.NewEncoder(zw).Encode(doc); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return k.SealCheckpoint(seq, buf.Bytes())
}

// rawPut seals a put payload given as JSON text (so a field can be left
// out), under path.
func rawPut(t *testing.T, k *areacrypt.Keys, path, version, jsonFields string) (CheckpointEntry, Entry) {
	t.Helper()
	fid := k.FileID(path)
	b, _ := json.Marshal(map[string]any{"path": k.SealPath(fid, path)})
	plain := string(b[:len(b)-1]) + "," + jsonFields + "}"
	return CheckpointEntry{FileID: fid, VersionID: version, Payload: json.RawMessage(plain)},
		Entry{FileID: fid, NewVersionID: version, Kind: KindPut, Payload: k.SealEntry(fid, version, []byte(plain))}
}

func serveCheckpoint(t *testing.T, seq uint64, sealed []byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-OP-Area-Checkpoint-Seq", strconv.FormatUint(seq, 10))
		_, _ = w.Write(sealed)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestCheckpointTimeAndPayloadsOfOlderWriters: a checkpoint with and without
// "time", and put payloads without "sizes", all parse.
func TestCheckpointTimeAndPayloadsOfOlderWriters(t *testing.T) {
	k := testKeys(t)
	const v1 = "00112233445566778899aabbccddeeff"
	chunk := strings.Repeat("ab", 32)
	withSizes, _ := rawPut(t, k, "/new.txt", v1, `"type":"file","size":5,"exec":false,"mtime":"2026-12-20T10:00:00Z","target":"","chunks":["`+chunk+`"],"sizes":[5],"writer":"w"`)
	noSizes, _ := rawPut(t, k, "/old.txt", v1, `"type":"file","size":5,"exec":false,"mtime":"2026-12-20T10:00:00Z","target":"","chunks":["`+chunk+`"],"writer":"w"`)
	for _, tc := range []struct {
		name, time string
		want       time.Time
	}{
		{"with time", `"2026-12-20T10:00:00.123456789Z"`, time.Date(2026, 12, 20, 10, 0, 0, 123456789, time.UTC)},
		{"without time", "", time.Time{}},
	} {
		doc := `{"seq":12,` + map[bool]string{true: `"time":` + tc.time + `,`, false: ""}[tc.time != ""] + `"entries":[]}`
		var m map[string]any
		_ = json.Unmarshal([]byte(doc), &m)
		m["entries"] = []CheckpointEntry{withSizes, noSizes}
		srv := serveCheckpoint(t, 12, sealedCheckpoint(t, k, 12, m))
		c := New(Target{BaseURL: srv.URL}, k, nil)
		cp, err := c.LatestCheckpoint(context.Background())
		if err != nil || cp.Seq != 12 || !cp.Time.Equal(tc.want) {
			t.Fatalf("%s: checkpoint = %+v, %v", tc.name, cp, err)
		}
		tree := NewTree(k)
		if err := tree.LoadCheckpoint(cp); err != nil {
			t.Fatalf("%s: LoadCheckpoint: %v", tc.name, err)
		}
		if tree.Seq != 12 || !tree.Time.Equal(tc.want) {
			t.Errorf("%s: tree seq %d time %v", tc.name, tree.Seq, tree.Time)
		}
		if n := tree.Nodes["/new.txt"]; !slices.Equal(n.Sizes, []int64{5}) {
			t.Errorf("%s: Sizes = %v, want [5]", tc.name, n.Sizes)
		}
		if n, ok := tree.Nodes["/old.txt"]; !ok || n.Sizes != nil || n.Size != 5 || len(n.Chunks) != 1 {
			t.Errorf("%s: node without sizes = %+v", tc.name, n)
		}
	}
}

func TestCheckpointRefusals(t *testing.T) {
	k := testKeys(t)
	other, err := areacrypt.Derive(testArea, bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	good := sealedCheckpoint(t, k, 3, map[string]any{"seq": 3, "entries": []int{}})
	for name, tc := range map[string]struct {
		hdrSeq uint64
		body   []byte
	}{
		"sealed for another seq": {4, good},
		"another key":            {3, sealedCheckpoint(t, other, 3, map[string]any{"seq": 3, "entries": []int{}})},
		"doc seq mismatch":       {3, sealedCheckpoint(t, k, 3, map[string]any{"seq": 5, "entries": []int{}})},
		"bad time":               {3, sealedCheckpoint(t, k, 3, map[string]any{"seq": 3, "time": "yesterday", "entries": []int{}})},
		"not gzip":               {3, k.SealCheckpoint(3, []byte("plain"))},
	} {
		srv := serveCheckpoint(t, tc.hdrSeq, tc.body)
		if _, err := New(Target{BaseURL: srv.URL}, k, nil).LatestCheckpoint(context.Background()); !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: err = %v, want ErrUnavailable", name, err)
		}
	}
}

// TestHostileEntriesAreRefused: a remote entry may not carry a path that
// leaves the working copy, nor one sealed under another file's id.
func TestHostileEntriesAreRefused(t *testing.T) {
	k := testKeys(t)
	const v = "00112233445566778899aabbccddeeff"
	fields := `"type":"file","size":0,"exec":false,"mtime":"2026-12-20T10:00:00Z","target":"","chunks":[],"writer":"w"`
	for _, path := range []string{"/../etc/passwd", "/a/../../b", "/a//b", "/a/./b", "rel/x", "/a/b/", "/", "/ctl\x01"} {
		fid := k.FileID(path)
		b, _ := json.Marshal(map[string]any{"path": k.SealPath(fid, path)})
		plain := string(b[:len(b)-1]) + "," + fields + "}"
		e := Entry{FileID: fid, NewVersionID: v, Kind: KindPut, Payload: k.SealEntry(fid, v, []byte(plain))}
		tree := NewTree(k)
		if err := tree.Apply(Record{Seq: 1, Entries: []Entry{e}}); !errors.Is(err, ErrPayload) {
			t.Errorf("path %q: err = %v, want ErrPayload", path, err)
		}
		if len(tree.Nodes) != 0 {
			t.Errorf("path %q reached the tree", path)
		}
	}
	// A valid path sealed under the id of another path.
	good, bad := "/ok/a", "/ok/b"
	fid := k.FileID(bad)
	b, _ := json.Marshal(map[string]any{"path": k.SealPath(fid, good)})
	plain := string(b[:len(b)-1]) + "," + fields + "}"
	e := Entry{FileID: fid, NewVersionID: v, Kind: KindPut, Payload: k.SealEntry(fid, v, []byte(plain))}
	if err := NewTree(k).Apply(Record{Seq: 1, Entries: []Entry{e}}); !errors.Is(err, ErrPayload) {
		t.Errorf("moved entry: err = %v, want ErrPayload", err)
	}
	// A tampered payload does not open.
	e.Payload[len(e.Payload)-1] ^= 1
	if err := NewTree(k).Apply(Record{Seq: 1, Entries: []Entry{e}}); !errors.Is(err, ErrPayload) {
		t.Errorf("tampered entry: err = %v, want ErrPayload", err)
	}
	// Entry builders refuse such paths too.
	c := New(Target{BaseURL: "http://unused"}, k, nil)
	if _, err := c.PutEntry("/a/../b", Node{Type: TypeDir}, "", "w"); !errors.Is(err, ErrInvalidPath) {
		t.Errorf("PutEntry unclean path = %v", err)
	}
	if _, err := c.DeleteEntry("rel", "v", "w"); !errors.Is(err, ErrInvalidPath) {
		t.Errorf("DeleteEntry unclean path = %v", err)
	}
}

// --- the gateway-written area ---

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

type gatewayFixture struct {
	AreaID        string            `json:"area_id"`
	DEKHex        string            `json:"dek_hex"`
	CheckpointSeq uint64            `json:"checkpoint_seq"`
	Checkpoint    []byte            `json:"checkpoint"`
	HeadSeq       uint64            `json:"head_seq"`
	OldestSeq     uint64            `json:"oldest_seq"`
	Records       []Record          `json:"records"`
	Chunks        map[string][]byte `json:"chunks"`
	SHA256        map[string]string `json:"sha256"`
	Expected      []fixtureNode     `json:"expected"`
}

// replayFixture serves the fixture's checkpoint, journal tail and chunks the
// way a storage server does.
func replayFixture(t *testing.T, fx *gatewayFixture) *httptest.Server {
	t.Helper()
	prefix := "/v1/areas/" + fx.AreaID
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+prefix+"/checkpoints/latest", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-OP-Area-Checkpoint-Seq", strconv.FormatUint(fx.CheckpointSeq, 10))
		_, _ = w.Write(fx.Checkpoint)
	})
	mux.HandleFunc("GET "+prefix+"/journal", func(w http.ResponseWriter, r *http.Request) {
		from, _ := strconv.ParseUint(r.URL.Query().Get("from"), 10, 64)
		if from < fx.OldestSeq {
			w.WriteHeader(http.StatusGone)
			_, _ = io.WriteString(w, `{"code":"area.journal_truncated"}`)
			return
		}
		page := Page{Records: []Record{}, HeadSeq: fx.HeadSeq, OldestSeq: fx.OldestSeq}
		for _, rec := range fx.Records {
			if rec.Seq >= from {
				page.Records = append(page.Records, rec)
			}
		}
		_ = json.NewEncoder(w).Encode(page)
	})
	mux.HandleFunc("POST "+prefix+"/chunks/batch-get", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			IDs []string `json:"ids"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		for _, id := range req.IDs {
			sealed, ok := fx.Chunks[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"code":"area.chunk_not_found"}`)
				return
			}
			var head [4]byte
			binary.BigEndian.PutUint32(head[:], uint32(len(id)+len(sealed)))
			_, _ = w.Write(head[:])
			_, _ = io.WriteString(w, id)
			_, _ = w.Write(sealed)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// TestTreeFromGatewayWrittenArea replays testdata/gateway-area.json, an area
// the gateway's own client wrote (a checkpoint, then a journal tail), and
// checks the agent's tree and content against what the gateway saw. See
// TestWriteAgentFixture in gateway/backend/internal/areas/agent_fixture_test.go
// (TestWriteAgentFixture) for how to regenerate the file.
func TestTreeFromGatewayWrittenArea(t *testing.T) {
	raw, err := os.ReadFile("testdata/gateway-area.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx gatewayFixture
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatal(err)
	}
	dek, _ := hex.DecodeString(fx.DEKHex)
	keys, err := areacrypt.Derive(fx.AreaID, dek)
	if err != nil {
		t.Fatal(err)
	}
	srv := replayFixture(t, &fx)
	c := New(Target{BaseURL: srv.URL, Secret: "any"}, keys, nil)
	ctx := context.Background()

	tree, err := c.LoadTree(ctx)
	if err != nil {
		t.Fatalf("LoadTree: %v", err)
	}
	if tree.Seq != fx.HeadSeq {
		t.Errorf("tree seq = %d, want %d", tree.Seq, fx.HeadSeq)
	}
	if tree.Time.IsZero() {
		t.Error("tree time is zero after a journal tail")
	}
	var wantPaths []string
	for _, e := range fx.Expected {
		wantPaths = append(wantPaths, e.Path)
	}
	for _, e := range fx.Expected {
		n, ok := tree.Nodes[e.Path]
		if !ok {
			t.Errorf("tree lacks %s", e.Path)
			continue
		}
		want := Node{
			Type: e.Type, Size: e.Size, Exec: e.Exec, MTime: e.MTime, Target: e.Target,
			VersionID: e.VersionID, FileID: e.FileID, Chunks: e.Chunks, Sizes: e.Sizes,
		}
		if n.Type != want.Type || n.Size != want.Size || n.Exec != want.Exec || !n.MTime.Equal(want.MTime) ||
			n.Target != want.Target || n.VersionID != want.VersionID || n.FileID != want.FileID ||
			!slices.Equal(n.Chunks, want.Chunks) || !slices.Equal(n.Sizes, want.Sizes) {
			t.Errorf("%s: node = %+v, want %+v", e.Path, n, want)
		}
	}
	for _, p := range tree.Paths() {
		if !slices.Contains(wantPaths, p) {
			t.Errorf("tree has %s, which the gateway does not list", p)
		}
	}
	files := 0
	for p, n := range tree.Nodes {
		if n.Type != TypeFile {
			continue
		}
		files++
		if n.Sizes == nil && len(n.Chunks) > 0 {
			t.Errorf("%s: gateway-written file has no chunk sizes", p)
		}
		parts, err := c.GetBatch(ctx, n.Chunks)
		if err != nil {
			t.Fatalf("%s: GetBatch: %v", p, err)
		}
		sum := sha256.New()
		var total int64
		for i, part := range parts {
			sum.Write(part)
			total += int64(len(part))
			if n.Sizes != nil && n.Sizes[i] != int64(len(part)) {
				t.Errorf("%s: chunk %d is %d bytes, payload says %d", p, i, len(part), n.Sizes[i])
			}
		}
		if total != n.Size || hex.EncodeToString(sum.Sum(nil)) != fx.SHA256[p] {
			t.Errorf("%s: content (%d bytes) does not match the gateway's (%d bytes, sha256 %s)", p, total, n.Size, fx.SHA256[p])
		}
	}
	if files != len(fx.SHA256) {
		t.Errorf("tree holds %d files, the fixture records %d", files, len(fx.SHA256))
	}
	// The deleted files stay deleted and the overwritten one is at its head.
	for _, gone := range []string{"/docs/a.txt", "/docs/gone.txt"} {
		if _, ok := tree.Nodes[gone]; ok {
			t.Errorf("%s was deleted but is in the tree", gone)
		}
	}
}

// TestStreamScannerError: a line over the limit is an error, not the graceful
// end (io.EOF) of a stream.
func TestStreamScannerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		chunk := bytes.Repeat([]byte("x"), 1<<20)
		for range maxStreamLine/len(chunk) + 2 {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	c := New(Target{BaseURL: srv.URL}, testKeys(t), nil)
	err := c.Stream(context.Background(), 1, func(Record) error { return nil })
	if !errors.Is(err, ErrUnavailable) || errors.Is(err, io.EOF) {
		t.Fatalf("over-long line = %v, want ErrUnavailable", err)
	}
}

// TestApplyMoveAndTypeChange: a move is a put at the new path plus a delete of
// the old id; a file replaced by a directory at the same path keeps one node.
func TestApplyMoveAndTypeChange(t *testing.T) {
	k := testKeys(t)
	c := New(Target{BaseURL: "http://unused"}, k, nil)
	chunk := strings.Repeat("cd", 32)
	file := Node{Type: TypeFile, Size: 3, Chunks: []string{chunk}, Sizes: []int64{3}, MTime: time.Unix(1, 0).UTC()}
	entry := func(e Entry, err error) Entry {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	oldPut := entry(c.PutEntry("/a/old.txt", file, "", "w"))
	apply := func(tr *Tree, es ...Entry) {
		t.Helper()
		if err := tr.Apply(Record{Seq: tr.Seq + 1, Entries: es}); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("move", func(t *testing.T) {
		tr := NewTree(k)
		apply(tr, oldPut)
		newPut := entry(c.PutEntry("/b/new.txt", file, "", "w"))
		apply(tr, newPut, entry(c.DeleteEntry("/a/old.txt", oldPut.NewVersionID, "w")))
		if got := tr.Paths(); !slices.Equal(got, []string{"/b/new.txt"}) {
			t.Fatalf("paths = %v, want only the new one", got)
		}
		if n := tr.Nodes["/b/new.txt"]; n.VersionID != newPut.NewVersionID || n.FileID != newPut.FileID {
			t.Fatalf("node = %+v", n)
		}
		if len(tr.byID) != 1 {
			t.Fatalf("byID = %v", tr.byID)
		}
	})
	t.Run("file to dir", func(t *testing.T) {
		tr := NewTree(k)
		apply(tr, oldPut)
		dir := entry(c.PutEntry("/a/old.txt", Node{Type: TypeDir, MTime: time.Unix(2, 0).UTC()}, oldPut.NewVersionID, "w"))
		apply(tr, dir)
		n, ok := tr.Nodes["/a/old.txt"]
		if len(tr.Nodes) != 1 || !ok || n.Type != TypeDir || len(n.Chunks) != 0 || n.Size != 0 || n.VersionID != dir.NewVersionID {
			t.Fatalf("nodes = %+v", tr.Nodes)
		}
	})
}
