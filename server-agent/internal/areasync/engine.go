// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areasync

import (
	"context"
	"errors"
	"io"
	"op-ai-server-agent/internal/areaclient"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

// Timing of the modes.
const (
	// debounceDelay is the quiet time after the last local change before a
	// live copy pushes, so a burst of writes becomes one append.
	debounceDelay = 200 * time.Millisecond
	// defaultInterval is the interval mode's period without IntervalSeconds.
	defaultInterval = 30 * time.Second
)

// minBackoff and maxBackoff bound the wait before the journal subscription
// reconnects. Variables only so tests can shorten them.
var (
	minBackoff = time.Second
	maxBackoff = 30 * time.Second
)

// catchUpKicks decides when follow asks the run for a push after a
// successful pull: always right after a pause; otherwise only for local
// changes still waiting, and for the same number of them at most once per
// maxBackoff. A change that cannot be pushed is so not retried at the rate
// of clean reconnects (whose backoff restarts at minBackoff).
type catchUpKicks struct {
	pending int
	at      time.Time
}

func (k *catchUpKicks) due(now time.Time, wasPaused bool, pending int) bool {
	switch {
	case wasPaused:
	case pending <= 0:
		// The queue emptied: a change that comes later is a new one, not
		// the same unpushable one, and kicks at once.
		k.pending = 0
		return false
	case pending == k.pending && now.Sub(k.at) < maxBackoff:
		return false
	}
	k.pending, k.at = pending, now
	return true
}

// rescanEvery is the live mode's safety-net rescan.
var rescanEvery = 60 * time.Second

// watcher reports that something in the working tree changed. Events is
// nil where there is no watcher (the copy then relies on rescans).
type watcher interface {
	Events() <-chan struct{}
	// Drain returns the names (slash-separated, relative to the working
	// tree) the events since the last call concerned, and whether some
	// event named nothing.
	Drain() (names []string, other bool)
	// Limited is the number of directories the kernel refused a watch for.
	Limited() int
	Close() error
}

// watcherFactory creates the live mode's watcher; tests swap it.
var watcherFactory = newWatcher

// appliedWindow is how long after a remote apply the events for the names
// it placed or removed are checked against what the apply left (see
// appliedChanged) instead of arming a push at once.
const appliedWindow = 500 * time.Millisecond

// selfApplied is the set of names a remote apply is placing or removing. The
// watcher's events for exactly those names are probably the apply's own doing
// and do not arm a push by themselves; they are verified, not assumed: the
// engine compares the names with the index (appliedChanged), so a local
// edit of an applied name still arms the push.
type selfApplied struct {
	mu     sync.Mutex
	names  map[string]struct{}
	active int
	until  time.Time
}

// begin records names (before the apply touches them, so no event can
// precede them); the returned func ends the apply.
func (s *selfApplied) begin(names []string) (end func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == 0 && time.Now().After(s.until) {
		clear(s.names) // the previous apply's window is over
	}
	if s.names == nil {
		s.names = map[string]struct{}{}
	}
	s.active++
	for _, n := range names {
		s.names[n] = struct{}{}
	}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.active--
		s.until = time.Now().Add(appliedWindow)
	}
}

// only reports whether every one of names is the apply's own (none is
// trivially so: nothing new happened).
func (s *selfApplied) only(names []string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == 0 && time.Now().After(s.until) {
		return len(names) == 0
	}
	for _, n := range names {
		if _, ok := s.names[n]; !ok {
			return false
		}
	}
	return true
}

// appliedChanged reports whether any of the suppressed names no longer is
// what the apply left: a local edit within the window. The names are
// compared with the index base like a scan does; a directory is fine
// whatever its base (its content has its own names), and a name that is
// gone is fine when the index has no entry for it.
func (c *Copy) appliedChanged(names []string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	for _, name := range names {
		if c.appliedNameChangedLocked(name) {
			return true
		}
	}
	return false
}

// appliedNameChangedLocked is appliedChanged for one name, with c.mu held.
func (c *Copy) appliedNameChangedLocked(name string) bool {
	p := "/" + name
	l, blocked, err := c.localAt(p)
	if err != nil || blocked {
		return true
	}
	b, hasBase := c.index[p]
	switch {
	case l != nil && l.Type == areaclient.TypeDir && (!hasBase || b.Type == areaclient.TypeDir):
		return false
	case !hasBase:
		return l != nil
	}
	return c.localChanged(l, &b)
}

// appliedNames are the working-tree names (slash-separated) applying paths
// touches: the paths and the directories above them it may create.
func appliedNames(paths []string) []string {
	var out []string
	for _, p := range paths {
		for _, q := range append(ancestors(p), p) {
			if rel, ok := hostRel(q); ok {
				out = append(out, filepath.ToSlash(rel))
			}
		}
	}
	return out
}

// Run syncs the copy in its mode until ctx ends or Close is called:
//   - live follows the journal subscription, applying remote records as they
//     come, and pushes 200 ms after local changes settle (inotify on Linux),
//     plus a rescan every 60 s;
//   - interval pushes and pulls every IntervalSeconds (default 30 s);
//   - start_end pulls once and leaves the push to Close;
//   - auto measures the round-trip time to the direct target and runs live
//     or interval accordingly, re-measuring every 5 minutes (see auto.go).
//
// Problems show in State; Run itself keeps going. A second Run while one is
// running returns at once.
func (c *Copy) Run(ctx context.Context) {
	c.smu.Lock()
	if c.stopped || c.running {
		c.smu.Unlock()
		return // closed, or already running: one Run at a time
	}
	c.running = true
	c.runs.Add(1)
	c.smu.Unlock()
	defer func() {
		c.smu.Lock()
		c.running = false
		c.smu.Unlock()
		c.runs.Done()
	}()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-c.stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	switch c.spec.Mode {
	case ModeAuto:
		c.runAuto(ctx)
	case ModeStartEnd:
		c.runStartEnd(ctx)
	case ModeLive:
		c.runLive(ctx)
	default:
		c.runInterval(ctx)
	}
}

// runStartEnd pulls once (retrying every interval while no target answers)
// and then idles: the push is Close's. A caller that pulls itself right
// after Open need not call Run at all.
func (c *Copy) runStartEnd(ctx context.Context) {
	for ctx.Err() == nil {
		if c.Pull(ctx) == nil {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(defaultInterval):
		}
	}
	<-ctx.Done()
}

func (c *Copy) runInterval(ctx context.Context) {
	every := time.Duration(c.spec.IntervalSeconds) * time.Second
	if every <= 0 {
		every = defaultInterval
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		c.syncOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// syncOnce pushes, then pulls; problems are in State.
func (c *Copy) syncOnce(ctx context.Context) {
	_, _ = c.Push(ctx)
	_ = c.Pull(ctx)
}

func (c *Copy) runLive(ctx context.Context) {
	var events <-chan struct{}
	var w watcher
	if nw, err := watcherFactory(c.work, c.skipDir); err == nil {
		w = nw
		defer w.Close()
		events = w.Events()
		f := w.Limited
		c.watchCount.Store(&f)
	} else if runtime.GOOS == "linux" {
		c.watchAbsent.Store(true) // the rescans are all there is
	}
	defer func() {
		c.watchAbsent.Store(false)
		c.watchCount.Store(nil)
	}()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.follow(ctx)
	}()
	defer wg.Wait()
	c.syncOnce(ctx)
	rescan := time.NewTicker(rescanEvery)
	defer rescan.Stop()
	debounce := time.NewTimer(debounceDelay)
	debounce.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-events:
			if names, other := w.Drain(); !other && c.self.only(names) && !c.appliedChanged(names) {
				continue // the apply of a remote record, not a local change
			}
			debounce.Reset(debounceDelay)
		case <-debounce.C:
			_, _ = c.Push(ctx)
		case <-rescan.C:
			_, _ = c.Push(ctx)
		case <-c.kick:
			_, _ = c.Push(ctx)
		}
	}
}

// skipDir tells the watcher which directories (slash-separated, relative to
// the working tree) it need not watch: ignored ones.
func (c *Copy) skipDir(rel string) bool {
	return c.ign.Load().ignored("/"+rel, true)
}

// follow keeps the journal subscription of a live copy: it catches up with
// a pull, then applies every record the stream brings. A stream that ends
// or fails reconnects after a backoff (1 s doubling to 30 s); one compacted
// past the copy reloads the tree on the next pull.
func (c *Copy) follow(ctx context.Context) {
	backoff := minBackoff
	var kicks catchUpKicks
	for ctx.Err() == nil {
		wasPaused := c.State().Paused
		if err := c.Pull(ctx); err == nil {
			if kicks.due(time.Now(), wasPaused, c.State().PendingLocal) {
				// Back after a pause: push what piled up locally. The
				// pause may also have been the run's own failed push
				// that raced this pull (wasPaused read before it), so
				// local changes still waiting count too.
				select {
				case c.kick <- struct{}{}:
				default:
				}
			}
			got := false
			err = c.do(ctx, func(cl *areaclient.Client) error {
				return cl.Stream(ctx, c.treeSeq()+1, func(rec areaclient.Record) error {
					got = true
					return c.onRecord(ctx, rec)
				})
			})
			if got || errors.Is(err, io.EOF) {
				backoff = minBackoff
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, maxBackoff)
	}
}
