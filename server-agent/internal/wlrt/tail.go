// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"context"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// The stderr tail of an agent instance. An instance is removed the moment its
// process ends, and its log ring goes with it, so the gateway could never say
// why a relay died. The runtime therefore keeps the last stderrTailBytes of
// the instance's (already masked) stderr for tailRetention after removal, and
// serves it to GET /c/<id>/u/<key>/last-stderr.
const (
	stderrTailBytes  = 4 << 10
	tailRetention    = 60 * time.Second
	maxRetainedTails = 256
)

// retainedTail is one removed instance's tail.
type retainedTail struct {
	text      string
	truncated bool
	until     time.Time
}

// stderrTailLocked builds l's tail: the stderr entries of the ring, the last
// stderrTailBytes of them, cut on a rune boundary. truncated says that older
// output exists that the tail does not hold. h.mu is held.
func stderrTailLocked(l *clog) (text string, truncated bool) {
	items := l.ring.items()
	total, first := 0, len(items)
	for i := len(items) - 1; i >= 0 && total <= stderrTailBytes; i-- {
		if items[i].Stream != streamStderr {
			continue
		}
		total += len(items[i].Text)
		first = i
	}
	var sb strings.Builder
	for _, e := range items[first:] {
		if e.Stream == streamStderr {
			sb.WriteString(e.Text)
		}
	}
	text = sb.String()
	truncated = l.ringDropped > 0
	if len(text) > stderrTailBytes {
		start := len(text) - stderrTailBytes
		for start < len(text) && !utf8.RuneStart(text[start]) {
			start++
		}
		text, truncated = text[start:], true
	}
	return text, truncated
}

// retainLocked stores id's tail, drops its log, and keeps the retained set
// within bounds: expired tails go first, then the oldest past the cap. The
// retention runs from removedAt, the moment the instance was removed, not
// from when its follower finished draining.
func (h *logHub) retainLocked(id string, removedAt time.Time) {
	now := h.now()
	if l := h.logs[id]; l != nil {
		t := retainedTail{until: removedAt.Add(tailRetention)}
		t.text, t.truncated = stderrTailLocked(l)
		if _, had := h.tails[id]; had {
			h.dropTailOrderLocked(id)
		}
		h.tails[id] = t
		h.tailOrder = append(h.tailOrder, id)
	}
	delete(h.logs, id)
	delete(h.replay, id)
	delete(h.ready, id)
	for len(h.tailOrder) > 0 {
		oldest := h.tailOrder[0]
		if len(h.tailOrder) <= maxRetainedTails && now.Before(h.tails[oldest].until) {
			break
		}
		delete(h.tails, oldest)
		h.tailOrder = h.tailOrder[1:]
	}
}

func (h *logHub) dropTailOrderLocked(id string) {
	for i, v := range h.tailOrder {
		if v == id {
			h.tailOrder = append(h.tailOrder[:i], h.tailOrder[i+1:]...)
			return
		}
	}
}

// lastStderr answers from the live ring when the instance still has one, else
// from a retained tail that has not expired. While the follower of a removed
// instance still drains, it waits for the drain, so the last output is in.
func (h *logHub) lastStderr(ctx context.Context, id string) (text string, truncated, ok bool, err error) {
	h.mu.Lock()
	done := h.draining[id]
	h.mu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return "", false, false, ctx.Err()
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if l := h.logs[id]; l != nil {
		text, truncated = stderrTailLocked(l)
		return text, truncated, true, nil
	}
	t, found := h.tails[id]
	if !found {
		return "", false, false, nil
	}
	if !h.now().Before(t.until) {
		delete(h.tails, id)
		h.dropTailOrderLocked(id)
		return "", false, false, nil
	}
	return t.text, t.truncated, true, nil
}

// retainInstanceLog ends the log of a removed instance (owner only). The
// instance's follower may still be draining what the daemon had queued, and
// the exit event follows it, so the tail is taken once that is done; until
// then the ring stays and lastStderr waits for it. A key reused meanwhile
// keeps the ring for its own use.
func (r *Runtime) retainInstanceLog(c *ctr) {
	id, prev, removedAt := c.id, c.prevTail, r.clk.Now()
	c.prevTail = nil
	if prev == nil {
		r.logs.mu.Lock()
		r.logs.retainLocked(id, removedAt)
		r.logs.mu.Unlock()
		return
	}
	done := make(chan struct{})
	var once sync.Once
	finish := func() { once.Do(func() { close(done) }) }
	r.logs.mu.Lock()
	r.logs.draining[id] = done
	r.logs.mu.Unlock()
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		select {
		case <-prev:
		case <-r.ctx.Done():
		}
		r.post(func() {
			r.logs.mu.Lock()
			defer r.logs.mu.Unlock()
			if r.ctrs[id] == nil {
				r.logs.retainLocked(id, removedAt)
			}
			delete(r.logs.draining, id)
			finish()
		})
		// The owner may have stopped without running the closure.
		select {
		case <-done:
		case <-r.done:
			finish()
		}
	}()
}

// InstanceLastStderr returns the masked stderr tail of agent definition id's
// instance key: from its live log, or, for a minute after the instance was
// removed, the tail kept then. ErrNotFound when there is neither.
func (r *Runtime) InstanceLastStderr(ctx context.Context, id, key string) (text string, truncated bool, err error) {
	text, truncated, ok, err := r.logs.lastStderr(ctx, InstanceID(id, key))
	switch {
	case err != nil:
		return "", false, err
	case !ok:
		return "", false, ErrNotFound
	}
	return text, truncated, nil
}
