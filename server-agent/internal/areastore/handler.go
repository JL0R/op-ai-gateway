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

	mu     sync.Mutex // also orders grant publication against store opening
	stores map[string]*Store
	purged map[string]bool // areas purged since they were last granted
	closed bool

	reportMu  sync.Mutex
	reportErr map[string]string // last logged store error code per area

	// beforeRead is a test hook called before each stream read.
	beforeRead func()
}

// Response header names and values.
const (
	headerContentType   = "Content-Type"
	headerContentLength = "Content-Length"
	headerCacheControl  = "Cache-Control"
	noStore             = "no-store"
	contentTypeBinary   = "application/octet-stream"
)

// errPurged and errNotGranted are internal; they never carry a path.
var (
	errPurged     = errors.New("areastore: area purged")
	errNotGranted = errors.New("areastore: area not granted")
)

// New returns a Service holding the area stores under dir (the
// storage_areas_dir). now is the clock for journal times and the GC race
// guard; nil means time.Now. No area is served before the first Apply.
func New(dir string, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	s := &Service{dir: dir, now: now, heartbeat: DefaultHeartbeat, stores: map[string]*Store{}, purged: map[string]bool{}, reportErr: map[string]string{}}
	empty := map[string]*areaGrant{}
	s.grants.Store(&empty)
	return s
}

// SetHeartbeat sets the subscribe stream's heartbeat interval (default 15 s).
// Call it before serving.
func (s *Service) SetHeartbeat(d time.Duration) {
	if d > 0 {
		s.heartbeat = d
	}
}

// Apply swaps in the document's areas. Areas missing from it are refused from
// now on and their open stores are released, but nothing is deleted.
func (s *Service) Apply(doc transfer.Document) {
	var areas []transfer.AreaGrant
	if doc.Storage != nil {
		areas = doc.Storage.Areas
	}
	next := buildGrants(areas)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.grants.Store(&next)
	for id, st := range s.stores {
		if next[id] == nil {
			_ = st.Close()
			delete(s.stores, id)
		}
	}
	// A purge lasts until the area leaves the grant.
	for id := range s.purged {
		if next[id] == nil {
			delete(s.purged, id)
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
		if errors.Is(err, errPurged) { // never reopened, so never re-created
			areas = append(areas, transfer.AreaReport{AreaID: id, OldestSeq: 1})
			continue
		}
		if err != nil {
			code := codeFor(err)
			s.logReportError(id, code, err)
			areas = append(areas, transfer.AreaReport{AreaID: id, Error: code})
			continue
		}
		s.logReportError(id, "", nil)
		u := st.Usage()
		areas = append(areas, transfer.AreaReport{
			AreaID: id, StoredBytes: u.StoredBytes, ChunkCount: u.ChunkCount,
			HeadSeq: u.HeadSeq, OldestSeq: u.OldestSeq, CheckpointSeq: u.CheckpointSeq,
			EntriesSinceCheckpoint: u.EntriesSinceCheckpoint,
		})
	}
	return transfer.Report{Areas: areas}
}

// logReportError logs a broken area once per state change, not on every
// report cycle.
func (s *Service) logReportError(id, code string, err error) {
	s.reportMu.Lock()
	defer s.reportMu.Unlock()
	if s.reportErr[id] == code {
		return
	}
	if code == "" {
		delete(s.reportErr, id)
		return
	}
	s.reportErr[id] = code
	slog.Warn("area store unavailable", "area", id, "code", code, "error", fsx.PathFree(err, ErrCorrupt, ErrJournalFailed, ErrClosed))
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
	if s.purged[id] {
		return nil, errPurged
	}
	if (*s.grants.Load())[id] == nil { // re-checked under mu: Apply may have raced
		return nil, errNotGranted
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

// purge removes the area's data and refuses it until it leaves the grant.
// The flag is set only while the area is still granted (checked under mu,
// which orders it against Apply): a purge that raced an Apply removing the
// area must not leave a flag that no later Apply clears before a re-grant.
func (s *Service) purge(id string, st *Store) error {
	s.mu.Lock()
	if (*s.grants.Load())[id] != nil {
		s.purged[id] = true
	}
	if s.stores[id] == st {
		delete(s.stores, id)
	}
	s.mu.Unlock()
	return st.Purge()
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
	mux.HandleFunc("POST "+a+"/lease/acquire", s.route(accessRW, s.handleLeaseAcquire))
	mux.HandleFunc("POST "+a+"/lease/renew", s.route(accessRW, s.handleLeaseRenew))
	mux.HandleFunc("POST "+a+"/lease/release", s.route(accessRW, s.handleLeaseRelease))
	mux.HandleFunc("POST "+a+"/lease/break", s.route(accessAdmin, s.handleLeaseBreak))
	mux.HandleFunc("GET "+a+"/lease", s.route(accessRO, s.handleLease))
	mux.HandleFunc("POST "+a+"/snapshots", s.route(accessRW, s.handleSnapshotPut))
	mux.HandleFunc("GET "+a+"/snapshots", s.route(accessRO, s.handleSnapshots))
	mux.HandleFunc("DELETE "+a+"/snapshots/{seq}", s.route(accessAdmin, s.handleSnapshotDelete))
	mux.HandleFunc("DELETE "+a, s.route(accessAdmin, s.handlePurge))
	const catchAll = "/v1/areas/"
	mux.HandleFunc(catchAll, func(w http.ResponseWriter, r *http.Request) {
		// Nothing matched this path and method: 405 when another method
		// would match, else 404, both as area JSON.
		var allow []string
		for _, m := range []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodDelete} {
			probe := r.Clone(r.Context())
			probe.Method = m
			if _, pat := mux.Handler(probe); pat != catchAll {
				allow = append(allow, m)
			}
		}
		if len(allow) == 0 {
			writeError(w, codeNotFound)
			return
		}
		w.Header().Set("Allow", strings.Join(allow, ", "))
		writeError(w, codeMethodNotAllowed)
	})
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
	w.Header().Set(headerContentType, "application/json")
	w.Header().Set(headerCacheControl, noStore)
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
	case errors.Is(err, os.ErrDeadlineExceeded):
		return codeTimeout
	case errors.Is(err, errPurged):
		return codePurged
	case errors.Is(err, errNotGranted):
		return codeUnauthorized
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
	case errors.Is(err, ErrFenced):
		return codeFenced
	case errors.Is(err, ErrSnapshotLimit):
		return codeSnapshotLimit
	case errors.Is(err, ErrMarksChanged):
		return codeMarksChanged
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

// failChunk answers a chunk lookup error: 404 for a missing chunk, else as
// fail does.
func (s *Service) failChunk(w http.ResponseWriter, areaID string, err error) {
	if errors.Is(err, ErrNotFound) {
		writeError(w, codeChunkNotFound)
		return
	}
	s.fail(w, areaID, err)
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
	return s.decodeBody(w, r, limit, v, false)
}

// decodeOptional is decode for a body that may be absent: an empty one (of
// any announced length, chunked included) leaves v as it is.
func (s *Service) decodeOptional(w http.ResponseWriter, r *http.Request, limit int64, v any) bool {
	return s.decodeBody(w, r, limit, v, true)
}

func (s *Service) decodeBody(w http.ResponseWriter, r *http.Request, limit int64, v any, optional bool) bool {
	if err := json.NewDecoder(body(w, r, limit)).Decode(v); err != nil {
		if optional && errors.Is(err, io.EOF) {
			return true
		}
		var tooBig *http.MaxBytesError
		switch {
		case errors.As(err, &tooBig):
			writeError(w, codeTooLarge)
		case errors.Is(err, os.ErrDeadlineExceeded):
			writeError(w, codeTimeout)
		default:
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
		s.failChunk(w, c.areaID, err)
		return
	}
	defer f.Close()
	w.Header().Set(headerContentType, contentTypeBinary)
	w.Header().Set(headerContentLength, strconv.FormatInt(size, 10))
	w.Header().Set(headerCacheControl, noStore)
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
	sizes, total, ok := s.sizeChunks(w, c, ids)
	if !ok {
		return
	}
	w.Header().Set(headerContentType, contentTypeBinary)
	w.Header().Set(headerContentLength, strconv.FormatInt(total, 10))
	w.Header().Set(headerCacheControl, noStore)
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	for i, id := range ids {
		if !writeFrame(w, rc, c.st, id, sizes[i]) {
			return
		}
	}
}

// sizeChunks sizes every chunk of ids and the batch answer they make,
// opening and closing one at a time (so no more than one descriptor is held),
// so 404 and 413 can still be answered before the header. On failure it has
// answered and reports false.
func (s *Service) sizeChunks(w http.ResponseWriter, c *call, ids []string) (sizes []int64, total int64, ok bool) {
	sizes = make([]int64, len(ids))
	for i, id := range ids {
		f, size, err := c.st.GetChunk(id)
		if err != nil {
			s.failChunk(w, c.areaID, err)
			return nil, 0, false
		}
		_ = f.Close()
		sizes[i] = size
		total += frameHeader + idLen + size
		if total > MaxBatchBytes {
			writeError(w, codeTooLarge)
			return nil, 0, false
		}
	}
	return sizes, total, true
}

// writeFrame writes the batch frame of chunk id, sized want, and reports
// false when the client stopped reading. The file is opened only when its
// frame is written. A chunk that vanished or changed meanwhile ends the
// answer short, which the client sees as a truncated body.
func writeFrame(w http.ResponseWriter, rc *http.ResponseController, st *Store, id string, want int64) bool {
	f, size, err := st.GetChunk(id)
	if err != nil || size != want {
		if f != nil {
			_ = f.Close()
		}
		panic(http.ErrAbortHandler)
	}
	var head [frameHeader + idLen]byte
	binary.BigEndian.PutUint32(head[:frameHeader], uint32(idLen+size))
	copy(head[frameHeader:], id)
	_ = rc.SetWriteDeadline(time.Now().Add(bodyIdleTimeout))
	_, werr := w.Write(head[:])
	if werr == nil {
		copyWithDeadline(w, f)
	}
	_ = f.Close()
	return werr == nil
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
		if !s.putFrame(w, in, c, n-idLen) {
			return
		}
		stored++
	}
	writeJSON(w, http.StatusOK, map[string]any{"stored": stored})
}

// putFrame reads the rest of one batch frame after its length header, the
// chunk id and size bytes of sealed chunk, and stores the chunk. On failure
// it has answered and reports false.
func (s *Service) putFrame(w http.ResponseWriter, in io.Reader, c *call, size int64) bool {
	var id [idLen]byte
	if _, err := io.ReadFull(in, id[:]); err != nil {
		s.fail(w, c.areaID, err)
		return false
	}
	frame := &io.LimitedReader{R: in, N: size}
	if err := c.st.PutChunk(string(id[:]), frame, size, c.grant.quota); err != nil {
		s.fail(w, c.areaID, err)
		return false
	}
	// A chunk that already exists is not read; skip to the next frame.
	if _, err := io.Copy(io.Discard, frame); err != nil {
		s.fail(w, c.areaID, err)
		return false
	}
	if frame.N != 0 { // the body ended inside the frame
		writeError(w, codeInvalidRequest)
		return false
	}
	return true
}

func (s *Service) handleChunkList(w http.ResponseWriter, r *http.Request, c *call) {
	limit, ok := uintParam(r, "limit")
	if !ok {
		writeError(w, codeInvalidRequest)
		return
	}
	limit = min(limit, MaxListChunks)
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

// appendRequest is an append's body. Epoch is the writer's fencing epoch;
// only an exclusive area checks it (0 or absent elsewhere, as before).
type appendRequest struct {
	Entries []Entry `json:"entries"`
	Epoch   uint64  `json:"epoch"`
}

func (s *Service) handleAppend(w http.ResponseWriter, r *http.Request, c *call) {
	var req appendRequest
	if !s.decode(w, r, MaxAppendBytes, &req) {
		return
	}
	if len(req.Entries) > MaxAppendEntries {
		writeError(w, codeTooLarge)
		return
	}
	for i := range req.Entries {
		if len(req.Entries[i].Payload) > MaxPayloadSize {
			writeError(w, codeTooLarge)
			return
		}
	}
	var (
		rec       Record
		conflicts []Conflict
		err       error
	)
	if c.grant.exclusive {
		rec, conflicts, err = c.st.AppendFenced(req.Entries, req.Epoch)
	} else {
		rec, conflicts, err = c.st.Append(req.Entries)
	}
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
	w.Header().Set(headerContentType, "application/x-ndjson")
	w.Header().Set(headerCacheControl, noStore)
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	sw := &streamWriter{rc: rc, enc: json.NewEncoder(w)}
	if rc.Flush() != nil { // let the client see the headers now
		return
	}
	for s.stillGranted(c) {
		if s.beforeRead != nil {
			s.beforeRead()
		}
		var sent, ok bool
		next, sent, ok = streamRecords(sw, c.st, next)
		if !ok {
			return
		}
		if !sent && !s.awaitRecord(r.Context(), sw, c.st, next) {
			return
		}
	}
}

// streamWriter sends NDJSON values on a subscribe stream.
type streamWriter struct {
	rc  *http.ResponseController
	enc *json.Encoder
}

// send writes and flushes v; false means the client is gone.
func (sw *streamWriter) send(v any) bool {
	_ = sw.rc.SetWriteDeadline(time.Now().Add(bodyIdleTimeout))
	if sw.enc.Encode(v) != nil {
		return false
	}
	return sw.rc.Flush() == nil
}

// streamRecords sends the records from next on. It returns the seq after the
// last record sent, whether any was sent, and false when the stream ends.
func streamRecords(sw *streamWriter, st *Store, next uint64) (_ uint64, sent, ok bool) {
	recs, _, err := st.Read(next, 0)
	if errors.Is(err, ErrTruncated) {
		// Compaction passed the reader: say so, so a client can tell
		// this from a shutdown and resync.
		sw.send(apiError{Code: codeJournalTruncated})
		return next, false, false
	}
	if err != nil {
		return next, false, false
	}
	for i := range recs {
		if !sw.send(&recs[i]) {
			return next, false, false
		}
		next = recs[i].Seq + 1
	}
	return next, len(recs) > 0, true
}

// awaitRecord waits up to one heartbeat for a record from next on and sends
// a heartbeat when none came. It reports false when the stream ends: the
// request ended, the store closed, or the client is gone.
func (s *Service) awaitRecord(ctx context.Context, sw *streamWriter, st *Store, next uint64) bool {
	wctx, cancel := context.WithTimeout(ctx, s.heartbeat)
	err := st.Wait(wctx, next-1)
	cancel()
	switch {
	case err == nil:
		return true
	case ctx.Err() != nil:
		return false
	case errors.Is(err, context.DeadlineExceeded):
		return sw.send(map[string]bool{"heartbeat": true})
	default:
		return false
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
	// On an exclusive area a rw key needs the current lease's epoch
	// (?epoch=), like an append: a fenced former holder must not replace
	// the state readers load. The admin key (the gateway's compaction) is
	// not fenced.
	var cond checkpointCond
	if c.grant.exclusive && c.key.access < accessAdmin {
		epoch, ok := uintParam(r, "epoch")
		if !ok {
			writeError(w, codeInvalidRequest)
			return
		}
		cond.epoch = &epoch
	}
	// The gateway's compaction of an exclusive area sends the marks
	// generation and head it planned at (?marks_generation=&planned_head=):
	// a mark below that head put or promoted since may need a state below
	// the new checkpoint.
	q := r.URL.Query()
	if q.Has("marks_generation") || q.Has("planned_head") {
		gen, gerr := strconv.ParseUint(q.Get("marks_generation"), 10, 64)
		head, herr := strconv.ParseUint(q.Get("planned_head"), 10, 64)
		if gerr != nil || herr != nil {
			writeError(w, codeInvalidRequest)
			return
		}
		cond.marks = &MarksPlan{Generation: gen, PlannedHead: head}
	}
	if err := c.st.putCheckpoint(seq, body(w, r, size), size, quota, cond); err != nil {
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
	w.Header().Set(headerContentType, contentTypeBinary)
	w.Header().Set(headerContentLength, strconv.FormatInt(size, 10))
	w.Header().Set("X-OP-Area-Checkpoint-Seq", strconv.FormatUint(seq, 10))
	w.Header().Set(headerCacheControl, noStore)
	w.WriteHeader(http.StatusOK)
	copyWithDeadline(w, f)
}

// compactRequest is a compaction. MarksGeneration and PlannedHead, set
// together, are the marks generation and the head the compaction was
// planned at (409 area.marks_changed once a mark below that head was put,
// re-put or promoted since).
type compactRequest struct {
	TruncateThroughSeq uint64     `json:"truncate_through_seq"`
	Drop               []EntryRef `json:"drop"`
	MarksGeneration    *uint64    `json:"marks_generation,omitempty"`
	PlannedHead        *uint64    `json:"planned_head,omitempty"`
}

func (s *Service) handleCompact(w http.ResponseWriter, r *http.Request, c *call) {
	var req compactRequest
	if !s.decode(w, r, maxCompactBody, &req) {
		return
	}
	if (req.MarksGeneration == nil) != (req.PlannedHead == nil) {
		writeError(w, codeInvalidRequest)
		return
	}
	var err error
	if req.MarksGeneration != nil {
		err = c.st.CompactAtMarks(req.TruncateThroughSeq, req.Drop, MarksPlan{Generation: *req.MarksGeneration, PlannedHead: *req.PlannedHead})
	} else {
		err = c.st.Compact(req.TruncateThroughSeq, req.Drop)
	}
	if err != nil {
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
	if err := s.purge(c.areaID, c.st); err != nil {
		s.fail(w, c.areaID, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
