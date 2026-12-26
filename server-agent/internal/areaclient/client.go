// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package areaclient speaks a storage server's file-area routes
// (/v1/areas/{area}, served by internal/areastore) from a workload
// ServerAgent. It is the agent's counterpart of the gateway's area client:
// the same keys (internal/areacrypt), the same wire shapes, so the sync
// engine can mirror an encrypted area into a working copy. The storage
// server only ever sees sealed bytes; names, paths and content are opened
// here with the area keys.
package areaclient

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/areacrypt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Outcomes a caller handles.
var (
	// ErrConflict is an append the storage server refused because an entry's
	// base version is no longer the file's head; the conflicts come with it.
	ErrConflict = errors.New("areaclient: version conflict")
	// ErrTruncated is a journal read or stream from a seq the storage server
	// compacted away; reload from the latest checkpoint.
	ErrTruncated = errors.New("areaclient: journal truncated")
	// ErrNoCheckpoint is an area without a checkpoint yet.
	ErrNoCheckpoint = errors.New("areaclient: no checkpoint")
	// ErrChunkMissing is a chunk the storage server does not hold.
	ErrChunkMissing = errors.New("areaclient: chunk not found")
	// ErrReadOnly is a write with a read-only key (HTTP 403).
	ErrReadOnly = errors.New("areaclient: area is read-only")
	// ErrQuota is a write the storage server's quota refused.
	ErrQuota = errors.New("areaclient: storage quota exceeded")
	// ErrTooLarge is a request or payload over a listener limit.
	ErrTooLarge = errors.New("areaclient: too large")
	// ErrUnavailable is any other failure to serve the area right now:
	// unreachable or stalled server, a refusal outside the contract, an
	// answer that does not decode or verify.
	ErrUnavailable = errors.New("areaclient: area unavailable")
	// ErrStreamIdle is a subscription that stayed silent (not even a
	// heartbeat) past the idle limit.
	ErrStreamIdle = errors.New("areaclient: subscription idle")
	// ErrLeased is an acquire while another holder's lease is live; the
	// error is a *LeasedError.
	ErrLeased = errors.New("areaclient: area is leased by another holder")
	// ErrFenced is an append or snapshot mark to an exclusive area, or a
	// renew, whose epoch is not the current lease's or whose lease expired,
	// was released or was broken: the writer lost the lease.
	ErrFenced = errors.New("areaclient: lease epoch is not current")
	// ErrNotExclusive is a snapshot mark on a shared (not exclusive) area.
	ErrNotExclusive = errors.New("areaclient: area is not exclusive")
	// ErrSnapshotLimit is a snapshot mark refused because the area holds
	// as many marks as it may and none of them may be pruned for it.
	ErrSnapshotLimit = errors.New("areaclient: snapshot mark limit reached")
	// ErrMarksChanged is a request planned against a marks generation that
	// a mark put, re-put or promoted since has made stale.
	ErrMarksChanged = errors.New("areaclient: snapshot marks changed")
	// ErrGone is a 410 other than a truncated journal: the area was purged
	// on the storage server. Retrying does not bring it back.
	ErrGone = errors.New("areaclient: area is gone")
)

// Storage codes the client tells apart.
const (
	codeLeased        = "area.leased"
	codeFenced        = "area.fenced"
	codeNotExclusive  = "area.not_exclusive"
	codeSnapshotLimit = "area.snapshot_limit"
	codeMarksChanged  = "area.marks_changed"
)

// StorageError is a refusal of the storage listener: its status, its {"code"}
// and the outcome above it maps to.
type StorageError struct {
	Status int
	Code   string
	kind   error
}

func (e *StorageError) Error() string {
	return fmt.Sprintf("areaclient: storage answered %d %s", e.Status, e.Code)
}

func (e *StorageError) Unwrap() error { return e.kind }

// Limits of the listener the client stays within, and of what it accepts.
const (
	sealOverhead     = 12 + 16 // GCM nonce and tag
	maxChunkSealed   = areacrypt.MaxChunk + sealOverhead
	maxIDs           = 1024
	maxReadRecords   = 1000
	maxBatchPut      = 16 << 20
	getPage          = 4 // chunks per batch-get, well under its 32 MiB answer
	maxSmallResponse = 1 << 20
	maxJournalPage   = 64 << 20
	maxBatchResponse = 32 << 20
	maxStreamLine    = 40 << 20
	maxCheckpoint    = 256 << 20
	batchFrameHeader = 4
	chunkIDLen       = 64
	ctypeJSON        = "application/json"
	ctypeBinary      = "application/octet-stream"
)

// requestIdle cuts a request whose answer does not start or stops flowing
// for this long; it is re-armed on every read (a variable so tests can
// shorten it). streamIdle ends a subscription that sent nothing, not even a
// heartbeat (every 15 s), for this long.
var (
	requestIdle = 60 * time.Second
	streamIdle  = 45 * time.Second
)

// Target is the storage server holding an area and the area's key there.
// BaseURL is the server's origin (scheme included); TLS, ServerName and CA
// only matter to NewHTTPClient.
type Target struct {
	BaseURL, ServerName, Secret string
	TLS                         bool
	CA                          []byte
	// Relay marks a gateway relay: BaseURL is then the relay's root (the
	// gateway's /api/agent/v1/area-relay), which takes the area id directly
	// below it, instead of a storage server's, which takes /v1/areas/<id>.
	Relay bool
}

// NewHTTPClient returns an HTTP client for t. Target.TLS must agree with the
// scheme of BaseURL (https with TLS, http without), else it is an error: TLS
// with http:// would send the secret in cleartext, and https:// without TLS
// would skip the pinned CA. With TLS the server is verified against CA (PEM;
// the system roots when empty) under ServerName. The transport is a clone of
// http.DefaultTransport in both modes (so proxy settings are honoured) and
// sets no Timeout, because a subscription is a long-lived response. The
// client never follows a redirect, so the bearer secret cannot be forwarded:
// storage routes do not redirect, and a 3xx surfaces as an ordinary refusal.
func NewHTTPClient(t Target) (*http.Client, error) {
	u, err := url.Parse(t.BaseURL)
	if err != nil {
		return nil, errors.New("areaclient: the storage server URL does not parse")
	}
	if want := map[bool]string{true: "https", false: "http"}[t.TLS]; u.Scheme != want {
		return nil, fmt.Errorf("areaclient: TLS=%t does not match the %q scheme of the storage server URL", t.TLS, u.Scheme)
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if t.TLS {
		cfg := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: t.ServerName}
		if len(t.CA) > 0 {
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(t.CA) {
				return nil, errors.New("areaclient: the storage server CA does not parse")
			}
			cfg.RootCAs = pool
		}
		tr.TLSClientConfig = cfg
	}
	return &http.Client{
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

// Client speaks one area on one storage server. It is safe for concurrent
// use.
type Client struct {
	base   string // <BaseURL>/v1/areas/<area> (a relay: <BaseURL>/<area>)
	secret string
	keys   *areacrypt.Keys
	hc     *http.Client
}

// New returns a client for the area keys belong to; a nil hc is
// http.DefaultClient.
func New(t Target, keys *areacrypt.Keys, hc *http.Client) *Client {
	if hc == nil {
		hc = http.DefaultClient
	}
	base := strings.TrimRight(t.BaseURL, "/")
	if t.Relay {
		base += "/" + url.PathEscape(keys.AreaID)
	} else {
		base += "/v1/areas/" + url.PathEscape(keys.AreaID)
	}
	return &Client{base: base, secret: t.Secret, keys: keys, hc: hc}
}

// Keys returns the area keys the client opens entries with.
func (c *Client) Keys() *areacrypt.Keys { return c.keys }

func kindFor(status int, code string) error {
	switch {
	case status == http.StatusForbidden:
		return ErrReadOnly
	case status == http.StatusInsufficientStorage:
		return ErrQuota
	case status == http.StatusNotFound && code == "area.chunk_not_found":
		return ErrChunkMissing
	case status == http.StatusNotFound && code == "area.checkpoint_not_found":
		return ErrNoCheckpoint
	case status == http.StatusGone && code == "area.journal_truncated":
		return ErrTruncated
	case status == http.StatusGone:
		return ErrGone
	case status == http.StatusRequestEntityTooLarge:
		return ErrTooLarge
	case status == http.StatusConflict && code == codeLeased:
		return ErrLeased
	case status == http.StatusConflict && code == codeFenced:
		return ErrFenced
	case status == http.StatusConflict && code == codeNotExclusive:
		return ErrNotExclusive
	case status == http.StatusConflict && code == codeSnapshotLimit:
		return ErrSnapshotLimit
	case status == http.StatusConflict && code == codeMarksChanged:
		return ErrMarksChanged
	}
	return ErrUnavailable
}

// do sends one request. A transport failure is ErrUnavailable (or the
// context's error); an error status is a *StorageError, except the statuses
// in pass, which are returned with their open body.
func (c *Client) do(ctx context.Context, method, suffix string, body []byte, ctype string, pass ...int) (*http.Response, error) {
	wctx, cancel := context.WithCancel(ctx)
	var stalled atomic.Bool
	timer := time.AfterFunc(requestIdle, func() { stalled.Store(true); cancel() })
	req, err := http.NewRequestWithContext(wctx, method, c.base+suffix, nil)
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
	req.Header.Set("Authorization", "Bearer "+c.secret)
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		timer.Stop()
		cancel()
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case stalled.Load():
			return nil, fmt.Errorf("%w: storage server stalled", ErrUnavailable)
		}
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
	var e struct {
		Code string `json:"code"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, maxSmallResponse)).Decode(&e)
	return nil, &StorageError{Status: resp.StatusCode, Code: e.Code, kind: kindFor(resp.StatusCode, e.Code)}
}

// progressReader re-arms the stall timer as the request body is taken.
type progressReader struct {
	r     io.Reader
	timer *time.Timer
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.timer.Reset(requestIdle)
	return n, err
}

// watchedBody re-arms the stall timer on every read and releases the
// request's context on close.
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

// --- chunks ---

// Chunk is one plaintext chunk of a file and its id (areacrypt.Keys.ChunkID).
type Chunk struct {
	ID    string
	Plain []byte
}

// Missing returns the ids of ids the storage server does not hold, in
// order; the ones it holds are refreshed against its garbage collection.
func (c *Client) Missing(ctx context.Context, ids []string) ([]string, error) {
	var out []string
	for len(ids) > 0 {
		page := ids[:min(maxIDs, len(ids))]
		ids = ids[len(page):]
		body, _ := json.Marshal(struct {
			IDs []string `json:"ids"`
		}{page})
		resp, err := c.do(ctx, http.MethodPost, "/chunks/missing", body, ctypeJSON)
		if err != nil {
			return nil, err
		}
		var r struct {
			Missing []string `json:"missing"`
		}
		if err := decodeBody(resp, maxSmallResponse+int64(len(body)), &r); err != nil {
			return nil, err
		}
		out = append(out, r.Missing...)
	}
	return out, nil
}

// PutBatch seals and uploads chunks, in batch-puts of at most 16 MiB. It
// needs a read-write key.
func (c *Client) PutBatch(ctx context.Context, chunks []Chunk) error {
	var body []byte
	flush := func() error {
		if len(body) == 0 {
			return nil
		}
		resp, err := c.do(ctx, http.MethodPost, "/chunks/batch-put", body, ctypeBinary)
		if err != nil {
			return err
		}
		discard(resp)
		body = nil
		return nil
	}
	for _, ch := range chunks {
		if len(ch.ID) != chunkIDLen || len(ch.Plain) > areacrypt.MaxChunk {
			return ErrTooLarge
		}
		sealed := c.keys.SealChunk(ch.ID, ch.Plain)
		if len(body) > 0 && len(body)+batchFrameHeader+chunkIDLen+len(sealed) > maxBatchPut {
			if err := flush(); err != nil {
				return err
			}
		}
		body = binary.BigEndian.AppendUint32(body, uint32(chunkIDLen+len(sealed)))
		body = append(body, ch.ID...)
		body = append(body, sealed...)
	}
	return flush()
}

// GetBatch fetches, opens and verifies the chunks ids, in order. A chunk the
// server lacks is ErrChunkMissing; one that does not open or does not hash
// to its id is ErrUnavailable.
func (c *Client) GetBatch(ctx context.Context, ids []string) ([][]byte, error) {
	out := make([][]byte, 0, len(ids))
	for len(ids) > 0 {
		page := ids[:min(getPage, len(ids))]
		ids = ids[len(page):]
		sealed, err := c.batchGet(ctx, page)
		if err != nil {
			return nil, err
		}
		for i, id := range page {
			plain, err := c.keys.OpenChunk(id, sealed[i])
			if err != nil || c.keys.ChunkID(plain) != id {
				return nil, fmt.Errorf("%w: a chunk failed verification", ErrUnavailable)
			}
			out = append(out, plain)
		}
	}
	return out, nil
}

func (c *Client) batchGet(ctx context.Context, ids []string) ([][]byte, error) {
	body, _ := json.Marshal(struct {
		IDs []string `json:"ids"`
	}{ids})
	resp, err := c.do(ctx, http.MethodPost, "/chunks/batch-get", body, ctypeJSON)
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

// --- journal ---

// Entry is one journal entry: plaintext CAS metadata and the sealed payload
// (base64 in JSON). PutEntry and DeleteEntry build them.
type Entry struct {
	FileID        string `json:"file_id"`
	NewVersionID  string `json:"new_version_id"`
	BaseVersionID string `json:"base_version_id"`
	Kind          string `json:"kind"`
	Payload       []byte `json:"payload,omitempty"`
}

// Record is one journal record, the entries of one append, with the storage
// server's time of it.
type Record struct {
	Seq     uint64    `json:"seq"`
	Time    time.Time `json:"time"`
	Entries []Entry   `json:"entries"`
}

// Conflict is an entry an append rejected, with the file's current head.
type Conflict struct {
	FileID        string `json:"file_id"`
	HeadVersionID string `json:"head_version_id"`
	Deleted       bool   `json:"deleted,omitempty"`
}

// Page is one page of journal records and the journal's bounds.
type Page struct {
	Records   []Record `json:"records"`
	HeadSeq   uint64   `json:"head_seq"`
	OldestSeq uint64   `json:"oldest_seq"`
}

// Append appends entries as one record and returns its seq. An entry whose
// base version is no longer the file's head refuses the whole append: the
// conflicts come back with ErrConflict. epoch is the writer's fencing
// epoch; 0 means unfenced and is left out of the request. An exclusive area
// refuses an append without the current lease's epoch with ErrFenced.
func (c *Client) Append(ctx context.Context, entries []Entry, epoch uint64) (uint64, []Conflict, error) {
	body, err := json.Marshal(struct {
		Entries []Entry `json:"entries"`
		Epoch   uint64  `json:"epoch,omitempty"`
	}{entries, epoch})
	if err != nil {
		return 0, nil, err
	}
	resp, err := c.do(ctx, http.MethodPost, "/journal", body, ctypeJSON, http.StatusConflict)
	if err != nil {
		return 0, nil, err
	}
	if resp.StatusCode == http.StatusConflict {
		var r struct {
			Code      string     `json:"code"`
			Conflicts []Conflict `json:"conflicts"`
		}
		if err := decodeBody(resp, maxSmallResponse, &r); err != nil {
			return 0, nil, err
		}
		if r.Code == codeFenced {
			return 0, nil, &StorageError{Status: http.StatusConflict, Code: r.Code, kind: ErrFenced}
		}
		return 0, r.Conflicts, ErrConflict
	}
	var out struct {
		Seq uint64 `json:"seq"`
	}
	if err := decodeBody(resp, maxSmallResponse, &out); err != nil {
		return 0, nil, err
	}
	return out.Seq, nil, nil
}

// Read returns one page of records from seq from on.
func (c *Client) Read(ctx context.Context, from uint64) (Page, error) {
	q := "/journal?from=" + strconv.FormatUint(from, 10) + "&limit=" + strconv.Itoa(maxReadRecords)
	resp, err := c.do(ctx, http.MethodGet, q, nil, "")
	if err != nil {
		return Page{}, err
	}
	var out Page
	return out, decodeBody(resp, maxJournalPage, &out)
}

// Stream follows the journal from seq from on and calls fn for every record
// (heartbeats are swallowed). It returns when ctx ends, fn fails, the stream
// ends (io.EOF: shutdown or a grant change), the journal was compacted past
// the reader (ErrTruncated) or the stream stayed silent past the idle limit
// (ErrStreamIdle).
func (c *Client) Stream(ctx context.Context, from uint64, fn func(Record) error) error {
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var idle atomic.Bool
	timer := time.AfterFunc(streamIdle, func() { idle.Store(true); cancel() })
	defer timer.Stop()
	resp, err := c.do(sctx, http.MethodGet, "/journal/stream?from="+strconv.FormatUint(from, 10), nil, "")
	if err != nil {
		if idle.Load() && ctx.Err() == nil {
			return ErrStreamIdle
		}
		return err
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64<<10), maxStreamLine)
	for sc.Scan() {
		timer.Reset(streamIdle)
		var line struct {
			Record
			Heartbeat bool   `json:"heartbeat"`
			Code      string `json:"code"`
		}
		if err := json.Unmarshal(sc.Bytes(), &line); err != nil {
			return fmt.Errorf("%w: unreadable stream line", ErrUnavailable)
		}
		switch {
		case line.Code == "area.journal_truncated":
			return ErrTruncated
		case line.Code != "":
			return &StorageError{Status: http.StatusOK, Code: line.Code, kind: ErrUnavailable}
		case line.Heartbeat:
			continue
		}
		if err := fn(line.Record); err != nil {
			return err
		}
	}
	if err := sc.Err(); err != nil && ctx.Err() == nil && !idle.Load() {
		// An over-long line or a broken read is not a graceful end.
		return fmt.Errorf("%w: unreadable stream", ErrUnavailable)
	}
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case idle.Load():
		return ErrStreamIdle
	}
	return io.EOF
}

// --- usage ---

// Usage is an area's usage on the storage server.
type Usage struct {
	StoredBytes            int64  `json:"stored_bytes"`
	ChunkCount             int64  `json:"chunk_count"`
	HeadSeq                uint64 `json:"head_seq"`
	OldestSeq              uint64 `json:"oldest_seq"`
	CheckpointSeq          uint64 `json:"checkpoint_seq"`
	EntriesSinceCheckpoint int64  `json:"entries_since_checkpoint"`
}

// Usage returns the area's usage.
func (c *Client) Usage(ctx context.Context) (Usage, error) {
	resp, err := c.do(ctx, http.MethodGet, "/usage", nil, "")
	if err != nil {
		return Usage{}, err
	}
	var out Usage
	return out, decodeBody(resp, maxSmallResponse, &out)
}
