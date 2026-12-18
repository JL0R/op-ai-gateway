// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// headerDeadline cancels the request when the response headers miss the
// budget. The clock starts at arm (the request body is complete, or there is
// none), so a slow upload is never reported as a slow start; arrived and the
// timer decide exactly once which of the two won.
type headerDeadline struct {
	budget time.Duration
	cancel context.CancelFunc

	mu      sync.Mutex
	got     bool // headers arrived
	expired bool
	timer   *time.Timer
}

func newHeaderDeadline(budget time.Duration, cancel context.CancelFunc) *headerDeadline {
	return &headerDeadline{budget: budget, cancel: cancel}
}

// arm starts the clock once; a no-op after the headers arrived.
func (d *headerDeadline) arm() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.got || d.timer != nil {
		return
	}
	d.timer = time.AfterFunc(d.budget, d.expire)
}

func (d *headerDeadline) expire() {
	d.mu.Lock()
	if d.got {
		d.mu.Unlock()
		return
	}
	d.expired = true
	d.mu.Unlock()
	d.cancel()
}

// arrived records the headers; false when the budget had already run out.
func (d *headerDeadline) arrived() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.expired {
		return false
	}
	d.got = true
	if d.timer != nil {
		d.timer.Stop()
	}
	return true
}

func (d *headerDeadline) done() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.got
}

func (d *headerDeadline) timedOut() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.expired
}

func (d *headerDeadline) stop() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.timer != nil {
		d.timer.Stop()
	}
}

// idleWatch cancels the request once no byte moved for idle. It covers the
// upload of a request body (start), is paused while the header budget runs
// (pause, the body is complete), and covers both directions after the
// headers (resumeFinal) until stop. touch records activity without resetting
// a timer on every read.
type idleWatch struct {
	idle   time.Duration
	cancel context.CancelFunc
	origin time.Time
	last   atomic.Int64 // nanoseconds since origin

	mu      sync.Mutex
	timer   *time.Timer
	stopped bool
	paused  bool
	final   bool // after the headers: pause no longer applies
	expired atomic.Bool
}

func newIdleWatch(idle time.Duration, cancel context.CancelFunc) *idleWatch {
	return &idleWatch{idle: idle, cancel: cancel, origin: time.Now()}
}

func (w *idleWatch) touch() { w.last.Store(int64(time.Since(w.origin))) }

// start arms the watch (idempotent).
func (w *idleWatch) start() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.startLocked()
}

func (w *idleWatch) startLocked() {
	if w.stopped || w.timer != nil || w.idle <= 0 {
		return
	}
	w.touch()
	w.timer = time.AfterFunc(w.idle, w.check)
}

// pause suspends the watch until resumeFinal; ignored once final.
func (w *idleWatch) pause() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.final {
		w.paused = true
	}
}

// resumeFinal runs the watch from now on, for good.
func (w *idleWatch) resumeFinal() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.final, w.paused = true, false
	w.touch()
	w.startLocked()
}

func (w *idleWatch) check() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped {
		return
	}
	if w.paused {
		w.timer.Reset(w.idle)
		return
	}
	quiet := time.Since(w.origin) - time.Duration(w.last.Load())
	if quiet < w.idle {
		w.timer.Reset(w.idle - quiet)
		return
	}
	w.stopped = true
	w.expired.Store(true)
	w.cancel()
}

func (w *idleWatch) fired() bool { return w.expired.Load() }

func (w *idleWatch) stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopped = true
	if w.timer != nil {
		w.timer.Stop()
	}
}

// countingBody counts (when n is set) the bytes read through it, marks
// activity on every read that moved bytes, and calls onEOF (when set) once
// the body is complete.
type countingBody struct {
	io.ReadCloser
	n     *atomic.Int64
	idle  *idleWatch
	onEOF func()
	eof   sync.Once
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		if b.n != nil {
			b.n.Add(int64(n))
		}
		b.idle.touch()
	}
	if errors.Is(err, io.EOF) && b.onEOF != nil {
		b.eof.Do(b.onEOF)
	}
	return n, err
}

// countingConn is the router side of an upgraded connection: reads are bytes
// to the caller (out), writes bytes from the caller (in); both are activity.
type countingConn struct {
	io.ReadWriteCloser
	in, out *atomic.Int64
	idle    *idleWatch
}

func (c *countingConn) Read(p []byte) (int, error) {
	n, err := c.ReadWriteCloser.Read(p)
	if n > 0 {
		c.out.Add(int64(n))
		c.idle.touch()
	}
	return n, err
}

func (c *countingConn) Write(p []byte) (int, error) {
	n, err := c.ReadWriteCloser.Write(p)
	if n > 0 {
		c.in.Add(int64(n))
		c.idle.touch()
	}
	return n, err
}
