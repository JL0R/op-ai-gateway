// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"sync"
	"time"
)

// rateWindow is the span the per-minute limit counts calls over.
const rateWindow = time.Minute

// rateKey is one rate-limit window: a server instance and a principal.
type rateKey struct {
	server    string
	principal string
}

// rateLimiter is a sliding-window limiter per server instance and principal:
// it keeps the times of the calls admitted in the last minute (at most the
// limit, 600 by the settings' range) and admits a call while fewer than the
// limit are in the window. Windows idle for a full minute are swept.
type rateLimiter struct {
	now       func() time.Time
	mu        sync.Mutex
	windows   map[rateKey][]time.Time
	lastSweep time.Time
}

func newRateLimiter(now func() time.Time) *rateLimiter {
	return &rateLimiter{now: now, windows: map[rateKey][]time.Time{}}
}

// allow admits one call of principal on server under perMinute, or refuses it
// with the time until the oldest admitted call leaves the window.
func (r *rateLimiter) allow(server, principal string, perMinute int) (bool, time.Duration) {
	now := r.now()
	cutoff := now.Add(-rateWindow)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sweep(now, cutoff)
	key := rateKey{server: server, principal: principal}
	times := r.windows[key]
	i := 0
	for i < len(times) && !times[i].After(cutoff) {
		i++
	}
	times = times[i:]
	if len(times) >= perMinute {
		r.windows[key] = times
		retry := times[0].Add(rateWindow).Sub(now)
		if retry <= 0 {
			retry = time.Second
		}
		return false, retry
	}
	r.windows[key] = append(times, now)
	return true, 0
}

// sweep drops windows whose newest call left the window, at most once a
// minute, so idle principals do not accumulate.
func (r *rateLimiter) sweep(now, cutoff time.Time) {
	if now.Sub(r.lastSweep) < rateWindow {
		return
	}
	r.lastSweep = now
	for k, times := range r.windows {
		if len(times) == 0 || !times[len(times)-1].After(cutoff) {
			delete(r.windows, k)
		}
	}
}
