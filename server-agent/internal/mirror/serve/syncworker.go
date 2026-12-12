// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package serve

import (
	"context"
	"math/rand/v2"
	"op-ai-server-agent/internal/transfer"
	"sort"
	"time"
)

// maxSyncPairs bounds the (source, peer) pairs the worker schedules (as
// transfer.MaxSyncResults bounds their report).
const maxSyncPairs = 64

// maxPullCuts: a key whose pull was cut in so many passes of a pair in a
// row is counted failed by the next pass, which moves on past it.
const maxPullCuts = 3

// syncState is one scheduled pair (guarded by Service.mu).
type syncState struct {
	pair    syncPair
	order   int                // position in the document (source order, then peer order)
	due     time.Time          // when its next pass starts
	cursor  string             // where its next pass continues ("" = the start)
	cancel  context.CancelFunc // set while its pass runs
	result  *transfer.MirrorSyncResult
	endedAt time.Time
	// cutKey is the key the pair's latest passes were cut on, cuts how many
	// passes in a row.
	cutKey string
	cuts   int
}

// syncRun is a pass the worker starts.
type syncRun struct {
	st     *syncState
	ctx    context.Context
	cancel context.CancelFunc
	start  passStart
}

// desiredSyncPairs lists the pairs m asks for: per served source with sync
// on in m (the first spec of a name, as buildConfigLocked takes it), each
// sync peer with a server id, a host and a port in 1..65535, once per
// server id, in document order; at most maxSyncPairs, dropped counting the
// rest.
func desiredSyncPairs(m transfer.MirrorServeSection, c *config) (pairs []syncPair, dropped int) {
	seen := map[string]bool{}
	for _, spec := range m.Sources {
		if seen[spec.Name] {
			continue
		}
		seen[spec.Name] = true
		if !c.syncOn[spec.Name] {
			continue
		}
		for _, p := range sourcePeers(spec) {
			if len(pairs) == maxSyncPairs {
				dropped++
				continue
			}
			pairs = append(pairs, syncPair{source: spec.Name, peer: p})
		}
	}
	return pairs, dropped
}

// sourcePeers are spec's usable sync peers, the first of each server id.
func sourcePeers(spec transfer.MirrorSourceSpec) []transfer.MirrorEndpoint {
	var out []transfer.MirrorEndpoint
	seen := map[string]bool{}
	for _, p := range spec.SyncPeers {
		if p.ServerID == "" || p.Host == "" || p.Port < 1 || p.Port > 65535 || seen[p.ServerID] {
			continue
		}
		seen[p.ServerID] = true
		out = append(out, p)
	}
	return out
}

// jitter draws from [0, d).
func jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	return rand.N(d)
}

// applySyncLocked adopts the pairs of m (served as c): a new pair, or one
// whose endpoint changed, is due after the initial delay and its jitter
// with an empty cursor (a running pass of it cancelled); a pair that left
// is cancelled and forgotten with its result; unchanged pairs keep their
// schedule. It wakes the worker. Called by Apply with s.mu held, after
// s.cfg.Store(c).
func (s *Service) applySyncLocked(m transfer.MirrorServeSection, c *config) {
	pairs, dropped := desiredSyncPairs(m, c)
	if dropped > 0 {
		s.log.Warn("mirror: sync pairs over the cap not scheduled", "max", maxSyncPairs, "dropped", dropped)
	}
	now := s.opts.Now()
	want := make(map[string]bool, len(pairs))
	for i, p := range pairs {
		id := p.id()
		want[id] = true
		if st := s.syncs[id]; st != nil && st.pair.peer == p.peer {
			st.order = i
			continue
		}
		s.dropSyncLocked(id)
		s.syncs[id] = &syncState{pair: p, order: i, due: now.Add(s.opts.sync.initialDelay + jitter(s.opts.sync.initialJitter))}
	}
	for id := range s.syncs {
		if !want[id] {
			s.dropSyncLocked(id)
		}
	}
	select {
	case s.syncWake <- struct{}{}:
	default:
	}
}

// dropSyncLocked cancels the pass of pair id, if one runs, and forgets the
// pair.
func (s *Service) dropSyncLocked(id string) {
	if st := s.syncs[id]; st != nil {
		if st.cancel != nil {
			st.cancel()
		}
		delete(s.syncs, id)
	}
}

// runSyncWorker runs the passes, one at a time: the earliest due pair
// first (ties by document order). Between passes it waits for the next due
// time, a wake from Apply or the service's end. Started by New.
func (s *Service) runSyncWorker() {
	for {
		run, wait, ok := s.takeDueSync()
		switch {
		case !ok:
			return
		case run != nil:
			s.runSync(run)
		case !s.waitSync(wait):
			return
		}
	}
}

// takeDueSync starts the earliest pair's pass when it is due, or returns how
// long until it is (-1: no pair). ok is false once the service closes.
func (s *Service) takeDueSync() (run *syncRun, wait time.Duration, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return nil, 0, false
	}
	st := s.earliestSyncLocked()
	if st == nil {
		return nil, -1, true
	}
	now := s.opts.Now()
	if wait := st.due.Sub(now); wait > 0 {
		return nil, wait, true
	}
	ctx, cancel := context.WithCancel(s.ctx)
	st.cancel = cancel
	st.result = &transfer.MirrorSyncResult{Source: st.pair.source, PeerServerID: st.pair.peer.ServerID, State: stateRunning, StartedAt: now}
	start := passStart{cursor: st.cursor}
	if st.cuts >= maxPullCuts {
		start.skip = st.cutKey
	}
	return &syncRun{st: st, ctx: ctx, cancel: cancel, start: start}, 0, true
}

func (s *Service) earliestSyncLocked() *syncState {
	var best *syncState
	for _, st := range s.syncs {
		if best == nil || st.due.Before(best.due) || (st.due.Equal(best.due) && st.order < best.order) {
			best = st
		}
	}
	return best
}

// waitSync waits wait (< 0: until woken) or for a wake; false once the
// service closes.
func (s *Service) waitSync(wait time.Duration) bool {
	var due <-chan time.Time
	if wait >= 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		due = t.C
	}
	select {
	case <-s.ctx.Done():
		return false
	case <-s.syncWake:
	case <-due:
	}
	return true
}

// runSync runs r's pass. Its progress and end are kept only while its state
// is still the scheduled one (the pair neither left nor changed its
// endpoint) and the service runs.
func (s *Service) runSync(r *syncRun) {
	defer r.cancel()
	st := r.st
	id := st.pair.id()
	end := s.runSyncPass(r.ctx, st.pair, r.start, func(res transfer.MirrorSyncResult) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.syncs[id] == st {
			st.result = &res
		}
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.syncs[id] != st || r.ctx.Err() != nil {
		return
	}
	s.endSyncLocked(st, end)
}

// endSyncLocked records a pass's end and schedules the next: a partial pass
// continues from its cursor after partialDelay; a done or failed one after
// the interval and its jitter, from the cursor the pass returned ("" but
// for a failure-cap end, which goes on past the failing keys). Durations are
// Options.Now differences (time.Now's monotonic reading: a wall-clock jump
// neither starts nor stalls a pass).
func (s *Service) endSyncLocked(st *syncState, end passEnd) {
	now := s.opts.Now()
	t := s.opts.sync
	st.cancel = nil
	st.result, st.endedAt, st.cursor = &end.res, now, end.cursor
	st.noteCut(end.cut)
	if end.res.State == statePartial {
		st.due = now.Add(t.partialDelay)
	} else {
		st.due = now.Add(t.interval + jitter(t.intervalJitter))
	}
}

// noteCut counts the passes in a row cut on the same key. After a pass that
// skipped the key (cuts at maxPullCuts) the count starts over.
func (st *syncState) noteCut(cut string) {
	switch {
	case cut == "":
		st.cutKey, st.cuts = "", 0
	case cut == st.cutKey && st.cuts < maxPullCuts:
		st.cuts++
	default:
		st.cutKey, st.cuts = cut, 1
	}
}

// syncReportLocked is the sync part of the report: each pair's result while
// its pass runs or within reportLinger of its end, in document order, at
// most transfer.MaxSyncResults. Called with s.mu held.
func (s *Service) syncReportLocked(now time.Time) []transfer.MirrorSyncResult {
	var states []*syncState
	for _, st := range s.syncs {
		if st.result != nil && (st.cancel != nil || now.Sub(st.endedAt) < s.opts.sync.reportLinger) {
			states = append(states, st)
		}
	}
	sort.Slice(states, func(i, j int) bool { return states[i].order < states[j].order })
	if len(states) > transfer.MaxSyncResults {
		states = states[:transfer.MaxSyncResults]
	}
	var out []transfer.MirrorSyncResult
	for _, st := range states {
		out = append(out, *st.result)
	}
	return out
}
