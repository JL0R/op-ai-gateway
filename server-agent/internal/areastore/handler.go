// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areastore

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"op-ai-server-agent/internal/fsx"
	"op-ai-server-agent/internal/transfer"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Service serves the file areas of the transfer document on the storage
// listener (/v1/areas/{area}/...). It implements transfer.Consumer. Each key
// of an area is checked against the document's SHA-256 digests; an area that
// leaves the document is refused (401) but its data stays on disk.
type Service struct {
	dir       string
	now       func() time.Time
	heartbeat time.Duration // subscribe heartbeat; tests shorten it

	grants atomic.Pointer[map[string]*areaGrant]

	mu     sync.Mutex
	stores map[string]*Store
	closed bool
}

// New returns a Service holding the area stores under dir (the
// storage_areas_dir). now is the clock for journal times and the GC race
// guard; nil means time.Now. No area is served before the first Apply.
func New(dir string, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	s := &Service{dir: dir, now: now, heartbeat: DefaultHeartbeat, stores: map[string]*Store{}}
	empty := map[string]*areaGrant{}
	s.grants.Store(&empty)
	return s
}

// Apply swaps in the document's areas. Areas missing from it are refused from
// now on and their open stores are released, but nothing is deleted.
func (s *Service) Apply(doc transfer.Document) {
	var areas []transfer.AreaGrant
	if doc.Storage != nil {
		areas = doc.Storage.Areas
	}
	next := buildGrants(areas)
	s.grants.Store(&next)
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, st := range s.stores {
		if next[id] == nil {
			_ = st.Close()
			delete(s.stores, id)
		}
	}
}

// Report returns the usage of every granted area. An area whose store cannot
// be opened carries a stable error code instead.
func (s *Service) Report() transfer.Report {
	grants := *s.grants.Load()
	ids := make([]string, 0, len(grants))
	for id := range grants {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	areas := make([]transfer.AreaReport, 0, len(ids))
	for _, id := range ids {
		st, err := s.store(id)
		if err != nil {
			slog.Warn("area store unavailable", "area", id, "error", fsx.PathFree(err))
			areas = append(areas, transfer.AreaReport{AreaID: id, Error: codeFor(err)})
			continue
		}
		u := st.Usage()
		areas = append(areas, transfer.AreaReport{
			AreaID: id, StoredBytes: u.StoredBytes, ChunkCount: u.ChunkCount,
			HeadSeq: u.HeadSeq, OldestSeq: u.OldestSeq, CheckpointSeq: u.CheckpointSeq,
			EntriesSinceCheckpoint: u.EntriesSinceCheckpoint,
		})
	}
	return transfer.Report{Areas: areas}
}

// Close closes every open store; the data stays.
func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	var first error
	for id, st := range s.stores {
		if err := st.Close(); err != nil && first == nil {
			first = err
		}
		delete(s.stores, id)
	}
	return first
}

// store returns the area's cached store, opening it on first use.
func (s *Service) store(id string) (*Store, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrClosed
	}
	if st := s.stores[id]; st != nil {
		return st, nil
	}
	st, err := Open(s.dir, id, s.now)
	if err != nil {
		return nil, err
	}
	s.stores[id] = st
	return st, nil
}

// drop forgets (and closes) the cached store of an area, after a purge.
func (s *Service) drop(id string, st *Store) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stores[id] == st {
		delete(s.stores, id)
	}
}

// Handler is the /v1/areas/ route tree. Every route authenticates first, then
// checks the area grant and the key's access.
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	const a = "/v1/areas/{area}"
	mux.HandleFunc("POST "+a+"/chunks/missing", s.route(accessRO, s.handleMissing))
	mux.HandleFunc("GET "+a+"/chunks/{id}", s.route(accessRO, s.handleChunkGet))
	mux.HandleFunc("PUT "+a+"/chunks/{id}", s.route(accessRW, s.handleChunkPut))
	mux.HandleFunc("POST "+a+"/chunks/batch-get", s.route(accessRO, s.handleBatchGet))
	mux.HandleFunc("POST "+a+"/chunks/batch-put", s.route(accessRW, s.handleBatchPut))
	mux.HandleFunc("GET "+a+"/chunks", s.route(accessAdmin, s.handleChunkList))
	mux.HandleFunc("POST "+a+"/chunks/delete", s.route(accessAdmin, s.handleChunkDelete))
	mux.HandleFunc("POST "+a+"/journal", s.route(accessRW, s.handleAppend))
	mux.HandleFunc("GET "+a+"/journal", s.route(accessRO, s.handleRead))
	mux.HandleFunc("GET "+a+"/journal/stream", s.route(accessRO, s.handleStream))
	mux.HandleFunc("PUT "+a+"/checkpoints/{seq}", s.route(accessRW, s.handleCheckpointPut))
	mux.HandleFunc("GET "+a+"/checkpoints/latest", s.route(accessRO, s.handleCheckpointGet))
	mux.HandleFunc("POST "+a+"/compact", s.route(accessAdmin, s.handleCompact))
	mux.HandleFunc("GET "+a+"/usage", s.route(accessRO, s.handleUsage))
	mux.HandleFunc("DELETE "+a, s.route(accessAdmin, s.handlePurge))
	return mux
}

// call is one authorized request.
type call struct {
	areaID string
	grant  *areaGrant
	key    keyGrant
	st     *Store
	now    time.Time // the storage server's clock at request start
}

type routeFunc func(w http.ResponseWriter, r *http.Request, c *call)

// route wraps h with the check order: key (401, the same for an unknown area
// and a wrong key), then the access level (403), then the store.
func (s *Service) route(need int, h routeFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		areaID := r.PathValue("area")
		grant := (*s.grants.Load())[areaID]
		key, ok := authorize(grant, r.Header.Get("Authorization"))
		if !ok {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeError(w, codeUnauthorized)
			return
		}
		if key.access < need {
			writeError(w, codeForbidden)
			return
		}
		st, err := s.store(areaID)
		if err != nil {
			s.fail(w, areaID, err)
			return
		}
		h(w, r, &call{areaID: areaID, grant: grant, key: key, st: st, now: s.now()})
	}
}

// authorize returns the bearer key's grant. Every key of the area is compared
// in constant time against the SHA-256 of the presented secret; a nil grant
// (unknown area) never matches. The most privileged matching key wins.
func authorize(g *areaGrant, header string) (keyGrant, bool) {
	scheme, token, found := strings.Cut(header, " ")
	token = strings.TrimSpace(token)
	if !found || !strings.EqualFold(scheme, "Bearer") || token == "" {
		return keyGrant{}, false
	}
	sum := sha256.Sum256([]byte(token))
	var best keyGrant
	if g != nil {
		for _, k := range g.keys {
			if subtle.ConstantTimeCompare(sum[:], k.sum[:]) == 1 && k.access > best.access {
				best = k
			}
		}
	}
	return best, best.access > 0
}

// stillGranted reports whether the call's key is still in the area's current
// grant (a subscribe stream ends when it is not).
func (s *Service) stillGranted(c *call) bool {
	g := (*s.grants.Load())[c.areaID]
	if g == nil {
		return false
	}
	for _, k := range g.keys {
		if k.sum == c.key.sum {
			return true
		}
	}
	return false
}

// --- responses ---

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type apiError struct {
	Code string `json:"code"`
}

func writeError(w http.ResponseWriter, code string) {
	status := statusByCode[code]
	if status == 0 {
		status = http.StatusInternalServerError
	}
	writeJSON(w, status, apiError{Code: code})
}

// codeFor maps a store or body error to an area code.
func codeFor(err error) string {
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &tooBig):
		return codeTooLarge
	case errors.Is(err, ErrInvalid), errors.Is(err, io.ErrUnexpectedEOF):
		return codeInvalidRequest
	case errors.Is(err, ErrQuota):
		return codeQuotaExceeded
	case errors.Is(err, ErrNoSpace):
		return codeNoSpace
	case errors.Is(err, ErrTruncated):
		return codeJournalTruncated
	case errors.Is(err, ErrNoCheckpoint):
		return codeNoCheckpoint
	case errors.Is(err, ErrDropHead):
		return codeDropHead
	case errors.Is(err, ErrConflict):
		return codeConflict
	case errors.Is(err, ErrCorrupt), errors.Is(err, ErrJournalFailed):
		return codeCorrupt
	case errors.Is(err, ErrClosed):
		return codeUnavailable
	}
	return codeInternal
}

// fail answers a store error with its area code and logs it without any path.
func (s *Service) fail(w http.ResponseWriter, areaID string, err error) {
	code := codeFor(err)
	if code == codeInternal || code == codeCorrupt || code == codeUnavailable {
		slog.Warn("area request failed", "area", areaID, "code", code,
			"error", fsx.PathFree(err, ErrCorrupt, ErrJournalFailed, ErrClosed))
	}
	writeError(w, code)
}

// --- request bodies ---

// idleReader re-arms the read deadline before every read, so a body that
// stops flowing is cut after bodyIdleTimeout.
type idleReader struct {
	r  io.Reader
	rc *http.ResponseController
}

func (i *idleReader) Read(p []byte) (int, error) {
	_ = i.rc.SetReadDeadline(time.Now().Add(bodyIdleTimeout))
	return i.r.Read(p)
}

// body bounds and idle-guards the request body.
func body(w http.ResponseWriter, r *http.Request, limit int64) io.Reader {
	return &idleReader{r: http.MaxBytesReader(w, r.Body, limit), rc: http.NewResponseController(w)}
}

// decode reads a JSON body of at most limit bytes into v; on failure it has
// answered (413 for an oversized body, else 400) and reports false.
func (s *Service) decode(w http.ResponseWriter, r *http.Request, limit int64, v any) bool {
	if err := json.NewDecoder(body(w, r, limit)).Decode(v); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, codeTooLarge)
		} else {
			writeError(w, codeInvalidRequest)
		}
		return false
	}
	return true
}

// sizedBody validates the Content-Length of an upload against max and
// returns it, or answers 400 (absent) or 413 (too large).
func sizedBody(w http.ResponseWriter, r *http.Request, maxSize int64) (int64, bool) {
	switch {
	case r.ContentLength < 0:
		writeError(w, codeInvalidRequest)
	case r.ContentLength > maxSize:
		writeError(w, codeTooLarge)
	default:
		return r.ContentLength, true
	}
	return 0, false
}

// uintParam parses an optional unsigned query parameter.
func uintParam(r *http.Request, name string) (uint64, bool) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return 0, true
	}
	n, err := strconv.ParseUint(v, 10, 64)
	return n, err == nil
}

// --- chunks ---

type idsRequest struct {
	IDs []string `json:"ids"`
}

func (s *Service) readIDs(w http.ResponseWriter, r *http.Request) ([]string, bool) {
	var req idsRequest
	if !s.decode(w, r, maxSmallBody, &req) {
		return nil, false
	}
	if len(req.IDs) > MaxIDs {
		writeError(w, codeTooLarge)
		return nil, false
	}
	return req.IDs, true
}

func (s *Service) handleMissing(w http.ResponseWriter, r *http.Request, c *call) {
	ids, ok := s.readIDs(w, r)
	if !ok {
		return
	}
	missing, err := c.st.Missing(ids)
	if err != nil {
		s.fail(w, c.areaID, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"missing": missing})
}

func (s *Service) handleChunkGet(w http.ResponseWriter, r *http.Request, c *call) {
	f, size, err := c.st.GetChunk(r.PathValue("id"))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			writeError(w, codeChunkNotFound)
			return
		}
		s.fail(w, c.areaID, err)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		copyWithDeadline(w, f)
	}
}

// copyWithDeadline streams f to w, re-arming the write deadline per block so
// a slow reader may take long but a stalled one is cut.
func copyWithDeadline(w http.ResponseWriter, f io.Reader) {
	rc := http.NewResponseController(w)
	buf := make([]byte, 64<<10)
	for {
		n, err := f.Read(buf)
		if n > 0 {
			_ = rc.SetWriteDeadline(time.Now().Add(bodyIdleTimeout))
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (s *Service) handleChunkPut(w http.ResponseWriter, r *http.Request, c *call) {
	size, ok := sizedBody(w, r, MaxChunkSize)
	if !ok {
		return
	}
	if err := c.st.PutChunk(r.PathValue("id"), body(w, r, size), size, c.grant.quota); err != nil {
		s.fail(w, c.areaID, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) handleBatchGet(w http.ResponseWriter, r *http.Request, c *call) {
	ids, ok := s.readIDs(w, r)
	if !ok {
		return
	}
	files := make([]*os.File, 0, len(ids))
	sizes := make([]int64, 0, len(ids))
	defer func() {
		for _, f := range files {
			_ = f.Close()
		}
	}()
	var total int64
	for _, id := range ids {
		f, size, err := c.st.GetChunk(id)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				writeError(w, codeChunkNotFound)
				return
			}
			s.fail(w, c.areaID, err)
			return
		}
		files = append(files, f)
		sizes = append(sizes, size)
		total += frameHeader + idLen + size
		if total > MaxBatchBytes {
			writeError(w, codeTooLarge)
			return
		}
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(total, 10))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	for i, f := range files {
		var head [frameHeader + idLen]byte
		binary.BigEndian.PutUint32(head[:frameHeader], uint32(idLen+sizes[i]))
		copy(head[frameHeader:], ids[i])
		_ = rc.SetWriteDeadline(time.Now().Add(bodyIdleTimeout))
		if _, err := w.Write(head[:]); err != nil {
			return
		}
		copyWithDeadline(w, f)
	}
}

func (s *Service) handleBatchPut(w http.ResponseWriter, r *http.Request, c *call) {
	in := body(w, r, MaxBatchBytes)
	stored := 0
	for {
		var head [frameHeader]byte
		if _, err := io.ReadFull(in, head[:]); err != nil {
			if errors.Is(err, io.EOF) {
				break // a clean end between frames
			}
			s.fail(w, c.areaID, err)
			return
		}
		n := int64(binary.BigEndian.Uint32(head[:]))
		if n < idLen || n-idLen > MaxChunkSize {
			writeError(w, codeInvalidRequest)
			return
		}
		var id [idLen]byte
		if _, err := io.ReadFull(in, id[:]); err != nil {
			s.fail(w, c.areaID, err)
			return
		}
		frame := io.LimitReader(in, n-idLen)
		if err := c.st.PutChunk(string(id[:]), frame, n-idLen, c.grant.quota); err != nil {
			s.fail(w, c.areaID, err)
			return
		}
		// A chunk that already exists is not read; skip to the next frame.
		if _, err := io.Copy(io.Discard, frame); err != nil {
			s.fail(w, c.areaID, err)
			return
		}
		stored++
	}
	writeJSON(w, http.StatusOK, map[string]any{"stored": stored})
}

func (s *Service) handleChunkList(w http.ResponseWriter, r *http.Request, c *call) {
	limit, ok := uintParam(r, "limit")
	if !ok || limit > MaxListChunks {
		limit = MaxListChunks
	}
	chunks, next, err := c.st.ListChunks(r.URL.Query().Get("after"), int(limit))
	if err != nil {
		s.fail(w, c.areaID, err)
		return
	}
	if chunks == nil {
		chunks = []ChunkInfo{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"chunks": chunks, "next": next})
}

type deleteRequest struct {
	IDs          []string `json:"ids"`
	GraceSeconds int64    `json:"grace_seconds"`
}

func (s *Service) handleChunkDelete(w http.ResponseWriter, r *http.Request, c *call) {
	var req deleteRequest
	if !s.decode(w, r, maxSmallBody, &req) {
		return
	}
	if len(req.IDs) > MaxIDs {
		writeError(w, codeTooLarge)
		return
	}
	if req.GraceSeconds < 0 || req.GraceSeconds > 1<<31 {
		writeError(w, codeInvalidRequest)
		return
	}
	// The grace window is measured on this server's clock at request start,
	// the clock that stamped the chunks, so skew with the gateway is moot.
	olderThan := c.now.Add(-time.Duration(req.GraceSeconds) * time.Second)
	deleted, kept, err := c.st.DeleteChunks(req.IDs, olderThan)
	if err != nil {
		s.fail(w, c.areaID, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": deleted, "kept_recent": kept})
}

// --- journal ---

type appendRequest struct {
	Entries []Entry `json:"entries"`
}

func (s *Service) handleAppend(w http.ResponseWriter, r *http.Request, c *call) {
	var req appendRequest
	if !s.decode(w, r, MaxAppendBytes, &req) {
		return
	}
	for i := range req.Entries {
		if len(req.Entries[i].Payload) > MaxPayloadSize {
			writeError(w, codeTooLarge)
			return
		}
	}
	rec, conflicts, err := c.st.Append(req.Entries)
	if errors.Is(err, ErrConflict) {
		writeJSON(w, http.StatusConflict, map[string]any{"code": codeConflict, "conflicts": conflicts})
		return
	}
	if err != nil {
		s.fail(w, c.areaID, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"seq": rec.Seq, "time": rec.Time})
}

func (s *Service) handleRead(w http.ResponseWriter, r *http.Request, c *call) {
	from, ok1 := uintParam(r, "from")
	limit, ok2 := uintParam(r, "limit")
	if !ok1 || !ok2 {
		writeError(w, codeInvalidRequest)
		return
	}
	if limit > MaxReadRecords {
		limit = MaxReadRecords
	}
	recs, head, err := c.st.Read(from, int(limit))
	if err != nil {
		s.fail(w, c.areaID, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"records": recs, "head_seq": head, "oldest_seq": c.st.Usage().OldestSeq,
	})
}

// handleStream sends the journal as NDJSON from seq from on, then every new
// record as it is appended, and {"heartbeat":true} while idle. It ends when
// the client goes away, the area or the key leaves the grant, the journal is
// compacted past the reader, or the store closes.
func (s *Service) handleStream(w http.ResponseWriter, r *http.Request, c *call) {
	from, ok := uintParam(r, "from")
	if !ok {
		writeError(w, codeInvalidRequest)
		return
	}
	// A from before the oldest retained record is 410 before any byte.
	if _, _, err := c.st.Read(from, 1); err != nil {
		s.fail(w, c.areaID, err)
		return
	}
	next := from
	if from == 0 {
		next = c.st.Usage().OldestSeq
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	enc := json.NewEncoder(w)
	send := func(v any) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(bodyIdleTimeout))
		if enc.Encode(v) != nil {
			return false
		}
		return rc.Flush() == nil
	}
	if rc.Flush() != nil { // let the client see the headers now
		return
	}
	for s.stillGranted(c) {
		recs, _, err := c.st.Read(next, 0)
		if err != nil {
			return
		}
		for i := range recs {
			if !send(&recs[i]) {
				return
			}
			next = recs[i].Seq + 1
		}
		if len(recs) > 0 {
			continue
		}
		wctx, cancel := context.WithTimeout(r.Context(), s.heartbeat)
		err = c.st.Wait(wctx, next-1)
		cancel()
		switch {
		case err == nil:
		case r.Context().Err() != nil:
			return
		case errors.Is(err, context.DeadlineExceeded):
			if !send(map[string]bool{"heartbeat": true}) {
				return
			}
		default:
			return
		}
	}
}

// --- checkpoints ---

func (s *Service) handleCheckpointPut(w http.ResponseWriter, r *http.Request, c *call) {
	seq, err := strconv.ParseUint(r.PathValue("seq"), 10, 64)
	if err != nil || seq == 0 {
		writeError(w, codeInvalidRequest)
		return
	}
	size, ok := sizedBody(w, r, MaxCheckpointSize)
	if !ok {
		return
	}
	// Compaction must work on an over-quota area, so an admin key is not
	// bound by the quota; a rw key is.
	quota := c.grant.quota
	if c.key.access >= accessAdmin {
		quota = 0
	}
	if err := c.st.PutCheckpoint(seq, body(w, r, size), size, quota); err != nil {
		s.fail(w, c.areaID, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) handleCheckpointGet(w http.ResponseWriter, r *http.Request, c *call) {
	seq, f, size, err := c.st.LatestCheckpoint()
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			writeError(w, codeCheckpointMissing)
			return
		}
		s.fail(w, c.areaID, err)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.Header().Set("X-OP-Area-Checkpoint-Seq", strconv.FormatUint(seq, 10))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	copyWithDeadline(w, f)
}

type compactRequest struct {
	TruncateThroughSeq uint64     `json:"truncate_through_seq"`
	Drop               []EntryRef `json:"drop"`
}

func (s *Service) handleCompact(w http.ResponseWriter, r *http.Request, c *call) {
	var req compactRequest
	if !s.decode(w, r, maxCompactBody, &req) {
		return
	}
	if err := c.st.Compact(req.TruncateThroughSeq, req.Drop); err != nil {
		s.fail(w, c.areaID, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- usage and purge ---

func (s *Service) handleUsage(w http.ResponseWriter, _ *http.Request, c *call) {
	writeJSON(w, http.StatusOK, c.st.Usage())
}

func (s *Service) handlePurge(w http.ResponseWriter, _ *http.Request, c *call) {
	err := c.st.Purge()
	s.drop(c.areaID, c.st)
	if err != nil {
		s.fail(w, c.areaID, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
