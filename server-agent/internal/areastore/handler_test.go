// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areastore

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	hArea     = "far_0123456789abcdef0123456789abcdef"
	otherArea = "far_fedcba9876543210fedcba9876543210"
	adminKey  = "admin-secret"
	rwKey     = "rw-secret"
	roKey     = "ro-secret"
)

func hSum(secret string) string {
	h := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(h[:])
}

// otherKey is the admin secret of otherArea (it shares nothing with hArea's).
const otherKey = "other-admin-secret"

func grantDoc(quota int64, areas ...string) transfer.Document {
	d := transfer.Document{Storage: &transfer.StorageSection{}}
	for _, id := range areas {
		keys := []transfer.AreaKey{
			{SecretSHA256: hSum(adminKey), Access: "admin"},
			{SecretSHA256: hSum(rwKey), Access: "rw"},
			{SecretSHA256: hSum(roKey), Access: "ro"},
		}
		if id == otherArea {
			keys = []transfer.AreaKey{{SecretSHA256: hSum(otherKey), Access: "admin"}}
		}
		d.Storage.Areas = append(d.Storage.Areas, transfer.AreaGrant{AreaID: id, QuotaBytes: quota, Keys: keys})
	}
	return d
}

type env struct {
	t   *testing.T
	svc *Service
	srv *httptest.Server
	dir string
	now time.Time
	mu  sync.Mutex
}

func newEnv(t *testing.T, quota int64) *env {
	t.Helper()
	e := &env{t: t, dir: t.TempDir(), now: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	e.svc = New(e.dir, func() time.Time { e.mu.Lock(); defer e.mu.Unlock(); return e.now })
	e.svc.heartbeat = 50 * time.Millisecond
	e.svc.Apply(grantDoc(quota, hArea))
	e.srv = httptest.NewServer(e.svc.Handler())
	t.Cleanup(func() { e.srv.Close(); _ = e.svc.Close() })
	return e
}

func (e *env) advance(d time.Duration) { e.mu.Lock(); e.now = e.now.Add(d); e.mu.Unlock() }

func (e *env) do(method, path, key string, body io.Reader) *http.Response {
	e.t.Helper()
	req, err := http.NewRequest(method, e.srv.URL+"/v1/areas/"+hArea+path, body)
	if err != nil {
		e.t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	return resp
}

func (e *env) json(method, path, key string, v any) *http.Response {
	e.t.Helper()
	b, _ := json.Marshal(v)
	return e.do(method, path, key, bytes.NewReader(b))
}

func readBody(t *testing.T, resp *http.Response) []byte {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func wantStatus(t *testing.T, resp *http.Response, status int, code string) []byte {
	t.Helper()
	b := readBody(t, resp)
	if resp.StatusCode != status {
		t.Fatalf("status %d, want %d (%s)", resp.StatusCode, status, b)
	}
	if code != "" {
		var e struct{ Code string }
		_ = json.Unmarshal(b, &e)
		if e.Code != code {
			t.Fatalf("code %q, want %q (%s)", e.Code, code, b)
		}
		if resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("error answer is cacheable")
		}
	}
	return b
}

func hChunkID(name string) string {
	h := sha256.Sum256([]byte(name))
	return hex.EncodeToString(h[:])
}

func putOne(e *env, id string, data []byte) {
	e.t.Helper()
	wantStatus(e.t, e.do("PUT", "/chunks/"+id, rwKey, bytes.NewReader(data)), 204, "")
}

func hEntry(file, version, base string) Entry {
	return Entry{FileID: hChunkID(file), NewVersionID: strings.Repeat(version, 32)[:32], BaseVersionID: base, Kind: KindPut, Payload: []byte("sealed")}
}

func TestAreaAuthOrder(t *testing.T) {
	e := newEnv(t, 0)
	e.svc.Apply(grantDoc(0, hArea, otherArea))
	// no key
	resp := e.do("GET", "/usage", "", nil)
	if resp.Header.Get("WWW-Authenticate") != "Bearer" {
		t.Fatal("no WWW-Authenticate")
	}
	wantStatus(t, resp, 401, codeUnauthorized)
	// wrong key
	wantStatus(t, e.do("GET", "/usage", "nope", nil), 401, codeUnauthorized)
	// ro key on a write route
	wantStatus(t, e.json("POST", "/journal", roKey, appendRequest{Entries: []Entry{hEntry("a", "1", "")}}), 403, codeForbidden)
	wantStatus(t, e.do("PUT", "/chunks/"+hChunkID("x"), roKey, strings.NewReader("x")), 403, codeForbidden)
	// rw key on an admin route
	wantStatus(t, e.do("GET", "/chunks", rwKey, nil), 403, codeForbidden)
	wantStatus(t, e.do("DELETE", "", rwKey, nil), 403, codeForbidden)
	// unknown area with a valid-looking key, and a malformed id
	for _, area := range []string{"far_00000000000000000000000000000000", "nonsense"} {
		req, _ := http.NewRequest("GET", e.srv.URL+"/v1/areas/"+area+"/usage", nil)
		req.Header.Set("Authorization", "Bearer "+adminKey)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		wantStatus(t, r, 401, codeUnauthorized)
	}
	// every level reads usage
	for _, k := range []string{roKey, rwKey, adminKey} {
		wantStatus(t, e.do("GET", "/usage", k, nil), 200, "")
	}
}

func TestChunkPutGetMissing(t *testing.T) {
	e := newEnv(t, 0)
	id := hChunkID("one")
	var m struct{ Missing []string }
	b := wantStatus(t, e.json("POST", "/chunks/missing", roKey, idsRequest{IDs: []string{id}}), 200, "")
	_ = json.Unmarshal(b, &m)
	if len(m.Missing) != 1 || m.Missing[0] != id {
		t.Fatalf("missing %v", m.Missing)
	}
	putOne(e, id, []byte("sealed-bytes"))
	putOne(e, id, []byte("sealed-bytes")) // idempotent
	b = wantStatus(t, e.json("POST", "/chunks/missing", roKey, idsRequest{IDs: []string{id}}), 200, "")
	if string(b) != "{\"missing\":[]}\n" {
		t.Fatalf("missing after put: %s", b)
	}
	resp := e.do("GET", "/chunks/"+id, roKey, nil)
	if got := readBody(t, resp); string(got) != "sealed-bytes" {
		t.Fatalf("got %q", got)
	}
	resp = e.do("HEAD", "/chunks/"+id, roKey, nil)
	if resp.StatusCode != 200 || resp.ContentLength != 12 {
		t.Fatalf("HEAD %d %d", resp.StatusCode, resp.ContentLength)
	}
	wantStatus(t, e.do("GET", "/chunks/"+hChunkID("absent"), roKey, nil), 404, codeChunkNotFound)
	wantStatus(t, e.do("PUT", "/chunks/not-hex", rwKey, strings.NewReader("x")), 400, codeInvalidRequest)
	// a body over the chunk limit is refused by its Content-Length
	big := bytes.NewReader(make([]byte, MaxChunkSize+1))
	wantStatus(t, e.do("PUT", "/chunks/"+hChunkID("big"), rwKey, big), 413, codeTooLarge)
	over := make([]string, MaxIDs+1)
	for i := range over {
		over[i] = id
	}
	wantStatus(t, e.json("POST", "/chunks/missing", roKey, idsRequest{IDs: over}), 413, codeTooLarge)
	wantStatus(t, e.do("POST", "/chunks/missing", roKey, strings.NewReader("{bad")), 400, codeInvalidRequest)
}

func TestChunkQuota507(t *testing.T) {
	e := newEnv(t, 40)
	wantStatus(t, e.do("PUT", "/chunks/"+hChunkID("q1"), rwKey, bytes.NewReader(make([]byte, 30))), 204, "")
	wantStatus(t, e.do("PUT", "/chunks/"+hChunkID("q2"), rwKey, bytes.NewReader(make([]byte, 30))), 507, codeQuotaExceeded)
}

func frame(id string, data []byte) []byte {
	var b bytes.Buffer
	_ = binary.Write(&b, binary.BigEndian, uint32(64+len(data)))
	b.WriteString(id)
	b.Write(data)
	return b.Bytes()
}

func TestBatchGetPutFraming(t *testing.T) {
	e := newEnv(t, 0)
	var in bytes.Buffer
	var ids []string
	want := map[string][]byte{}
	for i := range 5 {
		id := hChunkID(fmt.Sprint("b", i))
		data := bytes.Repeat([]byte{byte('a' + i)}, 100*(i+1))
		ids = append(ids, id)
		want[id] = data
		in.Write(frame(id, data))
	}
	// one chunk already stored: its frame must be skipped, not desync
	putOne(e, ids[2], want[ids[2]])
	b := wantStatus(t, e.do("POST", "/chunks/batch-put", rwKey, bytes.NewReader(in.Bytes())), 200, "")
	if string(b) != "{\"stored\":5}\n" {
		t.Fatalf("stored: %s", b)
	}
	resp := e.json("POST", "/chunks/batch-get", roKey, idsRequest{IDs: ids})
	out := readBody(t, resp)
	for _, id := range ids {
		n := binary.BigEndian.Uint32(out[:4])
		gotID, data := string(out[4:68]), out[68:4+n]
		if gotID != id || !bytes.Equal(data, want[id]) {
			t.Fatalf("frame for %s wrong", id)
		}
		out = out[4+n:]
	}
	if len(out) != 0 {
		t.Fatalf("%d trailing bytes", len(out))
	}
	wantStatus(t, e.json("POST", "/chunks/batch-get", roKey, idsRequest{IDs: []string{hChunkID("nope")}}), 404, codeChunkNotFound)
	// a truncated frame and a bad length are 400
	wantStatus(t, e.do("POST", "/chunks/batch-put", rwKey, bytes.NewReader(in.Bytes()[:30])), 400, codeInvalidRequest)
	wantStatus(t, e.do("POST", "/chunks/batch-put", rwKey, bytes.NewReader([]byte{0, 0, 0, 5, 1, 2, 3, 4, 5})), 400, codeInvalidRequest)
	wantStatus(t, e.do("POST", "/chunks/batch-put", roKey, bytes.NewReader(in.Bytes())), 403, codeForbidden)
}

func TestChunkListAndDeleteGraceOnStorageClock(t *testing.T) {
	e := newEnv(t, 0)
	old, fresh := hChunkID("old"), hChunkID("fresh")
	putOne(e, old, []byte("old"))
	e.advance(2 * time.Hour)
	putOne(e, fresh, []byte("fresh"))
	b := wantStatus(t, e.do("GET", "/chunks?limit=10", adminKey, nil), 200, "")
	var list struct {
		Chunks []ChunkInfo
		Next   string
	}
	_ = json.Unmarshal(b, &list)
	if len(list.Chunks) != 2 {
		t.Fatalf("list %s", b)
	}
	b = wantStatus(t, e.json("POST", "/chunks/delete", adminKey, deleteRequest{IDs: []string{old, fresh}, GraceSeconds: 3600}), 200, "")
	if string(b) != "{\"deleted\":1,\"kept_recent\":1}\n" {
		t.Fatalf("delete: %s", b)
	}
	wantStatus(t, e.json("POST", "/chunks/delete", adminKey, deleteRequest{IDs: []string{fresh}, GraceSeconds: -1}), 400, codeInvalidRequest)
}

func TestJournalAppendConflict409Body(t *testing.T) {
	e := newEnv(t, 0)
	first := hEntry("f", "a", "")
	b := wantStatus(t, e.json("POST", "/journal", rwKey, appendRequest{Entries: []Entry{first}}), 200, "")
	var ok struct {
		Seq  uint64
		Time time.Time
	}
	_ = json.Unmarshal(b, &ok)
	if ok.Seq != 1 || !ok.Time.Equal(e.now) {
		t.Fatalf("append answer %s", b)
	}
	stale := hEntry("f", "b", "")
	resp := e.json("POST", "/journal", rwKey, appendRequest{Entries: []Entry{stale}})
	b = wantStatus(t, resp, 409, codeConflict)
	var c struct {
		Code      string
		Conflicts []struct {
			FileID        string `json:"file_id"`
			HeadVersionID string `json:"head_version_id"`
			Deleted       bool   `json:"deleted"`
		}
	}
	_ = json.Unmarshal(b, &c)
	if len(c.Conflicts) != 1 || c.Conflicts[0].FileID != first.FileID || c.Conflicts[0].HeadVersionID != first.NewVersionID {
		t.Fatalf("conflict body %s", b)
	}
	// reads
	b = wantStatus(t, e.do("GET", "/journal?from=1&limit=10", roKey, nil), 200, "")
	var page struct {
		Records   []Record
		HeadSeq   uint64 `json:"head_seq"`
		OldestSeq uint64 `json:"oldest_seq"`
	}
	_ = json.Unmarshal(b, &page)
	if len(page.Records) != 1 || page.HeadSeq != 1 || page.OldestSeq != 1 || string(page.Records[0].Entries[0].Payload) != "sealed" {
		t.Fatalf("read page %s", b)
	}
	wantStatus(t, e.json("POST", "/journal", rwKey, appendRequest{}), 400, codeInvalidRequest)
	big := hEntry("g", "c", "")
	big.Payload = make([]byte, MaxPayloadSize+1)
	wantStatus(t, e.json("POST", "/journal", rwKey, appendRequest{Entries: []Entry{big}}), 413, codeTooLarge)
	wantStatus(t, e.do("GET", "/journal?from=x", roKey, nil), 400, codeInvalidRequest)
}

type streamReader struct {
	resp *http.Response
	sc   *bufio.Scanner
}

func (e *env) stream(from uint64) *streamReader {
	e.t.Helper()
	resp := e.do("GET", fmt.Sprintf("/journal/stream?from=%d", from), roKey, nil)
	if resp.StatusCode != 200 {
		e.t.Fatalf("stream status %d", resp.StatusCode)
	}
	return &streamReader{resp: resp, sc: bufio.NewScanner(resp.Body)}
}

func (s *streamReader) next(t *testing.T) string {
	t.Helper()
	done := make(chan string, 1)
	go func() {
		if s.sc.Scan() {
			done <- s.sc.Text()
		} else {
			done <- "<eof>"
		}
	}()
	select {
	case l := <-done:
		return l
	case <-time.After(5 * time.Second):
		t.Fatal("stream stalled")
		return ""
	}
}

func TestStreamDeliversAndHeartbeats(t *testing.T) {
	e := newEnv(t, 0)
	s := e.stream(0)
	defer s.resp.Body.Close()
	// idle: a heartbeat arrives (50 ms in tests)
	if l := s.next(t); l != `{"heartbeat":true}` {
		t.Fatalf("first line %q", l)
	}
	wantStatus(t, e.json("POST", "/journal", rwKey, appendRequest{Entries: []Entry{hEntry("s", "d", "")}}), 200, "")
	for {
		l := s.next(t)
		if l == `{"heartbeat":true}` {
			continue
		}
		var rec Record
		if err := json.Unmarshal([]byte(l), &rec); err != nil || rec.Seq != 1 || len(rec.Entries) != 1 {
			t.Fatalf("line %q", l)
		}
		break
	}
}

func TestStreamEndsWhenGrantRemoved(t *testing.T) {
	e := newEnv(t, 0)
	s := e.stream(0)
	defer s.resp.Body.Close()
	e.svc.Apply(transfer.Document{})
	for {
		if l := s.next(t); l == "<eof>" {
			return
		}
	}
}

func TestStreamTruncated410(t *testing.T) {
	e := newEnv(t, 0)
	for i := range 3 {
		wantStatus(t, e.json("POST", "/journal", rwKey, appendRequest{Entries: []Entry{hEntry(fmt.Sprint("t", i), "e", "")}}), 200, "")
	}
	wantStatus(t, e.do("PUT", "/checkpoints/2", rwKey, strings.NewReader("ckpt")), 204, "")
	wantStatus(t, e.json("POST", "/compact", adminKey, compactRequest{TruncateThroughSeq: 2}), 204, "")
	wantStatus(t, e.do("GET", "/journal/stream?from=1", roKey, nil), 410, codeJournalTruncated)
	wantStatus(t, e.do("GET", "/journal?from=1", roKey, nil), 410, codeJournalTruncated)
	// from 0 starts at the oldest retained record
	s := e.stream(0)
	defer s.resp.Body.Close()
	var rec Record
	_ = json.Unmarshal([]byte(s.next(t)), &rec)
	if rec.Seq != 3 {
		t.Fatalf("first record seq %d", rec.Seq)
	}
}

func TestCheckpointsAndCompact(t *testing.T) {
	e := newEnv(t, 0)
	wantStatus(t, e.do("GET", "/checkpoints/latest", roKey, nil), 404, codeCheckpointMissing)
	wantStatus(t, e.json("POST", "/journal", rwKey, appendRequest{Entries: []Entry{hEntry("c", "1", "")}}), 200, "")
	wantStatus(t, e.do("PUT", "/checkpoints/1", rwKey, strings.NewReader("tree-one")), 204, "")
	resp := e.do("GET", "/checkpoints/latest", roKey, nil)
	if resp.Header.Get("X-OP-Area-Checkpoint-Seq") != "1" {
		t.Fatalf("seq header %q", resp.Header.Get("X-OP-Area-Checkpoint-Seq"))
	}
	if b := readBody(t, resp); string(b) != "tree-one" {
		t.Fatalf("checkpoint %q", b)
	}
	wantStatus(t, e.do("PUT", "/checkpoints/9", rwKey, strings.NewReader("x")), 400, codeInvalidRequest)
	wantStatus(t, e.json("POST", "/journal", rwKey, appendRequest{Entries: []Entry{hEntry("c2", "2", "")}}), 200, "")
	wantStatus(t, e.json("POST", "/compact", adminKey, compactRequest{TruncateThroughSeq: 2}), 409, codeNoCheckpoint)
	head := hEntry("c", "1", "")
	wantStatus(t, e.json("POST", "/compact", adminKey, compactRequest{Drop: []EntryRef{{Seq: 1, FileID: head.FileID, VersionID: head.NewVersionID}}}), 409, codeDropHead)
}

func TestCheckpointQuotaRWBoundAdminNot(t *testing.T) {
	e := newEnv(t, 10)
	wantStatus(t, e.json("POST", "/journal", rwKey, appendRequest{Entries: []Entry{hEntry("q", "1", "")}}), 200, "")
	data := strings.NewReader(strings.Repeat("z", 100))
	wantStatus(t, e.do("PUT", "/checkpoints/1", rwKey, data), 507, codeQuotaExceeded)
	wantStatus(t, e.do("PUT", "/checkpoints/1", adminKey, strings.NewReader(strings.Repeat("z", 100))), 204, "")
}

func TestPurgeStaysPurgedUntilRegrant(t *testing.T) {
	e := newEnv(t, 0)
	putOne(e, hChunkID("p"), []byte("data"))
	var u AreaUsage
	_ = json.Unmarshal(wantStatus(t, e.do("GET", "/usage", roKey, nil), 200, ""), &u)
	if u.ChunkCount != 1 || u.StoredBytes != 4 {
		t.Fatalf("usage %+v", u)
	}
	wantStatus(t, e.do("DELETE", "", adminKey, nil), 204, "")
	wantStatus(t, e.do("GET", "/usage", roKey, nil), 410, codePurged)
	wantStatus(t, e.do("DELETE", "", adminKey, nil), 410, codePurged)
	// Report lists it with zero usage and does not re-create the directory.
	rep := e.svc.Report()
	if len(rep.Areas) != 1 || rep.Areas[0].AreaID != hArea || rep.Areas[0].ChunkCount != 0 || rep.Areas[0].Error != "" {
		t.Fatalf("report %+v", rep.Areas)
	}
	if _, err := os.Stat(filepath.Join(e.dir, hArea)); !os.IsNotExist(err) {
		t.Fatalf("purged area directory exists again: %v", err)
	}
	// Applying the same grant keeps it purged; leaving the grant and coming
	// back starts fresh.
	e.svc.Apply(grantDoc(0, hArea))
	wantStatus(t, e.do("GET", "/usage", roKey, nil), 410, codePurged)
	e.svc.Apply(transfer.Document{})
	e.svc.Apply(grantDoc(0, hArea))
	_ = json.Unmarshal(wantStatus(t, e.do("GET", "/usage", roKey, nil), 200, ""), &u)
	if u.ChunkCount != 0 || u.HeadSeq != 0 {
		t.Fatalf("fresh area usage %+v", u)
	}
}

// A purge that raced an Apply removing the area must not leave the purged
// flag behind: the flag lasts until the area leaves the grant, and it has
// left already. A later re-grant starts fresh instead of answering 410.
func TestPurgeAfterGrantRemovedLeavesNoFlag(t *testing.T) {
	e := newEnv(t, 0)
	putOne(e, hChunkID("p"), []byte("data"))
	st, err := e.svc.store(hArea)
	if err != nil {
		t.Fatal(err)
	}
	// The DELETE request authenticated against the grant, then Apply removed it.
	e.svc.Apply(transfer.Document{})
	if err := e.svc.purge(hArea, st); err != nil {
		t.Fatal(err)
	}
	e.svc.Apply(grantDoc(0, hArea))
	var u AreaUsage
	_ = json.Unmarshal(wantStatus(t, e.do("GET", "/usage", roKey, nil), 200, ""), &u)
	if u.ChunkCount != 0 || u.HeadSeq != 0 {
		t.Fatalf("re-granted area usage %+v, want a fresh area", u)
	}
}

func TestCrossAreaKeysAreRefused(t *testing.T) {
	e := newEnv(t, 0)
	e.svc.Apply(grantDoc(0, hArea, otherArea))
	other := func(key string) *http.Response {
		req, _ := http.NewRequest("GET", e.srv.URL+"/v1/areas/"+otherArea+"/usage", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	wantStatus(t, e.do("GET", "/usage", otherKey, nil), 401, codeUnauthorized)
	for _, k := range []string{adminKey, rwKey, roKey} {
		wantStatus(t, other(k), 401, codeUnauthorized)
	}
	wantStatus(t, other(otherKey), 200, "")
}

func TestBatchPutIncompleteFrameIs400(t *testing.T) {
	e := newEnv(t, 0)
	id := hChunkID("inc")
	putOne(e, id, []byte("0123456789"))
	// the chunk exists; its frame is cut short
	f := frame(id, []byte("0123456789"))
	wantStatus(t, e.do("POST", "/chunks/batch-put", rwKey, bytes.NewReader(f[:len(f)-3])), 400, codeInvalidRequest)
}

func TestAppendTooManyEntries413(t *testing.T) {
	e := newEnv(t, 0)
	entries := make([]Entry, MaxAppendEntries+1)
	for i := range entries {
		entries[i] = hEntry(fmt.Sprint("m", i), "1", "")
	}
	wantStatus(t, e.json("POST", "/journal", rwKey, appendRequest{Entries: entries}), 413, codeTooLarge)
}

func TestChunkListBadLimit400(t *testing.T) {
	e := newEnv(t, 0)
	wantStatus(t, e.do("GET", "/chunks?limit=abc", adminKey, nil), 400, codeInvalidRequest)
}

func TestUnmatchedRoutesAnswerAreaJSON(t *testing.T) {
	e := newEnv(t, 0)
	wantStatus(t, e.do("GET", "/nothing", roKey, nil), 404, codeNotFound)
	wantStatus(t, e.do("DELETE", "/", adminKey, nil), 404, codeNotFound)
	resp := e.do("PATCH", "/usage", roKey, nil)
	if allow := resp.Header.Get("Allow"); !strings.Contains(allow, "GET") {
		t.Fatalf("Allow %q", allow)
	}
	wantStatus(t, resp, 405, codeMethodNotAllowed)
}

func TestStalledBodyIs408(t *testing.T) {
	old := bodyIdleTimeout
	bodyIdleTimeout = 150 * time.Millisecond
	defer func() { bodyIdleTimeout = old }()
	e := newEnv(t, 0)
	pr, pw := io.Pipe()
	defer pw.Close()
	req, _ := http.NewRequest("PUT", e.srv.URL+"/v1/areas/"+hArea+"/chunks/"+hChunkID("slow"), pr)
	req.ContentLength = 100
	req.Header.Set("Authorization", "Bearer "+rwKey)
	go func() { _, _ = pw.Write([]byte("abc")) }()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	wantStatus(t, resp, 408, codeTimeout)
}

func TestReportListsUsagePerArea(t *testing.T) {
	e := newEnv(t, 0)
	e.svc.Apply(grantDoc(0, hArea, otherArea))
	putOne(e, hChunkID("r"), []byte("12345"))
	wantStatus(t, e.json("POST", "/journal", rwKey, appendRequest{Entries: []Entry{hEntry("r", "1", "")}}), 200, "")
	rep := e.svc.Report()
	if len(rep.Areas) != 2 || rep.Areas[0].AreaID != hArea || rep.Areas[1].AreaID != otherArea {
		t.Fatalf("report %+v", rep.Areas)
	}
	a := rep.Areas[0]
	if a.ChunkCount != 1 || a.HeadSeq != 1 || a.StoredBytes < 5 || a.Error != "" {
		t.Fatalf("area report %+v", a)
	}
	if rep.Areas[1].HeadSeq != 0 || rep.Areas[1].Error != "" {
		t.Fatalf("empty area report %+v", rep.Areas[1])
	}
}

func TestRemovedGrantRefusesButKeepsData(t *testing.T) {
	e := newEnv(t, 0)
	id := hChunkID("keep")
	putOne(e, id, []byte("still here"))
	e.svc.Apply(transfer.Document{Storage: &transfer.StorageSection{}})
	wantStatus(t, e.do("GET", "/chunks/"+id, adminKey, nil), 401, codeUnauthorized)
	if len(e.svc.Report().Areas) != 0 {
		t.Fatal("removed area still reported")
	}
	e.svc.Apply(grantDoc(0, hArea))
	if b := readBody(t, e.do("GET", "/chunks/"+id, roKey, nil)); string(b) != "still here" {
		t.Fatalf("data after re-grant: %q", b)
	}
}

func TestApplyIgnoresMalformedGrants(t *testing.T) {
	e := newEnv(t, 0)
	d := grantDoc(0, hArea)
	d.Storage.Areas[0].Keys = append(d.Storage.Areas[0].Keys,
		transfer.AreaKey{SecretSHA256: "short", Access: "admin"},
		transfer.AreaKey{SecretSHA256: strings.ToUpper(hSum("up")), Access: "admin"},
		transfer.AreaKey{SecretSHA256: hSum("odd"), Access: "root"})
	d.Storage.Areas = append(d.Storage.Areas, transfer.AreaGrant{AreaID: "bad"})
	e.svc.Apply(d)
	wantStatus(t, e.do("GET", "/usage", "odd", nil), 401, codeUnauthorized)
	wantStatus(t, e.do("GET", "/usage", "up", nil), 401, codeUnauthorized)
	if n := len(e.svc.Report().Areas); n != 1 {
		t.Fatalf("%d areas", n)
	}
}

func TestStreamTruncatedMidStreamSaysSo(t *testing.T) {
	e := newEnv(t, 0)
	for i := range 3 {
		wantStatus(t, e.json("POST", "/journal", rwKey, appendRequest{Entries: []Entry{hEntry(fmt.Sprint("u", i), "f", "")}}), 200, "")
	}
	gate := make(chan struct{})
	entered := make(chan struct{})
	var once sync.Once
	e.svc.beforeRead = func() {
		first := false
		once.Do(func() { first = true })
		if first {
			close(entered)
			<-gate
		}
	}
	s := e.stream(1)
	defer s.resp.Body.Close()
	<-entered
	wantStatus(t, e.do("PUT", "/checkpoints/2", rwKey, strings.NewReader("ckpt")), 204, "")
	wantStatus(t, e.json("POST", "/compact", adminKey, compactRequest{TruncateThroughSeq: 2}), 204, "")
	close(gate)
	if l := s.next(t); l != `{"code":"area.journal_truncated"}` {
		t.Fatalf("line %q", l)
	}
	if l := s.next(t); l != "<eof>" {
		t.Fatalf("after the final line: %q", l)
	}
}
