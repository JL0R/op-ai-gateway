// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package websearch

import (
	"context"
	"sync"
	"time"
)

// The DuckDuckGo self-throttle, shared by every instance of the gateway: one
// search per 2 s and 20 per minute, a wait of up to 10 s, and a 10 minute
// back-off after a block.
const (
	ddgMinSpacing   = 2 * time.Second
	ddgPerMinute    = 20
	ddgMaxWait      = 10 * time.Second
	ddgBlockBackoff = 10 * time.Minute
)

// ddgGate admits DuckDuckGo searches. Time and sleeping are injectable.
type ddgGate struct {
	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) error

	mu           sync.Mutex
	next         time.Time   // earliest start of the next search
	starts       []time.Time // admitted start times, oldest first
	blockedUntil time.Time
	lastBlock    time.Time
}

// defaultGate is the one gate of the process.
var defaultGate = newGate(time.Now, sleepCtx)

func newGate(now func() time.Time, sleep func(context.Context, time.Duration) error) *ddgGate {
	return &ddgGate{now: now, sleep: sleep}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// DuckDuckGoLastBlock is when DuckDuckGo last blocked this gateway; the zero
// time when it has not.
func DuckDuckGoLastBlock() time.Time { return defaultGate.lastBlocked() }

func (g *ddgGate) lastBlocked() time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.lastBlock
}

// wait reserves the next free slot and sleeps until it. During the back-off it
// fails fast with ErrProviderBlocked; a slot more than 10 s away is
// ErrProviderRateLimited and reserves nothing.
func (g *ddgGate) wait(ctx context.Context) error {
	g.mu.Lock()
	now := g.now()
	if now.Before(g.blockedUntil) {
		g.mu.Unlock()
		return ErrProviderBlocked
	}
	at := now
	if g.next.After(at) {
		at = g.next
	}
	// Forget starts a minute old: they no longer count against the window.
	i := 0
	for i < len(g.starts) && !g.starts[i].Add(time.Minute).After(at) {
		i++
	}
	g.starts = g.starts[i:]
	if len(g.starts) >= ddgPerMinute {
		if free := g.starts[len(g.starts)-ddgPerMinute].Add(time.Minute); free.After(at) {
			at = free
		}
	}
	if at.Sub(now) > ddgMaxWait {
		g.mu.Unlock()
		return ErrProviderRateLimited
	}
	g.next = at.Add(ddgMinSpacing)
	g.starts = append(g.starts, at)
	d := at.Sub(now)
	g.mu.Unlock()
	if d <= 0 {
		return nil
	}
	return g.sleep(ctx, d)
}

// blocked records a block: calls fail fast for the next 10 minutes.
func (g *ddgGate) blocked() {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	g.lastBlock = now
	g.blockedUntil = now.Add(ddgBlockBackoff)
}
