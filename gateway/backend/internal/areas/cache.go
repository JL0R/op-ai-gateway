// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areas

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"op-ai-gateway/internal/areacrypt"
	"sync"
	"time"
)

// --- chunk cache ---

// chunkCache is an LRU of opened chunks bounded by their plaintext bytes.
// Its slices are shared and never modified.
type chunkCache struct {
	mu    sync.Mutex
	max   int64
	size  int64
	ll    *list.List
	items map[string]*list.Element
}

type chunkItem struct {
	key  string
	data []byte
}

func newChunkCache(maxBytes int64) *chunkCache {
	return &chunkCache{max: maxBytes, ll: list.New(), items: map[string]*list.Element{}}
}

func (c *chunkCache) get(key string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return nil, false
	}
	c.ll.MoveToFront(el)
	return el.Value.(*chunkItem).data, true
}

func (c *chunkCache) add(key string, data []byte) {
	n := int64(len(data))
	c.mu.Lock()
	defer c.mu.Unlock()
	if n > c.max {
		return
	}
	if el, ok := c.items[key]; ok {
		c.ll.MoveToFront(el)
		return
	}
	c.items[key] = c.ll.PushFront(&chunkItem{key: key, data: data})
	c.size += n
	for c.size > c.max {
		el := c.ll.Back()
		it := el.Value.(*chunkItem)
		c.ll.Remove(el)
		delete(c.items, it.key)
		c.size -= int64(len(it.data))
	}
}

// --- tree cache ---

// areaState is one cached area: its target and keys, its tree and the
// subscription that keeps the tree current. It holds no permission: whether
// a caller may write is decided per operation from that call's Access. A
// tree that cannot be brought forward (the journal was compacted past it, a
// record does not apply, or the server's head fell below it) is dropped,
// and readers wait for the reload from the newest checkpoint rather than
// see a stale or partial tree.
type areaState struct {
	id     string
	target Target
	keys   *areacrypt.Keys
	tp     *transport
	now    func() time.Time

	// loadGate serializes loads (a one-slot semaphore, so a waiter can
	// give up when its own ctx ends).
	loadGate chan struct{}
	// refreshGate serializes refreshes the same way, so a burst of reads of
	// a stale tree sends one journal read, not one each.
	refreshGate chan struct{}
	// wake (one slot) ends the subscription's backoff early: AwaitArea
	// pokes it once the storage server serves an area it refused before.
	wake chan struct{}

	mu sync.Mutex // guards tree, heard, used and the refresh counters
	// refreshStarts counts the refreshes started and refreshEnds those that
	// ended on their own (not by their caller's ctx). doneStart and doneErr
	// are the number and the outcome of the latest of those: a waiter takes
	// its outcome instead of running another refresh against a server that
	// just failed (see refreshGated).
	refreshStarts, refreshEnds, doneStart uint64
	doneErr                               error
	tree                                  *tree // nil until loaded and after it was dropped
	// heard is when the tree was last known to be at the journal head: it
	// was loaded or refreshed, or the subscription delivered a record or a
	// heartbeat.
	heard  time.Time
	used   time.Time
	cancel context.CancelFunc
}

// maxLoadAttempts bounds the reloads of one load that keep losing a race
// with compaction.
const maxLoadAttempts = 3

// staleAfter is how long a tree is served after it was last known current
// (the storage server's heartbeat comes every 15 s). Past it a read first
// brings the tree to the head, and fails when it cannot.
const staleAfter = 45 * time.Second

// area resolves areaID and returns its cached state, creating it (and its
// subscription) on first use. A write on a read-only access is refused
// before any request.
func (c *Client) area(ctx context.Context, areaID string, write bool) (*areaState, error) {
	acc, err := c.resolve(ctx, areaID)
	if err != nil {
		return nil, err
	}
	if write && !acc.Writable {
		return nil, ErrReadOnly
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, fmt.Errorf("%w: client closed", ErrUnavailable)
	}
	st := c.states[areaID]
	if st != nil && st.target != acc.Target {
		c.dropLocked(st)
		st = nil
	}
	if st == nil {
		if len(c.states) >= c.o.MaxCachedTrees {
			c.evictOldestLocked()
		}
		st = c.startArea(acc)
		c.states[areaID] = st
	}
	st.mu.Lock()
	st.used = now
	st.mu.Unlock()
	return st, nil
}

// resolve returns the caller's access to areaID, refusing an incomplete
// one.
func (c *Client) resolve(ctx context.Context, areaID string) (Access, error) {
	acc, err := c.o.Resolve(ctx, areaID)
	if err != nil {
		return Access{}, err
	}
	if acc.Keys == nil || acc.AreaID != areaID || acc.Keys.AreaID != areaID {
		return Access{}, fmt.Errorf("%w: area access is incomplete", ErrUnavailable)
	}
	return acc, nil
}

func (c *Client) startArea(acc Access) *areaState {
	ctx, cancel := context.WithCancel(context.Background())
	st := &areaState{
		id: acc.AreaID, target: acc.Target, keys: acc.Keys, now: c.now,
		tp:       newTransport(acc, c.o.HTTP(acc.Target)),
		loadGate: make(chan struct{}, 1), refreshGate: make(chan struct{}, 1), wake: make(chan struct{}, 1),
		cancel: cancel,
	}
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		st.run(ctx)
	}()
	return st
}

// dropLocked removes st from the cache and stops its subscription. An
// operation still holding st finishes against it.
func (c *Client) dropLocked(st *areaState) {
	if c.states[st.id] == st {
		delete(c.states, st.id)
	}
	st.cancel()
}

func (c *Client) evictOldestLocked() {
	var oldest *areaState
	var at time.Time
	for _, st := range c.states {
		u := st.lastUsed()
		if oldest == nil || u.Before(at) {
			oldest, at = st, u
		}
	}
	if oldest != nil {
		c.dropLocked(oldest)
	}
}

// evictIdle drops every area unused for TreeIdle.
func (c *Client) evictIdle() {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, st := range c.states {
		if now.Sub(st.lastUsed()) > c.o.TreeIdle {
			c.dropLocked(st)
		}
	}
}

// cachedTrees returns the number of cached areas.
func (c *Client) cachedTrees() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.states)
}

func (c *Client) janitor() {
	defer c.wg.Done()
	every := min(c.o.TreeIdle/2, time.Minute)
	every = max(every, time.Second)
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-c.stop:
			return
		case <-tick.C:
			c.evictIdle()
		}
	}
}

func (st *areaState) lastUsed() time.Time {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.used
}

// markHeard records that the tree is current now.
func (st *areaState) markHeard() {
	st.mu.Lock()
	st.heard = st.now()
	st.mu.Unlock()
}

// stale reports a tree that was not known current for staleAfter.
func (st *areaState) stale() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.tree != nil && st.now().Sub(st.heard) > staleAfter
}

// viewCurrent is view for a read: a stale tree (the subscription has been
// silent for staleAfter) is first brought to the head; when that fails the
// read is refused as unavailable rather than answered from the stale tree.
func (st *areaState) viewCurrent(ctx context.Context, fn func(t *tree) error) error {
	if st.stale() {
		if err := st.refreshIfStale(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("%w: the area is out of date and could not be brought to the head: %w", ErrUnavailable, err)
		}
	}
	return st.view(ctx, fn)
}

// view runs fn on the area's current tree, loading it first if needed. fn
// runs under the state lock and must not block.
func (st *areaState) view(ctx context.Context, fn func(t *tree) error) error {
	for {
		if err := st.ensure(ctx); err != nil {
			return err
		}
		st.mu.Lock()
		if t := st.tree; t != nil {
			err := fn(t)
			st.mu.Unlock()
			return err
		}
		st.mu.Unlock()
	}
}

// ensure loads the tree unless one is current.
func (st *areaState) ensure(ctx context.Context) error {
	if st.current() != nil {
		return nil
	}
	select {
	case st.loadGate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-st.loadGate }()
	if st.current() != nil {
		return nil
	}
	t, err := st.load(ctx)
	if err != nil {
		return err
	}
	st.mu.Lock()
	st.tree, st.heard = t, st.now()
	st.mu.Unlock()
	return nil
}

func (st *areaState) current() *tree {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.tree
}

// drop discards t if it is still the current tree.
func (st *areaState) drop(t *tree) {
	st.mu.Lock()
	if st.tree == t {
		st.tree = nil
	}
	st.mu.Unlock()
}

// load builds the tree from the newest checkpoint plus the journal after
// it. A journal truncated meanwhile restarts the load from the then newest
// checkpoint.
func (st *areaState) load(ctx context.Context) (*tree, error) {
	for range maxLoadAttempts {
		t := newTree()
		seq, sealed, err := st.tp.latestCheckpoint(ctx)
		switch {
		case errors.Is(err, errNoCheckpoint):
		case err != nil:
			return nil, err
		default:
			if t, err = openCheckpoint(st.keys, seq, sealed); err != nil {
				return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
			}
		}
		err = st.readInto(ctx, t)
		if errors.Is(err, errTruncated) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return t, nil
	}
	return nil, fmt.Errorf("%w: journal keeps moving past the checkpoint", ErrUnavailable)
}

// readInto applies the journal after t.seq up to the head. A head below
// t.seq (a checkpoint ahead of the journal) is a server that cannot be
// served.
func (st *areaState) readInto(ctx context.Context, t *tree) error {
	for {
		page, err := st.tp.readJournal(ctx, t.seq+1)
		if err != nil {
			return err
		}
		if page.HeadSeq < t.seq {
			return fmt.Errorf("%w: the area's checkpoint is ahead of its journal", ErrUnavailable)
		}
		for i := range page.Records {
			if err := t.apply(st.keys, &page.Records[i]); err != nil {
				return fmt.Errorf("%w: %w", ErrUnavailable, err)
			}
		}
		if len(page.Records) == 0 || t.seq >= page.HeadSeq {
			return nil
		}
	}
}

// applyLive applies a record to the current tree. A record the tree already
// holds is skipped; one that does not follow it is errGap; one that fails
// drops the tree.
func (st *areaState) applyLive(rec *wireRecord) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	t := st.tree
	if t == nil {
		return errGap
	}
	if rec.Seq <= t.seq {
		return nil
	}
	if rec.Seq != t.seq+1 {
		return errGap
	}
	if err := t.apply(st.keys, rec); err != nil {
		st.tree = nil
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return nil
}

// refreshIfStale is refresh for a read that found the tree stale. A read
// has no write to cover, so it takes the outcome of any refresh that ended
// while it waited, the one already running included.
func (st *areaState) refreshIfStale(ctx context.Context) error {
	return st.refreshGated(ctx, true)
}

// refresh brings the tree to the journal head now, without waiting for the
// subscription. A tree the journal was compacted past, or one ahead of the
// server's head (the area directory was restored from a backup or
// replaced), is dropped and reloaded from the newest checkpoint.
//
// Refreshes of one area run one at a time. A caller that queued before a
// refresh started takes that refresh's outcome, failure included, instead
// of running its own, so a stalled server costs it at most two refreshes.
// The exception is a refresh ended by its own caller's context: its outcome
// says nothing about the server and is not shared, so the next caller runs
// its own. A refresh already running when the caller queued is not taken:
// it may have read the journal before the caller's append, which a later
// one covers.
func (st *areaState) refresh(ctx context.Context) error {
	return st.refreshGated(ctx, false)
}

func (st *areaState) refreshGated(ctx context.Context, read bool) error {
	st.mu.Lock()
	startTicket, endTicket := st.refreshStarts, st.refreshEnds
	st.mu.Unlock()
	select {
	case st.refreshGate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-st.refreshGate }()
	if read && !st.stale() {
		// Fresh again (a refresh or a heartbeat while it waited): a shared
		// failure no longer applies to this read.
		return nil
	}
	st.mu.Lock()
	if (read && st.refreshEnds > endTicket) || (!read && st.doneStart > startTicket) {
		err := st.doneErr
		st.mu.Unlock()
		return err
	}
	st.refreshStarts++
	n := st.refreshStarts
	st.mu.Unlock()
	err := st.refreshLocked(ctx)
	if err == nil || ctx.Err() == nil {
		st.mu.Lock()
		st.refreshEnds++
		st.doneStart, st.doneErr = n, err
		st.mu.Unlock()
	}
	return err
}

// refreshLocked is refresh with the refresh gate held.
func (st *areaState) refreshLocked(ctx context.Context) error {
	for {
		t := st.current()
		if t == nil {
			return st.ensure(ctx) // a load reads up to the head
		}
		st.mu.Lock()
		from := t.seq + 1
		st.mu.Unlock()
		page, err := st.tp.readJournal(ctx, from)
		if errors.Is(err, errTruncated) {
			st.drop(t)
			continue
		}
		if err != nil {
			return err
		}
		if page.HeadSeq < from-1 {
			// Logged with the area id only: never a path.
			slog.Warn("file area tree is ahead of its storage server; reloading", "component", "areas", "area_id", st.id)
			st.drop(t)
			continue
		}
		if err := st.applyPage(page.Records); err != nil {
			return err
		}
		if len(page.Records) == 0 || st.reached(page.HeadSeq) {
			st.markHeard()
			return nil
		}
	}
}

// applyPage applies a page of journal records to the current tree; a gap
// (the tree was replaced or moved ahead) is not an error.
func (st *areaState) applyPage(recs []wireRecord) error {
	for i := range recs {
		if err := st.applyLive(&recs[i]); err != nil && !errors.Is(err, errGap) {
			return err
		}
	}
	return nil
}

// reached reports whether a tree is current and has reached seq.
func (st *areaState) reached(seq uint64) bool {
	cur := st.current()
	if cur == nil {
		return false
	}
	st.mu.Lock()
	done := cur.seq >= seq
	st.mu.Unlock()
	return done
}

// run is the area's subscription: it keeps the tree loaded and applies
// every new record as the journal stream delivers it, until ctx ends. Each
// (re)connect first brings the tree to the head with a journal read, which
// also checks the server's head against the tree.
func (st *areaState) run(ctx context.Context) {
	const minBackoff, maxBackoff = time.Second, 30 * time.Second
	backoff := minBackoff
	// pause sleeps the backoff and doubles it; a wake ends the sleep at once
	// and starts the backoff over.
	pause := func() bool {
		woken, ok := st.sleepOrWake(ctx, backoff)
		if woken {
			backoff = minBackoff
		} else {
			backoff = min(backoff*2, maxBackoff)
		}
		return ok
	}
	for ctx.Err() == nil {
		if err := st.refresh(ctx); err != nil {
			if !pause() {
				return
			}
			continue
		}
		t := st.current()
		if t == nil {
			continue
		}
		st.mu.Lock()
		from := t.seq + 1
		st.mu.Unlock()
		got := false
		err := st.tp.stream(ctx, from, func(rec *wireRecord) error {
			got = true
			return st.applyLive(rec)
		}, st.markHeard)
		switch {
		case ctx.Err() != nil:
			return
		case errors.Is(err, errTruncated):
			st.drop(t) // the journal moved past this tree: reload
			backoff = minBackoff
			continue
		case errors.Is(err, errGap):
			continue // the tree was replaced or moved ahead; restart from it
		}
		if got {
			backoff = minBackoff
		}
		if !pause() {
			return
		}
	}
}

// sleepOrWake sleeps d, or until a poke of the wake channel (woken) or the
// end of ctx (not ok).
func (st *areaState) sleepOrWake(ctx context.Context, d time.Duration) (woken, ok bool) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false, false
	case <-st.wake:
		return true, true
	case <-t.C:
		return false, true
	}
}

// poke wakes the subscription out of its backoff; a poke while one is
// pending is dropped.
func (st *areaState) poke() {
	select {
	case st.wake <- struct{}{}:
	default:
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// awaitMaxPause caps the pause between AwaitArea's attempts.
const awaitMaxPause = time.Second

// AwaitArea waits until the storage server serves areaID, for an area that
// was just created: its storage agent learns the grant only once it fetched
// the transfer document again, and until then answers 401. It loads the
// tree (the load the first operation would do, so a success leaves it
// cached) and retries only that 401, with pauses from AwaitPause doubling up
// to a second; no retry starts once AwaitBudget has passed, and the last
// error (files.storage_unavailable) is returned. AwaitBudget bounds the
// retries, not the whole call: an attempt may still wait for the load gate
// or a slow answer. Any other failure is returned at once, and the end of
// ctx ends the wait. A load that succeeds after a refusal wakes the area's
// subscription, which was refused too and would otherwise sit out its
// backoff before it follows the journal.
func (c *Client) AwaitArea(ctx context.Context, areaID string) error {
	st, err := c.area(ctx, areaID, false)
	if err != nil {
		return err
	}
	start, pause, refused := time.Now(), c.o.AwaitPause, false
	for {
		err := st.ensure(ctx)
		if err == nil && refused {
			// The subscription was refused like this load and sits in its
			// backoff: start it now.
			st.poke()
		}
		if err == nil || !ungranted(err) {
			return err
		}
		refused = true
		left := c.o.AwaitBudget - time.Since(start)
		if left <= 0 {
			return err
		}
		if !sleepCtx(ctx, min(pause, left)) {
			return ctx.Err()
		}
		pause = min(pause*2, awaitMaxPause)
	}
}

// ungranted reports the storage server's 401: it does not (yet) hold a
// grant of the area for the key.
func ungranted(err error) bool {
	var se *storageError
	return errors.As(err, &se) && se.status == http.StatusUnauthorized
}
