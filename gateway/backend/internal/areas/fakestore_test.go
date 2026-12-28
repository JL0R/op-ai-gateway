// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areas

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeStore is an in-memory double of the storage listener's area routes
// (server-agent internal/areastore). Its wire types are its own, with the
// JSON names copied from the server, so a name the client gets wrong is not
// hidden by a shared type. Append enforces the server's CAS rule exactly:
// every entry is accepted when its base equals the file's head, or when its
// base is "" and the file has no head or a deleted one; a delete needs a
// base; an append is all or nothing.
type fakeStore struct {
	areaID   string
	secret   string // rw key
	roSecret string // ro key

	mu          sync.Mutex
	chunks      map[string][]byte
	quota       int64 // sealed chunk bytes; 0 = unlimited
	records     []fRecord
	history     []fRecord // every record ever appended, never truncated or dropped
	head        uint64
	truncated   uint64
	heads       map[string]fHead
	ckptSeq     uint64
	ckpt        []byte
	ckpts       map[uint64][]byte // every stored checkpoint by seq
	mtimes      map[string]time.Time
	clock       func() time.Time // the storage server's clock
	purged      bool
	notify      chan struct{}
	holdStreams bool
	// muteStreams holds the records like holdStreams and sends no
	// heartbeat either (a subscription that went silent).
	muteStreams bool
	// failReads answers every journal read with 503.
	failReads bool
	// failReadStatus is the status failReads answers with (503 when 0).
	failReadStatus int
	// ungranted answers this many next requests 401 area.unauthorized,
	// like a storage agent that has not fetched the area's grant yet (a
	// negative count: every request); denied counts those answers.
	ungranted int
	denied    int

	requests     int
	missingCalls int
	appendCalls  int
	appendSizes  []int
	storedChunks int // chunks newly stored by batch-put
	chunkReads   int // batch-get and single chunk GET/HEAD calls
	chunkHeads   int // single chunk HEAD calls
	streams      int // subscribe streams answered so far
	maxBatchGet  int // most ids in one batch-get
	ckptReads    int // checkpoint answers served
	journalReads int // journal page reads served
	// lastMarkEpoch is the lease epoch of the newest mark put.
	lastMarkEpoch uint64
	ckptPuts      int
	compactReqs   []fCompactRequest
	chunkDeletes  []fDeleteRequest

	// onChunkList runs (without the lock) before a chunk list is answered.
	onChunkList func()
	// failCompact answers every compact request with 503.
	failCompact bool
	// afterRead runs (without the lock) after a journal page was taken and
	// before it is sent, or refused by failReads.
	afterRead func()

	// onBatchPut runs (without the lock) after a batch-put stored its chunks.
	onBatchPut func()
	// beforeAppend runs (without the lock) before an append is decoded.
	beforeAppend func()
	// stall, when set, holds every checkpoint request until it is closed or
	// the client goes away (a server that accepts and never answers).
	stall   chan struct{}
	stalled int // checkpoint requests held by stall right now
	// stallBatchPut holds batch-puts without reading their body;
	// stallCheckpointBody sends a checkpoint's headers and part of its
	// body, then stops. Both end when the client goes away.
	stallBatchPut       bool
	stallCheckpointBody bool

	// exclusive fences every append with the lease epoch, like an
	// exclusive grant on the storage server.
	exclusive    bool
	leaseHolder  string
	leaseEpoch   uint64
	leaseExpires time.Time
	leaseTTL     time.Duration
	marks        []fMark // ascending by seq
	marksGen     uint64  // the highest generation issued to a mark
	marksLists   int     // marks listings answered
	markDeletes  []uint64
	// noMarks answers the marks routes like a storage server that
	// predates them (404 area.not_found).
	noMarks bool
	// afterMarksListed runs once the marks answer is decided, before it
	// is sent; afterCompact after each compact request that succeeded.
	// Both run without f.mu, to change the marks in a race.
	afterMarksListed func()
	afterCompact     func()

	srv  *httptest.Server
	quit chan struct{} // closed at cleanup: releases every held handler
}

// fMark is a snapshot mark, with the server's JSON names.
type fMark struct {
	Seq         uint64    `json:"seq"`
	Time        time.Time `json:"time"`
	Kind        string    `json:"kind"`
	State       string    `json:"state"`
	LabelSealed string    `json:"label_sealed"`
	Gen         uint64    `json:"gen,omitempty"`
}

type fEntry struct {
	FileID        string `json:"file_id"`
	NewVersionID  string `json:"new_version_id"`
	BaseVersionID string `json:"base_version_id"`
	Kind          string `json:"kind"`
	Payload       []byte `json:"payload,omitempty"`
}

type fRecord struct {
	Seq     uint64    `json:"seq"`
	Time    time.Time `json:"time"`
	Entries []fEntry  `json:"entries"`
}

type fConflict struct {
	FileID        string `json:"file_id"`
	HeadVersionID string `json:"head_version_id"`
	Deleted       bool   `json:"deleted,omitempty"`
}

type fHead struct {
	version string
	deleted bool
}

type fEntryRef struct {
	Seq       uint64 `json:"seq"`
	FileID    string `json:"file_id"`
	VersionID string `json:"version_id"`
}

type fCompactRequest struct {
	TruncateThroughSeq uint64      `json:"truncate_through_seq"`
	Drop               []fEntryRef `json:"drop"`
	MarksGeneration    *uint64     `json:"marks_generation"`
	PlannedHead        *uint64     `json:"planned_head"`
}

type fDeleteRequest struct {
	IDs          []string `json:"ids"`
	GraceSeconds int64    `json:"grace_seconds"`
}

func newFakeStore(t testing.TB, areaID string) *fakeStore {
	f := &fakeStore{
		areaID: areaID, secret: strings.Repeat("ab", 32), roSecret: strings.Repeat("cd", 32),
		chunks: map[string][]byte{}, heads: map[string]fHead{}, notify: make(chan struct{}),
		ckpts: map[uint64][]byte{}, mtimes: map[string]time.Time{}, clock: time.Now,
		quit: make(chan struct{}),
	}
	f.srv = httptest.NewServer(f.handler())
	t.Cleanup(func() {
		// A handler that never read its body does not see the client go
		// away (its context ends only once the body is consumed).
		close(f.quit)
		f.srv.CloseClientConnections()
		f.srv.Close()
	})
	return f
}

func (f *fakeStore) wake() {
	close(f.notify)
	f.notify = make(chan struct{})
}

func fWriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fError(w http.ResponseWriter, status int, code string) {
	fWriteJSON(w, status, map[string]string{"code": code})
}

func isHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func (f *fakeStore) handler() http.Handler {
	mux := http.NewServeMux()
	const a = "/v1/areas/{area}"
	mux.HandleFunc("POST "+a+"/chunks/missing", f.route(false, f.handleMissing))
	mux.HandleFunc("GET "+a+"/chunks/{id}", f.route(false, f.handleChunkGet))
	mux.HandleFunc("POST "+a+"/chunks/batch-get", f.route(false, f.handleBatchGet))
	mux.HandleFunc("POST "+a+"/chunks/batch-put", f.route(true, f.handleBatchPut))
	mux.HandleFunc("POST "+a+"/journal", f.route(true, f.handleAppend))
	mux.HandleFunc("GET "+a+"/journal", f.route(false, f.handleRead))
	mux.HandleFunc("GET "+a+"/journal/stream", f.route(false, f.handleStream))
	mux.HandleFunc("GET "+a+"/checkpoints/latest", f.route(false, f.handleCheckpoint))
	// The admin routes; the fake's rw key is its admin key.
	mux.HandleFunc("PUT "+a+"/checkpoints/{seq}", f.route(true, f.handleCheckpointPut))
	mux.HandleFunc("POST "+a+"/compact", f.route(true, f.handleCompact))
	mux.HandleFunc("GET "+a+"/chunks", f.route(true, f.handleChunkList))
	mux.HandleFunc("POST "+a+"/chunks/delete", f.route(true, f.handleChunkDelete))
	mux.HandleFunc("DELETE "+a, f.route(true, f.handlePurge))
	mux.HandleFunc("GET "+a+"/snapshots", f.route(false, f.handleMarks))
	mux.HandleFunc("POST "+a+"/snapshots", f.route(true, f.handleMarkPut))
	mux.HandleFunc("DELETE "+a+"/snapshots/{seq}", f.route(true, f.handleMarkDelete))
	mux.HandleFunc("POST "+a+"/lease/acquire", f.route(true, f.handleLeaseAcquire))
	mux.HandleFunc("POST "+a+"/lease/renew", f.route(true, f.handleLeaseRenew))
	mux.HandleFunc("POST "+a+"/lease/release", f.route(true, f.handleLeaseRelease))
	mux.HandleFunc("POST "+a+"/lease/break", f.route(true, f.handleLeaseBreak))
	mux.HandleFunc("GET "+a+"/lease", f.route(false, f.handleLease))
	return mux
}

func (f *fakeStore) route(write bool, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests++
		deny := f.ungranted != 0
		if deny {
			f.denied++
			if f.ungranted > 0 {
				f.ungranted--
			}
		}
		f.mu.Unlock()
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if deny || r.PathValue("area") != f.areaID || (tok != f.secret && tok != f.roSecret) {
			fError(w, http.StatusUnauthorized, "area.unauthorized")
			return
		}
		if write && tok != f.secret {
			fError(w, http.StatusForbidden, "area.forbidden")
			return
		}
		f.mu.Lock()
		purged := f.purged
		f.mu.Unlock()
		if purged {
			fError(w, http.StatusGone, "area.purged")
			return
		}
		h(w, r)
	}
}

func (f *fakeStore) handleMissing(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fError(w, http.StatusBadRequest, "area.invalid_request")
		return
	}
	if len(req.IDs) > 1024 {
		fError(w, http.StatusRequestEntityTooLarge, "area.too_large")
		return
	}
	f.mu.Lock()
	f.missingCalls++
	missing := []string{}
	for _, id := range req.IDs {
		if !isHex(id, 64) {
			f.mu.Unlock()
			fError(w, http.StatusBadRequest, "area.invalid_request")
			return
		}
		if _, ok := f.chunks[id]; !ok {
			missing = append(missing, id)
		} else {
			f.mtimes[id] = f.clock() // a missing check refreshes what it finds
		}
	}
	f.mu.Unlock()
	fWriteJSON(w, http.StatusOK, map[string]any{"missing": missing})
}

func (f *fakeStore) handleChunkGet(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.chunkReads++
	if r.Method == http.MethodHead {
		f.chunkHeads++
	}
	b, ok := f.chunks[r.PathValue("id")]
	f.mu.Unlock()
	if !ok {
		fError(w, http.StatusNotFound, "area.chunk_not_found")
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(b)
	}
}

func (f *fakeStore) handleBatchGet(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fError(w, http.StatusBadRequest, "area.invalid_request")
		return
	}
	if len(req.IDs) > 1024 {
		fError(w, http.StatusRequestEntityTooLarge, "area.too_large")
		return
	}
	var out bytes.Buffer
	f.mu.Lock()
	f.chunkReads++
	f.maxBatchGet = max(f.maxBatchGet, len(req.IDs))
	for _, id := range req.IDs {
		b, ok := f.chunks[id]
		if !ok {
			f.mu.Unlock()
			fError(w, http.StatusNotFound, "area.chunk_not_found")
			return
		}
		var head [4]byte
		binary.BigEndian.PutUint32(head[:], uint32(64+len(b)))
		out.Write(head[:])
		out.WriteString(id)
		out.Write(b)
		if out.Len() > 32<<20 {
			f.mu.Unlock()
			fError(w, http.StatusRequestEntityTooLarge, "area.too_large")
			return
		}
	}
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out.Bytes())
}

func (f *fakeStore) handleBatchPut(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	stall := f.stallBatchPut
	f.mu.Unlock()
	if stall {
		f.holdRequest(r)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<20))
	if err != nil {
		fError(w, http.StatusRequestEntityTooLarge, "area.too_large")
		return
	}
	type frame struct {
		id   string
		body []byte
	}
	var frames []frame
	for len(body) > 0 {
		if len(body) < 4+64 {
			fError(w, http.StatusBadRequest, "area.invalid_request")
			return
		}
		n := int(binary.BigEndian.Uint32(body[:4]))
		if n < 64 || n-64 > 4<<20+64 || len(body) < 4+n {
			fError(w, http.StatusBadRequest, "area.invalid_request")
			return
		}
		id := string(body[4 : 4+64])
		if !isHex(id, 64) {
			fError(w, http.StatusBadRequest, "area.invalid_request")
			return
		}
		frames = append(frames, frame{id: id, body: append([]byte(nil), body[4+64:4+n]...)})
		body = body[4+n:]
	}
	f.mu.Lock()
	stored := 0
	for _, fr := range frames {
		if _, ok := f.chunks[fr.id]; ok {
			f.mtimes[fr.id] = f.clock()
			stored++
			continue
		}
		if f.quota > 0 && f.usedLocked()+int64(len(fr.body)) > f.quota {
			f.mu.Unlock()
			fError(w, http.StatusInsufficientStorage, "area.quota_exceeded")
			return
		}
		f.chunks[fr.id] = fr.body
		f.mtimes[fr.id] = f.clock()
		f.storedChunks++
		stored++
	}
	hook := f.onBatchPut
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	fWriteJSON(w, http.StatusOK, map[string]any{"stored": stored})
}

func (f *fakeStore) usedLocked() int64 {
	var n int64
	for _, b := range f.chunks {
		n += int64(len(b))
	}
	return n
}

func fValidEntry(e *fEntry) bool {
	if !isHex(e.FileID, 64) || !isHex(e.NewVersionID, 32) || len(e.Payload) > 1<<20 {
		return false
	}
	if e.BaseVersionID != "" && !isHex(e.BaseVersionID, 32) {
		return false
	}
	switch e.Kind {
	case "put":
		return true
	case "delete":
		return e.BaseVersionID != ""
	}
	return false
}

func (f *fakeStore) handleAppend(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	hook := f.beforeAppend
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	var req struct {
		Entries []fEntry `json:"entries"`
		Epoch   uint64   `json:"epoch"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20)).Decode(&req); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			fError(w, http.StatusRequestEntityTooLarge, "area.too_large")
			return
		}
		fError(w, http.StatusBadRequest, "area.invalid_request")
		return
	}
	if len(req.Entries) > 1000 {
		fError(w, http.StatusRequestEntityTooLarge, "area.too_large")
		return
	}
	for i := range req.Entries {
		if len(req.Entries[i].Payload) > 1<<20 {
			fError(w, http.StatusRequestEntityTooLarge, "area.too_large")
			return
		}
	}
	if len(req.Entries) == 0 {
		fError(w, http.StatusBadRequest, "area.invalid_request")
		return
	}
	for i := range req.Entries {
		if !fValidEntry(&req.Entries[i]) {
			fError(w, http.StatusBadRequest, "area.invalid_request")
			return
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.appendCalls++
	f.appendSizes = append(f.appendSizes, len(req.Entries))
	if f.exclusive && !f.fenceLocked(req.Epoch) {
		fError(w, http.StatusConflict, "area.fenced")
		return
	}
	overlay := map[string]fHead{}
	var conflicts []fConflict
	for i := range req.Entries {
		e := &req.Entries[i]
		cur, ok := overlay[e.FileID]
		if !ok {
			cur, ok = f.heads[e.FileID]
		}
		accept := (ok && e.BaseVersionID == cur.version) || (e.BaseVersionID == "" && (!ok || cur.deleted))
		if !accept {
			conflicts = append(conflicts, fConflict{FileID: e.FileID, HeadVersionID: cur.version, Deleted: cur.deleted})
			continue
		}
		overlay[e.FileID] = fHead{version: e.NewVersionID, deleted: e.Kind == "delete"}
	}
	if len(conflicts) > 0 {
		fWriteJSON(w, http.StatusConflict, map[string]any{"code": "area.conflict", "conflicts": conflicts})
		return
	}
	rec := fRecord{Seq: f.head + 1, Time: f.clock().UTC(), Entries: req.Entries}
	f.records = append(f.records, rec)
	f.history = append(f.history, rec)
	f.head = rec.Seq
	for _, e := range rec.Entries {
		f.heads[e.FileID] = fHead{version: e.NewVersionID, deleted: e.Kind == "delete"}
	}
	f.wake()
	fWriteJSON(w, http.StatusOK, map[string]any{"seq": rec.Seq, "time": rec.Time})
}

// readLocked returns the records from from on (0 = the oldest retained),
// at most limit of them, or false when from is truncated.
func (f *fakeStore) readLocked(from uint64, limit int) ([]fRecord, bool) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	if from == 0 {
		from = f.truncated + 1
	}
	if from <= f.truncated {
		return nil, false
	}
	out := []fRecord{}
	for _, rec := range f.records {
		if rec.Seq >= from && len(out) < limit {
			out = append(out, rec)
		}
	}
	return out, true
}

func (f *fakeStore) handleRead(w http.ResponseWriter, r *http.Request) {
	from, _ := strconv.ParseUint(r.URL.Query().Get("from"), 10, 64)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	f.mu.Lock()
	f.journalReads++
	recs, ok := f.readLocked(from, limit)
	head, oldest := f.head, f.truncated+1
	hook, fail, failStatus := f.afterRead, f.failReads, f.failReadStatus
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	if fail {
		if failStatus != 0 {
			fError(w, failStatus, "area.unknown_key")
			return
		}
		fError(w, http.StatusServiceUnavailable, "area.unavailable")
		return
	}
	if !ok {
		fError(w, http.StatusGone, "area.journal_truncated")
		return
	}
	fWriteJSON(w, http.StatusOK, map[string]any{"records": recs, "head_seq": head, "oldest_seq": oldest})
}

func (f *fakeStore) handleStream(w http.ResponseWriter, r *http.Request) {
	from, _ := strconv.ParseUint(r.URL.Query().Get("from"), 10, 64)
	f.mu.Lock()
	_, ok := f.readLocked(from, 1)
	f.mu.Unlock()
	if !ok {
		fError(w, http.StatusGone, "area.journal_truncated")
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	fl := w.(http.Flusher)
	fl.Flush()
	f.mu.Lock()
	f.streams++
	f.mu.Unlock()
	enc := json.NewEncoder(w)
	next := from
	for {
		f.mu.Lock()
		if next == 0 {
			next = f.truncated + 1
		}
		var recs []fRecord
		mute := f.muteStreams
		if !f.holdStreams && !mute {
			if recs, ok = f.readLocked(next, 0); !ok {
				f.mu.Unlock()
				_ = enc.Encode(map[string]string{"code": "area.journal_truncated"})
				fl.Flush()
				return
			}
		}
		ch := f.notify
		f.mu.Unlock()
		for i := range recs {
			if enc.Encode(&recs[i]) != nil {
				return
			}
			next = recs[i].Seq + 1
		}
		fl.Flush()
		if len(recs) > 0 {
			continue
		}
		select {
		case <-ch:
		case <-r.Context().Done():
			return
		case <-time.After(50 * time.Millisecond):
			if mute {
				continue
			}
			if enc.Encode(map[string]bool{"heartbeat": true}) != nil {
				return
			}
			fl.Flush()
		}
	}
}

func (f *fakeStore) handleCheckpoint(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	stall := f.stall
	f.mu.Unlock()
	if stall != nil {
		f.mu.Lock()
		f.stalled++
		f.mu.Unlock()
		defer func() {
			f.mu.Lock()
			f.stalled--
			f.mu.Unlock()
		}()
		select {
		case <-stall:
		case <-r.Context().Done():
			return
		case <-f.quit:
			return
		}
	}
	f.mu.Lock()
	seq, b := f.ckptSeq, f.ckpt
	if b != nil {
		f.ckptReads++
	}
	f.mu.Unlock()
	if b == nil {
		fError(w, http.StatusNotFound, "area.checkpoint_not_found")
		return
	}
	f.mu.Lock()
	stallBody := f.stallCheckpointBody
	f.mu.Unlock()
	if stallBody {
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		w.Header().Set("X-OP-Area-Checkpoint-Seq", strconv.FormatUint(seq, 10))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b[:len(b)/2])
		w.(http.Flusher).Flush()
		f.holdRequest(r)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-OP-Area-Checkpoint-Seq", strconv.FormatUint(seq, 10))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b)
}

// compact stores a checkpoint at seq and truncates the journal through it.
func (f *fakeStore) compact(seq uint64, sealed []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ckptSeq, f.ckpt = seq, sealed
	f.ckpts[seq] = sealed
	f.truncated = seq
	kept := f.records[:0]
	for _, rec := range f.records {
		if rec.Seq > seq {
			kept = append(kept, rec)
		}
	}
	f.records = kept
	f.wake()
}

func (f *fakeStore) hold(on bool) {
	f.mu.Lock()
	f.holdStreams = on
	f.wake()
	f.mu.Unlock()
}

// mute silences every subscribe stream (no records, no heartbeats) while on.
func (f *fakeStore) mute(on bool) {
	f.mu.Lock()
	f.muteStreams = on
	f.wake()
	f.mu.Unlock()
}

// failJournalReads makes every journal read answer 503 while on.
func (f *fakeStore) failJournalReads(on bool) {
	f.mu.Lock()
	f.failReads, f.failReadStatus = on, 0
	f.mu.Unlock()
}

// failJournalReadsWith makes every journal read answer status.
func (f *fakeStore) failJournalReadsWith(status int) {
	f.mu.Lock()
	f.failReads, f.failReadStatus = status != 0, status
	f.mu.Unlock()
}

// withholdGrant answers the next n requests 401 area.unauthorized (n < 0:
// every request until called again).
func (f *fakeStore) withholdGrant(n int) {
	f.mu.Lock()
	f.ungranted = n
	f.mu.Unlock()
}

// deniedCount is the number of requests answered 401 by withholdGrant.
func (f *fakeStore) deniedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.denied
}

func (f *fakeStore) streamCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.streams
}

func (f *fakeStore) chunkHeadCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.chunkHeads
}

// rollback restores the area to its state at seq n, as if its directory
// were restored from a backup taken then: the later records and their heads
// are gone and the next append gets seq n+1. It assumes no truncation and
// no checkpoint above n.
func (f *fakeStore) rollback(n uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var kept []fRecord
	heads := map[string]fHead{}
	for _, rec := range f.history {
		if rec.Seq > n {
			break
		}
		kept = append(kept, rec)
		for _, e := range rec.Entries {
			heads[e.FileID] = fHead{version: e.NewVersionID, deleted: e.Kind == "delete"}
		}
	}
	f.history, f.records, f.heads, f.head = kept, slices.Clone(kept), heads, n
	f.wake()
}

func (f *fakeStore) counters() (requests, missing, appends, stored int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests, f.missingCalls, f.appendCalls, f.storedChunks
}

func (f *fakeStore) headSeq() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.head
}

func (f *fakeStore) dropChunks() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.chunks = map[string][]byte{}
}

func (f *fakeStore) chunkReadCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.chunkReads
}

func (f *fakeStore) journalReadCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.journalReads
}

func (f *fakeStore) checkpointReads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ckptReads
}

// appendRaw appends a record as given, bypassing CAS (a hostile or broken
// server).
func (f *fakeStore) appendRaw(entries ...fEntry) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.head++
	f.records = append(f.records, fRecord{Seq: f.head, Time: f.clock().UTC(), Entries: entries})
	f.history = append(f.history, f.records[len(f.records)-1])
	for _, e := range entries {
		f.heads[e.FileID] = fHead{version: e.NewVersionID, deleted: e.Kind == "delete"}
	}
	f.wake()
}

// holdRequest blocks a handler until the client goes away or the test ends.
func (f *fakeStore) holdRequest(r *http.Request) {
	select {
	case <-r.Context().Done():
	case <-f.quit:
	}
}

func (f *fakeStore) checkpointWaiters() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stalled
}

// setClock sets the storage server's clock (record times, chunk mtimes and
// the GC cutoff).
func (f *fakeStore) setClock(now func() time.Time) {
	f.mu.Lock()
	f.clock = now
	f.mu.Unlock()
}

// putCheckpoint stores a checkpoint at seq without truncating (a checkpoint
// another writer took).
func (f *fakeStore) putCheckpoint(seq uint64, sealed []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ckpts[seq] = sealed
	if seq >= f.ckptSeq {
		f.ckptSeq, f.ckpt = seq, sealed
	}
}

func (f *fakeStore) handleCheckpointPut(w http.ResponseWriter, r *http.Request) {
	seq, err := strconv.ParseUint(r.PathValue("seq"), 10, 64)
	if err != nil || seq == 0 || r.ContentLength < 0 {
		fError(w, http.StatusBadRequest, "area.invalid_request")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 256<<20))
	if err != nil {
		fError(w, http.StatusRequestEntityTooLarge, "area.too_large")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if seq > f.head || seq < f.truncated {
		fError(w, http.StatusBadRequest, "area.invalid_request")
		return
	}
	if q := r.URL.Query(); q.Has("marks_generation") {
		gen, gerr := strconv.ParseUint(q.Get("marks_generation"), 10, 64)
		head, herr := strconv.ParseUint(q.Get("planned_head"), 10, 64)
		if gerr != nil || herr != nil {
			fError(w, http.StatusBadRequest, "area.invalid_request")
			return
		}
		if f.marksChangedLocked(gen, head) {
			fError(w, http.StatusConflict, "area.marks_changed")
			return
		}
	}
	f.ckptPuts++
	f.ckpts[seq] = body
	if seq >= f.ckptSeq {
		f.ckptSeq, f.ckpt = seq, body
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleCompact copies the server's rules: truncation needs a checkpoint at
// its seq (0 truncates nothing), dropping a head version is refused, a
// dropped entry leaves its record in place (possibly empty), and drops at
// or below the truncation are ignored.
func (f *fakeStore) handleCompact(w http.ResponseWriter, r *http.Request) {
	var req fCompactRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20)).Decode(&req); err != nil {
		fError(w, http.StatusBadRequest, "area.invalid_request")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.compactReqs = append(f.compactReqs, req)
	if f.failCompact {
		fError(w, http.StatusServiceUnavailable, "area.unavailable")
		return
	}
	if (req.MarksGeneration == nil) != (req.PlannedHead == nil) {
		fError(w, http.StatusBadRequest, "area.invalid_request")
		return
	}
	if req.MarksGeneration != nil && f.marksChangedLocked(*req.MarksGeneration, *req.PlannedHead) {
		fError(w, http.StatusConflict, "area.marks_changed")
		return
	}
	n := req.TruncateThroughSeq
	if n > f.head {
		fError(w, http.StatusBadRequest, "area.invalid_request")
		return
	}
	if _, ok := f.ckpts[n]; n > 0 && !ok {
		fError(w, http.StatusConflict, "area.no_checkpoint")
		return
	}
	drop := map[uint64]map[fEntryRef]bool{}
	for _, d := range req.Drop {
		if d.Seq == 0 || d.Seq > f.head || !isHex(d.FileID, 64) || !isHex(d.VersionID, 32) {
			fError(w, http.StatusBadRequest, "area.invalid_request")
			return
		}
		if h, ok := f.heads[d.FileID]; ok && h.version == d.VersionID {
			fError(w, http.StatusConflict, "area.drop_head")
			return
		}
		if drop[d.Seq] == nil {
			drop[d.Seq] = map[fEntryRef]bool{}
		}
		drop[d.Seq][fEntryRef{FileID: d.FileID, VersionID: d.VersionID}] = true
	}
	f.truncated = max(f.truncated, n)
	kept := []fRecord{}
	for _, rec := range f.records {
		if rec.Seq <= f.truncated {
			continue
		}
		if set := drop[rec.Seq]; set != nil {
			entries := []fEntry{}
			for _, e := range rec.Entries {
				if !set[fEntryRef{FileID: e.FileID, VersionID: e.NewVersionID}] {
					entries = append(entries, e)
				}
			}
			rec.Entries = entries
		}
		kept = append(kept, rec)
	}
	f.records = kept
	if n > 0 {
		for seq := range f.ckpts {
			if seq < n {
				delete(f.ckpts, seq)
			}
		}
	}
	f.wake()
	if hook := f.afterCompact; hook != nil {
		f.mu.Unlock()
		hook()
		f.mu.Lock()
	}
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeStore) handleChunkList(w http.ResponseWriter, r *http.Request) {
	after := r.URL.Query().Get("after")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	f.mu.Lock()
	hook := f.onChunkList
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	f.mu.Lock()
	ids := make([]string, 0, len(f.chunks))
	for id := range f.chunks {
		if id > after {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	next := ""
	if len(ids) > limit {
		ids = ids[:limit]
		next = ids[limit-1]
	}
	type info struct {
		ID    string    `json:"id"`
		Size  int64     `json:"size"`
		MTime time.Time `json:"mtime"`
	}
	out := make([]info, 0, len(ids))
	for _, id := range ids {
		out = append(out, info{ID: id, Size: int64(len(f.chunks[id])), MTime: f.mtimes[id].UTC()})
	}
	f.mu.Unlock()
	fWriteJSON(w, http.StatusOK, map[string]any{"chunks": out, "next": next})
}

// handleChunkDelete measures the grace on the fake's own clock at request
// time, like the server.
func (f *fakeStore) handleChunkDelete(w http.ResponseWriter, r *http.Request) {
	var req fDeleteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.GraceSeconds < 0 {
		fError(w, http.StatusBadRequest, "area.invalid_request")
		return
	}
	if len(req.IDs) > 1024 {
		fError(w, http.StatusRequestEntityTooLarge, "area.too_large")
		return
	}
	f.mu.Lock()
	f.chunkDeletes = append(f.chunkDeletes, req)
	olderThan := f.clock().Add(-time.Duration(req.GraceSeconds) * time.Second)
	deleted, kept := 0, 0
	for _, id := range req.IDs {
		if _, ok := f.chunks[id]; !ok {
			continue
		}
		if !f.mtimes[id].Before(olderThan) {
			kept++
			continue
		}
		delete(f.chunks, id)
		delete(f.mtimes, id)
		deleted++
	}
	f.mu.Unlock()
	fWriteJSON(w, http.StatusOK, map[string]any{"deleted": deleted, "kept_recent": kept})
}

func (f *fakeStore) handlePurge(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	f.purged = true
	f.chunks, f.mtimes, f.records, f.ckpts = map[string][]byte{}, map[string]time.Time{}, nil, map[uint64][]byte{}
	f.ckptSeq, f.ckpt = 0, nil
	f.wake()
	f.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// state returns copies of the journal, the latest checkpoint and the chunk
// ids.
func (f *fakeStore) state() (recs []fRecord, ckptSeq uint64, ckpt []byte, chunks map[string]bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	recs = slices.Clone(f.records)
	chunks = make(map[string]bool, len(f.chunks))
	for id := range f.chunks {
		chunks[id] = true
	}
	return recs, f.ckptSeq, f.ckpt, chunks
}

// fullHistory returns every record ever appended, as appended.
func (f *fakeStore) fullHistory() []fRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.history)
}

func (f *fakeStore) setAfterRead(fn func()) {
	f.mu.Lock()
	f.afterRead = fn
	f.mu.Unlock()
}

// --- snapshot marks and the exclusive lease ---

// putMark stores a mark directly (as a workload agent would have) with the
// next generation, like the storage server's new, re-put or promoted mark;
// a mark at a marked seq replaces it.
func (f *fakeStore) putMark(seq uint64, kind string, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.marksGen++
	f.marks = slices.DeleteFunc(f.marks, func(m fMark) bool { return m.Seq == seq })
	f.marks = append(f.marks, fMark{Seq: seq, Time: at.UTC(), Kind: kind, State: "paused", Gen: f.marksGen})
	slices.SortFunc(f.marks, func(a, b fMark) int { return cmp.Compare(a.Seq, b.Seq) })
}

// marksChangedLocked is the storage server's refusal rule: a mark below
// head newer than gen.
func (f *fakeStore) marksChangedLocked(gen, head uint64) bool {
	for _, m := range f.marks {
		if m.Seq < head && m.Gen > gen {
			return true
		}
	}
	return false
}

func (f *fakeStore) markList() []fMark {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.marks)
}

func (f *fakeStore) handleMarks(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	marks, gen, none, hook := slices.Clone(f.marks), f.marksGen, f.noMarks, f.afterMarksListed
	f.marksLists++
	f.mu.Unlock()
	if none {
		fError(w, http.StatusNotFound, "area.not_found")
		return
	}
	if marks == nil {
		marks = []fMark{}
	}
	if hook != nil {
		hook()
	}
	fWriteJSON(w, http.StatusOK, map[string]any{"snapshots": marks, "generation": gen})
}

// handleMarkPut stores a mark as the holder of a lease puts it; the fake
// keeps the epoch of the last put in lastMarkEpoch.
func (f *fakeStore) handleMarkPut(w http.ResponseWriter, r *http.Request) {
	var m struct {
		Seq   uint64 `json:"seq"`
		Kind  string `json:"kind"`
		State string `json:"state"`
		Epoch uint64 `json:"epoch"`
	}
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil || m.Seq == 0 {
		fError(w, http.StatusBadRequest, "area.invalid_request")
		return
	}
	f.mu.Lock()
	f.marksGen++
	f.marks = slices.DeleteFunc(f.marks, func(x fMark) bool { return x.Seq == m.Seq })
	f.marks = append(f.marks, fMark{Seq: m.Seq, Time: time.Now().UTC(), Kind: m.Kind, State: m.State, Gen: f.marksGen})
	slices.SortFunc(f.marks, func(a, b fMark) int { return cmp.Compare(a.Seq, b.Seq) })
	f.lastMarkEpoch = m.Epoch
	f.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeStore) handleMarkDelete(w http.ResponseWriter, r *http.Request) {
	seq, err := strconv.ParseUint(r.PathValue("seq"), 10, 64)
	if err != nil || seq == 0 {
		fError(w, http.StatusBadRequest, "area.invalid_request")
		return
	}
	q := r.URL.Query()
	if q.Has("kind") != q.Has("time") {
		fError(w, http.StatusBadRequest, "area.invalid_request")
		return
	}
	var at time.Time
	if q.Has("time") {
		if at, err = time.Parse(time.RFC3339Nano, q.Get("time")); err != nil {
			fError(w, http.StatusBadRequest, "area.invalid_request")
			return
		}
	}
	f.mu.Lock()
	f.markDeletes = append(f.markDeletes, seq)
	// A delete keeps the generation, like the storage server's.
	f.marks = slices.DeleteFunc(f.marks, func(m fMark) bool {
		return m.Seq == seq && (!q.Has("kind") || m.Kind == q.Get("kind") && m.Time.Equal(at))
	})
	f.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// setLease makes holder hold the lease with epoch until expires.
func (f *fakeStore) setLease(holder string, epoch uint64, expires time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.exclusive = true
	f.leaseHolder, f.leaseEpoch, f.leaseExpires, f.leaseTTL = holder, epoch, expires, 30*time.Second
}

func (f *fakeStore) leaseLiveLocked() bool {
	return f.leaseHolder != "" && f.clock().Before(f.leaseExpires)
}

func (f *fakeStore) fenceLocked(epoch uint64) bool {
	return epoch != 0 && epoch == f.leaseEpoch && f.leaseLiveLocked()
}

func (f *fakeStore) handleLeaseAcquire(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Holder     string `json:"holder"`
		TTLSeconds int64  `json:"ttl_seconds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Holder == "" || req.TTLSeconds < 1 || req.TTLSeconds > 3600 {
		fError(w, http.StatusBadRequest, "area.invalid_request")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.leaseLiveLocked() && f.leaseHolder != req.Holder {
		fWriteJSON(w, http.StatusConflict, map[string]any{"code": "area.leased", "holder": f.leaseHolder, "expires_in_seconds": 30})
		return
	}
	f.leaseEpoch++
	f.leaseHolder, f.leaseTTL = req.Holder, time.Duration(req.TTLSeconds)*time.Second
	f.leaseExpires = f.clock().Add(f.leaseTTL).UTC()
	fWriteJSON(w, http.StatusOK, map[string]any{"epoch": f.leaseEpoch, "expires_at": f.leaseExpires})
}

func (f *fakeStore) decodeEpoch(w http.ResponseWriter, r *http.Request) (uint64, bool) {
	var req struct {
		Epoch uint64 `json:"epoch"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fError(w, http.StatusBadRequest, "area.invalid_request")
		return 0, false
	}
	return req.Epoch, true
}

func (f *fakeStore) handleLeaseRenew(w http.ResponseWriter, r *http.Request) {
	epoch, ok := f.decodeEpoch(w, r)
	if !ok {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.fenceLocked(epoch) {
		fError(w, http.StatusConflict, "area.fenced")
		return
	}
	f.leaseExpires = f.clock().Add(f.leaseTTL).UTC()
	fWriteJSON(w, http.StatusOK, map[string]any{"expires_at": f.leaseExpires})
}

func (f *fakeStore) handleLeaseRelease(w http.ResponseWriter, r *http.Request) {
	epoch, ok := f.decodeEpoch(w, r)
	if !ok {
		return
	}
	f.mu.Lock()
	if epoch == f.leaseEpoch {
		f.leaseHolder, f.leaseExpires = "", time.Time{}
	}
	f.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeStore) handleLeaseBreak(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Epoch uint64 `json:"epoch"`
	}
	if r.ContentLength != 0 {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	f.mu.Lock()
	if req.Epoch != 0 && req.Epoch != f.leaseEpoch {
		epoch := f.leaseEpoch
		f.mu.Unlock()
		fWriteJSON(w, http.StatusOK, map[string]any{"epoch": epoch, "broken": false})
		return
	}
	f.leaseEpoch++
	f.leaseHolder, f.leaseExpires = "", time.Time{}
	epoch := f.leaseEpoch
	f.mu.Unlock()
	fWriteJSON(w, http.StatusOK, map[string]any{"epoch": epoch, "broken": true})
}

func (f *fakeStore) handleLease(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]any{"holder": "", "epoch": f.leaseEpoch}
	if f.leaseLiveLocked() {
		out["holder"], out["expires_at"] = f.leaseHolder, f.leaseExpires
	}
	fWriteJSON(w, http.StatusOK, out)
}

func (f *fakeStore) compactRequests() []fCompactRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.compactReqs)
}

func (f *fakeStore) markDeletesList() []uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.markDeletes)
}
