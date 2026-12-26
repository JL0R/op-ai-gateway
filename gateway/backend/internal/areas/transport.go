// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areas

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Internal outcomes of the area routes that the client handles itself.
var (
	errTruncated    = errors.New("areas: journal truncated")
	errChunkMissing = errors.New("areas: chunk not found")
	errNoCheckpoint = errors.New("areas: no checkpoint")
	errConflict     = errors.New("areas: version conflict")
	errStreamIdle   = errors.New("areas: subscription idle")
)

// requestIdle cuts a request whose answer does not start or stops flowing
// for this long, so a storage server that accepts a connection and then
// stalls cannot hold a load (and every reader waiting on it) forever. It is
// re-armed on every read of the body (a variable so tests can shorten it).
var requestIdle = 60 * time.Second

// streamIdle ends a subscription that sent nothing, not even a heartbeat
// (every 15 s), for this long (a variable so tests can shorten it).
var streamIdle = 45 * time.Second

// Response body bounds.
const (
	maxSmallResponse  = 1 << 20
	maxJournalPage    = 64 << 20 // a page is about 32 MiB plus one record
	maxBatchResponse  = 32 << 20
	maxStreamLine     = 40 << 20 // one record of an append of at most 16 MiB
	batchFrameHeader  = 4
	chunkIDLen        = 64
	authorizationType = "Bearer "
	ctypeJSON         = "application/json"
	ctypeBinary       = "application/octet-stream"
)

// storageError is a refusal of the storage listener: its status, its
// {"code"} and the gateway error it maps to (nil for a request the client
// should never have sent).
type storageError struct {
	status int
	code   string
	kind   error
}

func (e *storageError) Error() string {
	return fmt.Sprintf("areas: storage answered %d %s", e.status, e.code)
}

func (e *storageError) Unwrap() error { return e.kind }

// kindFor maps a listener status and code to the error the client returns.
func kindFor(status int, code string) error {
	switch {
	case status == http.StatusForbidden:
		return ErrReadOnly
	case status == http.StatusInsufficientStorage:
		return ErrQuota
	case status == http.StatusNotFound && code == "area.chunk_not_found":
		return errChunkMissing
	case status == http.StatusNotFound && code == "area.checkpoint_not_found":
		return errNoCheckpoint
	case status == http.StatusGone && code == "area.journal_truncated":
		return errTruncated
	case status == http.StatusRequestEntityTooLarge:
		return ErrTooLarge
	case status == http.StatusConflict && (code == codeLeased || code == codeFenced):
		return ErrLeased
	case status == http.StatusConflict && code == codeMarksChanged:
		return errMarksChanged
	}
	// 401, 404, 410 area.purged, 408, 429, 5xx, and 400 or 405 (a request
	// outside the contract, e.g. a server of another version): the area
	// cannot be served right now.
	return ErrUnavailable
}

// transport speaks the area routes of one storage server for one area.
type transport struct {
	base   string // <BaseURL>/v1/areas/<area>
	secret string
	hc     *http.Client
}

func newTransport(acc Access, hc *http.Client) *transport {
	if hc == nil {
		hc = http.DefaultClient
	}
	return &transport{
		base:   strings.TrimRight(acc.Target.BaseURL, "/") + "/v1/areas/" + url.PathEscape(acc.AreaID),
		secret: acc.Target.Secret,
		hc:     hc,
	}
}

// do sends one request. A transport failure is ErrUnavailable (or the
// context's error); an error status is a *storageError, except the statuses
// in pass, which are returned with their open body.
func (tp *transport) do(ctx context.Context, method, suffix string, body []byte, ctype string, pass ...int) (*http.Response, error) {
	wctx, cancel := context.WithCancel(ctx)
	var stalled atomic.Bool
	// The stall timer runs from the start: sending the body re-arms it per
	// read, and so does every read of the answer (watchedBody). Only 60 s
	// without progress in either direction cuts the request.
	timer := time.AfterFunc(requestIdle, func() { stalled.Store(true); cancel() })
	req, err := http.NewRequestWithContext(wctx, method, tp.base+suffix, nil)
	if err != nil {
		timer.Stop()
		cancel()
		return nil, err
	}
	if body != nil {
		req.ContentLength = int64(len(body))
		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(&progressReader{r: bytes.NewReader(body), timer: timer}), nil
		}
		req.Body, _ = req.GetBody()
	}
	req.Header.Set("Authorization", authorizationType+tp.secret)
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	resp, err := tp.hc.Do(req)
	if err != nil {
		timer.Stop()
		cancel()
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case stalled.Load():
			return nil, fmt.Errorf("%w: storage server stalled", ErrUnavailable)
		}
		// The cause names the host; the error stays generic.
		return nil, fmt.Errorf("%w: storage server unreachable", ErrUnavailable)
	}
	resp.Body = &watchedBody{ReadCloser: resp.Body, timer: timer, cancel: cancel}
	if resp.StatusCode < 300 {
		return resp, nil
	}
	for _, s := range pass {
		if resp.StatusCode == s {
			return resp, nil
		}
	}
	defer resp.Body.Close()
	var e apiError
	_ = json.NewDecoder(io.LimitReader(resp.Body, maxSmallResponse)).Decode(&e)
	return nil, &storageError{status: resp.StatusCode, code: e.Code, kind: kindFor(resp.StatusCode, e.Code)}
}

// progressReader re-arms the request's stall timer each time the
// transport takes more of the request body, so a slow upload that keeps
// moving is never cut; one the server stops reading is.
type progressReader struct {
	r     io.Reader
	timer *time.Timer
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.timer.Reset(requestIdle)
	return n, err
}

// watchedBody re-arms the request's stall timer on every read and
// releases the request's context on close.
type watchedBody struct {
	io.ReadCloser
	timer  *time.Timer
	cancel context.CancelFunc
}

func (b *watchedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.timer.Reset(requestIdle)
	return n, err
}

func (b *watchedBody) Close() error {
	b.timer.Stop()
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// decodeBody decodes a JSON answer of at most limit bytes and closes it.
func decodeBody(resp *http.Response, limit int64, v any) error {
	defer resp.Body.Close()
	if err := json.NewDecoder(io.LimitReader(resp.Body, limit)).Decode(v); err != nil {
		return fmt.Errorf("%w: unreadable storage answer", ErrUnavailable)
	}
	return nil
}

func discard(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxSmallResponse))
	_ = resp.Body.Close()
}

// missing returns the ids (at most maxIDs) the server does not hold; the
// ones it holds are refreshed against garbage collection.
func (tp *transport) missing(ctx context.Context, ids []string) ([]string, error) {
	body, _ := json.Marshal(idsRequest{IDs: ids})
	resp, err := tp.do(ctx, http.MethodPost, "/chunks/missing", body, ctypeJSON)
	if err != nil {
		return nil, err
	}
	var out missingResponse
	return out.Missing, decodeBody(resp, maxSmallResponse+int64(len(body)), &out)
}

// batchPut uploads framed sealed chunks.
func (tp *transport) batchPut(ctx context.Context, frames []byte) error {
	resp, err := tp.do(ctx, http.MethodPost, "/chunks/batch-put", frames, ctypeBinary)
	if err != nil {
		return err
	}
	discard(resp)
	return nil
}

// appendFrame adds one batch frame: uint32 BE length, the 64-hex id, the
// sealed body.
func appendFrame(buf []byte, id string, sealed []byte) []byte {
	buf = binary.BigEndian.AppendUint32(buf, uint32(chunkIDLen+len(sealed)))
	buf = append(buf, id...)
	return append(buf, sealed...)
}

// batchGet fetches the sealed chunks ids, in order. Any missing id is
// errChunkMissing; the caller keeps the answer well under 32 MiB.
func (tp *transport) batchGet(ctx context.Context, ids []string) ([][]byte, error) {
	body, _ := json.Marshal(idsRequest{IDs: ids})
	resp, err := tp.do(ctx, http.MethodPost, "/chunks/batch-get", body, ctypeJSON)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	in := bufio.NewReader(io.LimitReader(resp.Body, maxBatchResponse+1))
	out := make([][]byte, 0, len(ids))
	short := fmt.Errorf("%w: truncated chunk batch", ErrUnavailable)
	for _, id := range ids {
		var head [batchFrameHeader + chunkIDLen]byte
		if _, err := io.ReadFull(in, head[:]); err != nil {
			return nil, short
		}
		n := int(binary.BigEndian.Uint32(head[:batchFrameHeader]))
		if n < chunkIDLen || n-chunkIDLen > maxChunkSealed || string(head[batchFrameHeader:]) != id {
			return nil, short
		}
		sealed := make([]byte, n-chunkIDLen)
		if _, err := io.ReadFull(in, sealed); err != nil {
			return nil, short
		}
		out = append(out, sealed)
	}
	return out, nil
}

// chunkSize returns the plaintext size of a stored chunk without fetching it.
func (tp *transport) chunkSize(ctx context.Context, id string) (int64, error) {
	resp, err := tp.do(ctx, http.MethodHead, "/chunks/"+id, nil, "")
	if err != nil {
		return 0, err
	}
	discard(resp)
	if resp.ContentLength < sealOverhead {
		return 0, fmt.Errorf("%w: chunk size unknown", ErrUnavailable)
	}
	return resp.ContentLength - sealOverhead, nil
}

// appendEntries appends one record. A CAS refusal is errConflict with the
// conflicts. The record carries the lease epoch ctx holds (WithLeaseEpoch),
// if any; an exclusive area refuses it without the current one, which is
// ErrLeased.
func (tp *transport) appendEntries(ctx context.Context, entries []wireEntry) (uint64, []wireConflict, error) {
	body, err := json.Marshal(appendRequest{Entries: entries, Epoch: leaseEpoch(ctx)})
	if err != nil {
		return 0, nil, err
	}
	resp, err := tp.do(ctx, http.MethodPost, "/journal", body, ctypeJSON, http.StatusConflict)
	if err != nil {
		return 0, nil, err
	}
	if resp.StatusCode == http.StatusConflict {
		var c conflictResponse
		if err := decodeBody(resp, maxSmallResponse, &c); err != nil {
			return 0, nil, err
		}
		if c.Code == codeFenced {
			return 0, nil, &storageError{status: http.StatusConflict, code: c.Code, kind: ErrLeased}
		}
		return 0, c.Conflicts, errConflict
	}
	var out appendResponse
	if err := decodeBody(resp, maxSmallResponse, &out); err != nil {
		return 0, nil, err
	}
	return out.Seq, nil, nil
}

// readJournal returns one page of records from seq from on.
func (tp *transport) readJournal(ctx context.Context, from uint64) (readResponse, error) {
	q := "/journal?from=" + strconv.FormatUint(from, 10) + "&limit=" + strconv.Itoa(maxReadRecords)
	resp, err := tp.do(ctx, http.MethodGet, q, nil, "")
	if err != nil {
		return readResponse{}, err
	}
	var out readResponse
	return out, decodeBody(resp, maxJournalPage, &out)
}

// latestCheckpoint returns the newest checkpoint's seq and sealed body, or
// errNoCheckpoint.
func (tp *transport) latestCheckpoint(ctx context.Context) (uint64, []byte, error) {
	resp, err := tp.do(ctx, http.MethodGet, "/checkpoints/latest", nil, "")
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	seq, err := strconv.ParseUint(resp.Header.Get("X-OP-Area-Checkpoint-Seq"), 10, 64)
	if err != nil || seq == 0 {
		return 0, nil, fmt.Errorf("%w: checkpoint without a seq", ErrUnavailable)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxCheckpoint+1))
	if err != nil || len(b) > maxCheckpoint {
		return 0, nil, fmt.Errorf("%w: unreadable checkpoint", ErrUnavailable)
	}
	return seq, b, nil
}

// stream follows the journal from seq from on and calls fn for every
// record and alive after every record fn applied and every heartbeat. It
// returns when ctx ends, fn fails, the stream ends (errTruncated when the
// journal was compacted past the reader) or the stream stays silent past
// streamIdle.
func (tp *transport) stream(ctx context.Context, from uint64, fn func(*wireRecord) error, alive func()) error {
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var idle atomic.Bool
	timer := time.AfterFunc(streamIdle, func() { idle.Store(true); cancel() })
	defer timer.Stop()
	resp, err := tp.do(sctx, http.MethodGet, "/journal/stream?from="+strconv.FormatUint(from, 10), nil, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64<<10), maxStreamLine)
	for sc.Scan() {
		timer.Reset(streamIdle)
		var line streamLine
		if err := json.Unmarshal(sc.Bytes(), &line); err != nil {
			return fmt.Errorf("%w: unreadable stream line", ErrUnavailable)
		}
		switch {
		case line.Code == "area.journal_truncated":
			return errTruncated
		case line.Code != "":
			return &storageError{status: http.StatusOK, code: line.Code, kind: ErrUnavailable}
		case line.Heartbeat:
			alive()
			continue
		}
		if err := fn(&line.wireRecord); err != nil {
			return err
		}
		alive()
	}
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case idle.Load():
		return errStreamIdle
	}
	return io.EOF // the server ended the stream (shutdown, grant change)
}

// putCheckpoint stores a sealed checkpoint of the tree at seq; with a
// non-nil plan only while no mark below plan.head is newer than plan.gen
// (errMarksChanged otherwise).
func (tp *transport) putCheckpoint(ctx context.Context, seq uint64, sealed []byte, plan *marksPlan) error {
	path := "/checkpoints/" + strconv.FormatUint(seq, 10)
	if plan != nil {
		path += "?marks_generation=" + strconv.FormatUint(plan.gen, 10) + "&planned_head=" + strconv.FormatUint(plan.head, 10)
	}
	resp, err := tp.do(ctx, http.MethodPut, path, sealed, ctypeBinary)
	if err != nil {
		return err
	}
	discard(resp)
	return nil
}

// compact truncates the journal through truncate (0: not at all) and drops
// the entries in drop; with a non-nil plan only while no mark below
// plan.head is newer than plan.gen (errMarksChanged otherwise).
func (tp *transport) compact(ctx context.Context, truncate uint64, drop []entryRef, plan *marksPlan) error {
	if drop == nil {
		drop = []entryRef{}
	}
	req := compactRequest{TruncateThroughSeq: truncate, Drop: drop}
	if plan != nil {
		req.MarksGeneration, req.PlannedHead = &plan.gen, &plan.head
	}
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	resp, err := tp.do(ctx, http.MethodPost, "/compact", body, ctypeJSON)
	if err != nil {
		return err
	}
	discard(resp)
	return nil
}

// listChunks returns the page of stored chunks after the id after.
func (tp *transport) listChunks(ctx context.Context, after string) (chunkPage, error) {
	q := "/chunks?limit=" + strconv.Itoa(maxListChunks)
	if after != "" {
		q += "&after=" + url.QueryEscape(after)
	}
	resp, err := tp.do(ctx, http.MethodGet, q, nil, "")
	if err != nil {
		return chunkPage{}, err
	}
	var out chunkPage
	return out, decodeBody(resp, maxSmallResponse, &out)
}

// deleteChunks deletes the chunks of ids that were not touched within
// grace seconds of the storage server's clock.
func (tp *transport) deleteChunks(ctx context.Context, ids []string, grace int64) (deleteResponse, error) {
	body, _ := json.Marshal(deleteRequest{IDs: ids, GraceSeconds: grace})
	resp, err := tp.do(ctx, http.MethodPost, "/chunks/delete", body, ctypeJSON)
	if err != nil {
		return deleteResponse{}, err
	}
	var out deleteResponse
	return out, decodeBody(resp, maxSmallResponse, &out)
}

// purge removes the area and all its data from the storage server. An area
// the server already purged (410 area.purged) is done.
func (tp *transport) purge(ctx context.Context) error {
	resp, err := tp.do(ctx, http.MethodDelete, "", nil, "")
	var se *storageError
	if errors.As(err, &se) && se.status == http.StatusGone && se.code == "area.purged" {
		return nil
	}
	if err != nil {
		return err
	}
	discard(resp)
	return nil
}
