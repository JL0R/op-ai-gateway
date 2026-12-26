// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areasync

import (
	"context"
	"errors"
	"io"
	"op-ai-server-agent/internal/areaclient"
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
	Close() error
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
	if w, err := newWatcher(c.work, c.skipDir); err == nil {
		defer w.Close()
		events = w.Events()
	}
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
