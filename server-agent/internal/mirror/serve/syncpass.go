// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package serve

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/store"
	"op-ai-server-agent/internal/transfer"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// statePartial: a sync pass reached a bound and continues from its cursor.
const statePartial = "partial"

// Codes a sync pass reports.
const (
	codePeerUnreachable = "mirror.peer_unreachable"
	codePeerFailed      = "mirror.peer_failed"
	codeSpaceExhausted  = "mirror.space_exhausted"
	codeSyncDiskLow     = "mirror.sync_disk_low"
	codeIntegrityFailed = "mirror.integrity_failed"
)

// Bounds of a sync pass.
const (
	// syncPageLimit is the entries a pass asks for per index page (the
	// holder's maximum); a page holding more is malformed.
	syncPageLimit = maxSyncPageLimit
	// maxSyncPullPageBytes bounds an index page body the pass reads (twice
	// the holder's own bound, maxSyncPageBytes).
	maxSyncPullPageBytes = 2 << 20
	// syncDiskFloor is the free volume space a pull leaves at least.
	syncDiskFloor = 1 << 30
	// maxSyncContentType bounds a copied content type.
	maxSyncContentType = 255
	// maxSyncCodeBody bounds what a pass reads of a refusal for its code.
	maxSyncCodeBody = 4 << 10
	// maxSyncEntrySize bounds a listed entry's size; a larger one makes
	// the page malformed.
	maxSyncEntrySize = 1 << 40
	// maxSyncPeerCodeName bounds the name of a peer's code after "mirror.".
	maxSyncPeerCodeName = 48
)

// syncTuning tunes the sync worker; withDefaults fills its zero fields.
type syncTuning struct {
	// A pass ends partial after maxPulls pulls or maxListed listed entries,
	// and failed at its maxFailures-th failed entry.
	maxPulls, maxListed, maxFailures int
	// When passes start (the worker's schedule).
	initialDelay, initialJitter            time.Duration
	interval, intervalJitter, partialDelay time.Duration
	// reportLinger keeps a pair's terminal result in the report;
	// idleTimeout ends an index or blob body that sends nothing for so long.
	reportLinger, idleTimeout time.Duration
	// pageDeadline bounds one index page, request and body, and a refusal
	// body; passBound ends a pass partial once it ran so long (checked
	// between entries; a pull running past it is cut, see pullGuard);
	// freeSpaceTimeout bounds one Options.FreeSpace call.
	pageDeadline, passBound, freeSpaceTimeout time.Duration
	// pullMinRate (bytes per second) keeps a pull running past the pass
	// bound only while it is at least this fast.
	pullMinRate int
}

func (t syncTuning) withDefaults() syncTuning {
	orDefault(&t.maxPulls, 10_000)
	orDefault(&t.maxListed, 200_000)
	orDefault(&t.maxFailures, 16)
	orDefault(&t.initialDelay, time.Minute)
	orDefault(&t.initialJitter, 30*time.Second)
	orDefault(&t.interval, 30*time.Minute)
	orDefault(&t.intervalJitter, 5*time.Minute)
	orDefault(&t.partialDelay, time.Minute)
	orDefault(&t.reportLinger, 60*time.Second)
	orDefault(&t.idleTimeout, 2*time.Minute)
	orDefault(&t.pageDeadline, 2*time.Minute)
	orDefault(&t.passBound, 10*time.Minute)
	orDefault(&t.freeSpaceTimeout, 5*time.Second)
	orDefault(&t.pullMinRate, 64<<10)
	return t
}

func orDefault[T int | time.Duration](v *T, d T) {
	if *v <= 0 {
		*v = d
	}
}

// syncPair is one source synced from one peer.
type syncPair struct {
	source string
	peer   transfer.MirrorEndpoint
}

func (p syncPair) id() string { return p.source + "\x00" + p.peer.ServerID }

// syncPass is one running pass of a pair.
type syncPass struct {
	s        *Service
	ctx      context.Context
	pair     syncPair
	tune     syncTuning
	progress func(transfer.MirrorSyncResult)
	res      transfer.MirrorSyncResult
	cursor   string    // the last key handled
	started  time.Time // monotonic, for passBound
	// pullCut: the last pull was cut by its pullGuard (past the pass bound
	// and below pullMinRate); the pass ends partial before that entry,
	// whose key cut records.
	pullCut bool
	cut     string
	// skip is a key counted failed instead of pulled (see passStart).
	skip string
}

// passStart is where a pass starts: after cursor ("" = the start), counting
// skip, a key whose pulls were cut in maxPullCuts passes of the pair in a
// row, as failed instead of pulling it again (a trickling peer must not pin
// the pair's cursor; the next pass from the start retries it). startedAt is
// the result's StartedAt (zero: Options.Now when the pass starts).
type passStart struct {
	cursor, skip string
	startedAt    time.Time
}

// passEnd is how a pass ended: its terminal result, the cursor the next
// pass continues from ("" = the start) and, for a pass ended partial by a
// cut pull, the key that was cut.
type passEnd struct {
	res    transfer.MirrorSyncResult
	cursor string
	cut    string
}

// runSyncPass runs one pass of pair from start and returns its terminal
// result and the cursor to continue from: only for a partial pass and for
// one ended by the failure cap (the next pass goes on past the failing
// keys); else "". A pull cut by its pullGuard ends the pass partial at the
// last completed key (the entry is retried) and names the cut key. progress
// gets the running result after every entry. A cancelled ctx ends the pass
// at once (the writer aborted); the caller drops its result.
//
// Every listed artifact not held locally (under any kind or hash: a local
// entry wins and is never replaced) is pulled from the peer's blob route,
// checked against the listed SHA-256 and size, and committed with origin
// sync through a writer that never evicts. A pull stops the pass when it
// would take the store over 90 % of its effective limit
// (mirror.space_exhausted) or leave less than syncDiskFloor free on the
// volume (mirror.sync_disk_low).
func (s *Service) runSyncPass(ctx context.Context, pair syncPair, start passStart, progress func(transfer.MirrorSyncResult)) passEnd {
	if start.startedAt.IsZero() {
		start.startedAt = s.opts.Now()
	}
	p := &syncPass{
		s: s, ctx: ctx, pair: pair, tune: s.opts.sync, progress: progress,
		res:    transfer.MirrorSyncResult{Source: pair.source, PeerServerID: pair.peer.ServerID, State: stateRunning, StartedAt: start.startedAt},
		cursor: start.cursor, skip: start.skip, started: time.Now(),
	}
	return p.finish(p.run())
}

// run pages the peer's index from the cursor and handles its entries; it
// returns the pass's terminal state and code.
func (p *syncPass) run() (state, code string) {
	if p.s.cfg.Load().peerKey == "" {
		return stateFailed, codePeerFailed
	}
	after := p.cursor
	for {
		if p.boundReached() {
			return statePartial, ""
		}
		page, code := p.fetchPage(after)
		if code != "" {
			return stateFailed, code
		}
		if state, code, ended := p.handlePage(page); ended {
			return state, code
		}
		if page.Next == "" {
			return stateDone, ""
		}
		after = page.Next
	}
}

// handlePage handles a page's entries in order; ended reports that the pass
// ends (cancelled, bounded, failed) with state and code.
func (p *syncPass) handlePage(page syncIndexPage) (state, code string, ended bool) {
	for _, en := range page.Entries {
		if p.ctx.Err() != nil {
			return stateFailed, "", true
		}
		if p.boundReached() {
			return statePartial, "", true
		}
		code, end := p.handle(en)
		if end && p.pullCut {
			p.res.Listed-- // the next pass lists it again
			p.cut = en.Key
			return statePartial, "", true
		}
		if end {
			return stateFailed, code, true
		}
		p.cursor = en.Key
		if p.res.Failed >= p.tune.maxFailures {
			return stateFailed, code, true
		}
		p.progress(p.res)
	}
	return "", "", false
}

// boundReached reports whether the pass, having handled an entry, reached
// its pull, listing or wall-clock bound.
func (p *syncPass) boundReached() bool {
	return p.res.Listed > 0 && (p.res.Pulled >= p.tune.maxPulls || p.res.Listed >= p.tune.maxListed ||
		time.Since(p.started) >= p.tune.passBound)
}

// finish stamps the terminal result, logs a failed pass (source, peer server
// id and code only) and picks the cursor to return.
func (p *syncPass) finish(state, code string) passEnd {
	p.res.State, p.res.Code, p.res.FinishedAt = state, code, p.s.opts.Now()
	if p.ctx.Err() != nil {
		return passEnd{res: p.res}
	}
	if state == stateFailed {
		p.s.log.Warn("mirror: sync pass failed", "source", p.pair.source, "peer", p.pair.peer.ServerID, "code", code)
	}
	if state == statePartial || (state == stateFailed && p.res.Failed >= p.tune.maxFailures) {
		return passEnd{res: p.res, cursor: p.cursor, cut: p.cut}
	}
	return passEnd{res: p.res}
}

// get asks the peer's sync route (index or blob) with query q. A transport
// error is mirror.peer_unreachable, no peer key mirror.peer_failed.
func (p *syncPass) get(ctx context.Context, route string, q url.Values) (*http.Response, string) {
	path := (&url.URL{Path: syncPrefix + p.pair.source + "/" + route}).EscapedPath()
	resp, err := p.s.peers.do(ctx, p.pair.peer, http.MethodGet, path, q.Encode(), nil, p.s.cfg.Load().peerKey)
	if errors.Is(err, errNoPeerKey) {
		return nil, codePeerFailed
	}
	if err != nil {
		p.s.log.Debug("mirror: sync request failed", "source", p.pair.source, "peer", p.pair.peer.ServerID, "route", route, "error", mirror.PathFree(err))
		return nil, codePeerUnreachable
	}
	return resp, ""
}

// fetchPage reads one index page after after, within pageDeadline, and
// checks it; a failure is returned as the pass's code.
func (p *syncPass) fetchPage(after string) (syncIndexPage, string) {
	ctx, cancel := context.WithTimeout(p.ctx, p.tune.pageDeadline)
	defer cancel()
	resp, code := p.get(ctx, "index", url.Values{"after": {after}, "limit": {strconv.Itoa(syncPageLimit)}})
	if code != "" {
		return syncIndexPage{}, code
	}
	body := mirror.NewIdleBody(ctx, resp.Body, p.tune.idleTimeout)
	defer body.Close()
	if resp.StatusCode != http.StatusOK {
		return syncIndexPage{}, peerCode(body)
	}
	raw, err := io.ReadAll(io.LimitReader(body, maxSyncPullPageBytes+1))
	if err != nil {
		p.s.log.Debug("mirror: sync index read failed", "source", p.pair.source, "peer", p.pair.peer.ServerID, "error", mirror.PathFree(err))
		return syncIndexPage{}, codePeerUnreachable
	}
	var page syncIndexPage
	if len(raw) > maxSyncPullPageBytes || json.Unmarshal(raw, &page) != nil || !validSyncPage(page, after) {
		return syncIndexPage{}, codePeerFailed
	}
	return page, ""
}

// validSyncPage checks a page asked after after: at most syncPageLimit
// entries, keys valid (1..maxSyncKeyBytes, ValidKeyText), strictly
// ascending and after after, SHA-256 64 lower hex, sizes 0..maxSyncEntrySize,
// and next either "" or the last key.
func validSyncPage(page syncIndexPage, after string) bool {
	if len(page.Entries) > syncPageLimit {
		return false
	}
	prev := after
	for _, e := range page.Entries {
		if e.Key <= prev || !validSyncKey(e.Key) || !validSyncSHA256(e.SHA256) || e.Size < 0 || e.Size > maxSyncEntrySize {
			return false
		}
		prev = e.Key
	}
	return page.Next == "" || (len(page.Entries) > 0 && page.Next == prev)
}

func validSyncSHA256(h string) bool {
	return len(h) == sha256.Size*2 && !strings.ContainsFunc(h, func(r rune) bool {
		return (r < '0' || r > '9') && (r < 'a' || r > 'f')
	})
}

// peerCode is the code of a peer's refusal body when it is a mirror code
// (mirror.<1..48 of a-z and _>), else mirror.peer_failed.
func peerCode(body io.Reader) string {
	var v struct {
		Code string `json:"code"`
	}
	raw, _ := io.ReadAll(io.LimitReader(body, maxSyncCodeBody))
	if json.Unmarshal(raw, &v) != nil {
		return codePeerFailed
	}
	name, ok := strings.CutPrefix(v.Code, "mirror.")
	if !ok || name == "" || len(name) > maxSyncPeerCodeName || strings.ContainsFunc(name, func(r rune) bool {
		return (r < 'a' || r > 'z') && r != '_'
	}) {
		return codePeerFailed
	}
	return v.Code
}

// handle takes one listed entry: held locally → skipped; the pass's skip
// key → failed (mirror.peer_unreachable: its pulls never completed in time);
// else the room checks and the pull. end reports that code ends the pass.
func (p *syncPass) handle(en syncIndexEntry) (code string, end bool) {
	p.res.Listed++
	if _, held := p.s.st.Lookup(p.pair.source, en.Key); held {
		p.res.Skipped++
		return "", false
	}
	if en.Key == p.skip {
		return p.entryFailed(en, codePeerUnreachable)
	}
	if code := p.roomFor(en.Size); code != "" {
		return code, true
	}
	return p.pull(en)
}

// roomFor checks that size more bytes keep the store within 90 % of its
// effective limit (mirror.space_exhausted) and, with Options.FreeSpace,
// leave syncDiskFloor free on the volume (mirror.sync_disk_low; so is a
// FreeSpace error or timeout). The store's figures may change before the
// reservation; its hard limit holds regardless.
func (p *syncPass) roomFor(size int64) string {
	used, limit := p.s.st.Space()
	if limit > 0 && size > limit-limit/10-used {
		return codeSpaceExhausted
	}
	if p.s.opts.FreeSpace == nil {
		return ""
	}
	free, err := p.s.freeSpace(p.ctx, p.tune.freeSpaceTimeout)
	if err != nil || free < syncDiskFloor || free-syncDiskFloor < uint64(size) {
		return codeSyncDiskLow
	}
	return ""
}

// errFreeSpaceTimeout: Options.FreeSpace did not answer in time;
// errFreeSpaceBusy: an earlier call still runs.
var (
	errFreeSpaceTimeout = errors.New("mirror serve: free space not known in time")
	errFreeSpaceBusy    = errors.New("mirror serve: free space probe still running")
)

// freeSpace calls Options.FreeSpace, giving up after timeout or when ctx
// ends (a hung volume must not hold the pass). The call itself is left to
// finish; until it does no other call starts and freeSpace answers
// errFreeSpaceBusy, so a volume that hangs for good costs one goroutine.
func (s *Service) freeSpace(ctx context.Context, timeout time.Duration) (uint64, error) {
	if !s.freeProbe.CompareAndSwap(false, true) {
		return 0, errFreeSpaceBusy
	}
	type result struct {
		free uint64
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		free, err := s.opts.FreeSpace()
		s.freeProbe.Store(false) // before the send: a caller that got the answer may probe again
		ch <- result{free, err}
	}()
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case r := <-ch:
		return r.free, r.err
	case <-t.C:
		return 0, errFreeSpaceTimeout
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// pull asks the peer for en's content under a pullGuard. A 404
// mirror.not_held (gone since the listing) is skipped; a 5xx
// mirror.io_failed (the holder could not read the blob) fails the entry;
// any other refusal (its body read within pageDeadline) ends the pass with
// the peer's code.
// An answer whose stated SHA-256 or length is not the listed one fails the
// entry, its body unread. A pull the guard cuts sets pullCut.
func (p *syncPass) pull(en syncIndexEntry) (code string, end bool) {
	g := p.newPullGuard()
	defer g.stop()
	code, end = p.pullGuarded(g, en)
	if end && g.cut.Load() && p.ctx.Err() == nil {
		p.pullCut = true
	}
	return code, end
}

func (p *syncPass) pullGuarded(g *pullGuard, en syncIndexEntry) (code string, end bool) {
	resp, code := p.get(g.ctx, "blob", url.Values{"key": {en.Key}})
	if code != "" {
		return code, true
	}
	if resp.StatusCode != http.StatusOK {
		c := p.refusalCode(g.ctx, resp)
		switch {
		case resp.StatusCode == http.StatusNotFound && c == codeNotHeld:
			p.res.Skipped++
			return "", false
		case resp.StatusCode >= http.StatusInternalServerError && c == codeIOFailed:
			// The holder could not read this blob: the entry's failure,
			// not the peer's, so later keys are still pulled.
			return p.entryFailed(en, c)
		}
		return c, true
	}
	body := mirror.NewIdleBody(g.ctx, resp.Body, p.tune.idleTimeout)
	defer body.Close()
	if resp.Header.Get(mirror.HeaderSHA256) != en.SHA256 || resp.ContentLength != en.Size {
		return p.entryFailed(en, codeIntegrityFailed)
	}
	return p.store(en, resp.Header, &countingReader{r: body, n: &g.received})
}

// refusalCode reads a refusal's code (peerCode) within pageDeadline.
func (p *syncPass) refusalCode(ctx context.Context, resp *http.Response) string {
	rctx, cancel := context.WithTimeout(ctx, p.tune.pageDeadline)
	defer cancel()
	body := mirror.NewIdleBody(rctx, resp.Body, p.tune.idleTimeout)
	defer body.Close()
	return peerCode(body)
}

// pullGuard bounds one pull in time. Its context is cut once the pull is
// past both the pass's bound (started + passBound) and its own allowance,
// pageDeadline plus the time its received bytes take at pullMinRate: a
// trickling body cannot hold the pass, while a pull keeping up the minimum
// rate may run past the pass bound (a large artifact is never cut for its
// size alone). The idle reader still ends a body that stops.
type pullGuard struct {
	ctx      context.Context
	cancel   context.CancelFunc
	passEnd  time.Time
	start    time.Time
	grace    time.Duration
	minRate  float64
	received atomic.Int64
	cut      atomic.Bool

	mu    sync.Mutex
	done  bool
	timer *time.Timer
}

func (p *syncPass) newPullGuard() *pullGuard {
	ctx, cancel := context.WithCancel(p.ctx)
	g := &pullGuard{
		ctx: ctx, cancel: cancel,
		passEnd: p.started.Add(p.tune.passBound), start: time.Now(),
		grace: p.tune.pageDeadline, minRate: float64(p.tune.pullMinRate),
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.timer = time.AfterFunc(time.Until(g.deadline()), g.check)
	return g
}

// maxPullAllowance caps the rate allowance (no overflow of a Duration).
const maxPullAllowance = 1e6 * float64(time.Hour)

// deadline is when the pull is cut unless more bytes arrive.
func (g *pullGuard) deadline() time.Time {
	allowance := min(float64(g.received.Load())/g.minRate*float64(time.Second), maxPullAllowance)
	d := g.start.Add(g.grace + time.Duration(allowance))
	if g.passEnd.After(d) {
		return g.passEnd
	}
	return d
}

// check cuts the pull when its deadline passed, else re-arms for the
// deadline its received bytes give now.
func (g *pullGuard) check() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.done {
		return
	}
	d := time.Until(g.deadline())
	if d <= 0 {
		g.cut.Store(true)
		g.cancel()
		return
	}
	g.timer.Reset(d)
}

func (g *pullGuard) stop() {
	g.mu.Lock()
	g.done = true
	g.timer.Stop()
	g.mu.Unlock()
	g.cancel()
}

// countingReader adds the bytes read from r to n.
type countingReader struct {
	r io.Reader
	n *atomic.Int64
}

func (c *countingReader) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	c.n.Add(int64(n))
	return n, err
}

// entryFailed counts a failed entry; the pass goes on (up to its cap).
func (p *syncPass) entryFailed(en syncIndexEntry, code string) (string, bool) {
	p.res.Failed++
	p.s.log.Debug("mirror: sync entry failed", "source", p.pair.source, "peer", p.pair.peer.ServerID, "key", en.Key, "code", code)
	return code, false
}

// readTracker remembers the first read error of r (io.EOF aside), so a copy
// tells the peer's failure from the store's.
type readTracker struct {
	r   io.Reader
	err error
}

func (t *readTracker) Read(b []byte) (int, error) {
	n, err := t.r.Read(b)
	if err != nil && err != io.EOF && t.err == nil {
		t.err = err
	}
	return n, err
}

// store writes en's body through a non-evicting writer reserved for its
// listed size and commits it. A read error is mirror.peer_unreachable, a
// refused reservation mirror.space_exhausted (both end the pass); a body of
// another length fails the entry.
func (p *syncPass) store(en syncIndexEntry, h http.Header, body io.Reader) (code string, end bool) {
	w, err := p.s.st.BeginNoEvict(p.pair.source, en.Key, store.KindArtifact)
	if err != nil {
		p.s.log.Debug("mirror: sync write failed", "source", p.pair.source, "error", mirror.PathFree(err))
		return codeIOFailed, true
	}
	defer w.Abort()
	if err := w.Expect(en.Size); err != nil {
		return storeCode(err), true
	}
	src := &readTracker{r: body}
	n, err := io.Copy(w, io.LimitReader(src, en.Size+1))
	switch {
	case src.err != nil:
		p.s.log.Debug("mirror: sync blob read failed", "source", p.pair.source, "peer", p.pair.peer.ServerID, "error", mirror.PathFree(src.err))
		return codePeerUnreachable, true
	case err != nil:
		p.s.log.Debug("mirror: sync write failed", "source", p.pair.source, "error", mirror.PathFree(err))
		return storeCode(err), true
	case n != en.Size:
		return p.entryFailed(en, codeIntegrityFailed)
	}
	return p.commit(w, en, h)
}

func storeCode(err error) string {
	if errors.Is(err, store.ErrSpaceExhausted) {
		return codeSpaceExhausted
	}
	return codeIOFailed
}

// commit commits en with origin sync against the listed SHA-256, unverified
// when the listing says so, keeping the peer's content type. A key stored
// meanwhile is kept (skipped); a hash mismatch fails the entry.
func (p *syncPass) commit(w *store.Writer, en syncIndexEntry, h http.Header) (code string, end bool) {
	meta := syncMeta(h.Get(mirror.HeaderContentTypeCopy))
	var err error
	if en.Unverified {
		_, err = w.CommitUnverifiedExpect(meta, store.OriginSync, en.SHA256)
	} else {
		_, err = w.Commit(meta, store.OriginSync, en.SHA256)
	}
	switch {
	case errors.Is(err, store.ErrKeyHeld):
		p.res.Skipped++
		return "", false
	case errors.Is(err, store.ErrIntegrity):
		return p.entryFailed(en, codeIntegrityFailed)
	case err != nil:
		p.s.log.Debug("mirror: sync commit failed", "source", p.pair.source, "error", mirror.PathFree(err))
		return codeIOFailed, true
	}
	p.res.Pulled++
	p.res.PulledBytes += en.Size
	return "", false
}

// syncMeta is the stored meta of a pulled artifact: its content type when
// the peer stated one of 1..maxSyncContentType printable ASCII bytes, else
// none.
func syncMeta(ct string) map[string]string {
	if ct == "" || len(ct) > maxSyncContentType || strings.ContainsFunc(ct, func(r rune) bool { return r < 0x20 || r > 0x7e }) {
		return nil
	}
	return map[string]string{mirror.MetaContentType: ct}
}
