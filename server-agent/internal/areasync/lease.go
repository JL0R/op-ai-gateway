// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areasync

import (
	"context"
	"errors"
	"op-ai-server-agent/internal/areaclient"
	"sync"
	"sync/atomic"
	"time"
)

// The lease of an exclusive area (an agent session's state area, a workload
// volume): one writer at a time, fenced by the epoch every append carries.
// A LeaseKeeper acquires the lease, renews it every LeaseRenewEvery for
// LeaseTTL, and releases it on stop after the final push. A lease it cannot
// renew before its TTL has run out, or one the storage server reports fenced
// (another run took it over, an admin broke it), is lost: the keeper stops,
// signals Lost and runs OnLost, and every later append under its epoch is
// refused by the storage server anyway.

// Lease defaults (spec §6.6).
const (
	LeaseTTL        = 30 * time.Second
	LeaseRenewEvery = 10 * time.Second
)

// CodeLeaseLost is State.Error of a copy whose lease was lost: it pushes no
// more.
const CodeLeaseLost = "lease_lost"

// ErrLeaseLost is a push of a copy whose lease was lost.
var ErrLeaseLost = errors.New("areasync: the area's lease was lost")

// Leaser is the lease API of an exclusive area: *areaclient.Client, or a
// Copy, which tries its targets in order like every other call.
type Leaser interface {
	Acquire(ctx context.Context, holder string, ttl time.Duration) (areaclient.Lease, error)
	Renew(ctx context.Context, epoch uint64) (time.Time, error)
	Release(ctx context.Context, epoch uint64) error
}

// LeaseKeeper holds one exclusive area's lease. Its methods are safe for
// concurrent use. The zero value is not usable: see NewLeaseKeeper.
type LeaseKeeper struct {
	holder     string
	ttl, every time.Duration
	// OnLost, when set before Start, runs once when the lease is lost.
	OnLost func()

	epoch atomic.Uint64
	l     Leaser

	mu       sync.Mutex
	started  bool
	stopped  bool
	stop     chan struct{}
	done     chan struct{}
	lost     chan struct{}
	lostOnce sync.Once
}

// NewLeaseKeeper is a keeper for holder (stable across a restart of the
// holder's process, so a re-acquire takes its own lease over with a new
// epoch) with the lease's ttl and renew period; zero values take LeaseTTL
// and LeaseRenewEvery.
func NewLeaseKeeper(holder string, ttl, every time.Duration) *LeaseKeeper {
	if ttl <= 0 {
		ttl = LeaseTTL
	}
	if every <= 0 {
		every = LeaseRenewEvery
	}
	return &LeaseKeeper{
		holder: holder, ttl: ttl, every: every,
		stop: make(chan struct{}), done: make(chan struct{}), lost: make(chan struct{}),
	}
}

// Epoch is the fencing epoch of the held lease, 0 before Start succeeded.
// It fits Spec.Epoch.
func (k *LeaseKeeper) Epoch() uint64 { return k.epoch.Load() }

// Lost is closed once the lease is lost.
func (k *LeaseKeeper) Lost() <-chan struct{} { return k.lost }

// Start acquires the lease through l and keeps renewing it until Release or
// Stop. Another holder's live lease is an areaclient.ErrLeased
// (*areaclient.LeasedError). Start runs once; a failed Start leaves the
// keeper unused (Stop and Release do nothing).
func (k *LeaseKeeper) Start(ctx context.Context, l Leaser) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.started || k.stopped {
		return errors.New("areasync: lease keeper already used")
	}
	lease, err := l.Acquire(ctx, k.holder, k.ttl)
	if err != nil {
		return err
	}
	k.l, k.started = l, true
	k.epoch.Store(lease.Epoch)
	go k.keep(time.Now())
	return nil
}

// keep renews the lease every k.every. A renew answered ErrFenced loses the
// lease at once; other failures are retried until the TTL counted from the
// last renew that went through has passed.
func (k *LeaseKeeper) keep(since time.Time) {
	defer close(k.done)
	t := time.NewTicker(k.every)
	defer t.Stop()
	for {
		select {
		case <-k.stop:
			return
		case <-t.C:
		}
		ctx, cancel := context.WithTimeout(context.Background(), min(max(k.every, time.Second), k.ttl))
		_, err := k.l.Renew(ctx, k.epoch.Load())
		cancel()
		switch {
		case err == nil:
			since = time.Now()
		case errors.Is(err, areaclient.ErrFenced), time.Since(since) >= k.ttl:
			k.markLost()
			return
		}
	}
}

func (k *LeaseKeeper) markLost() {
	k.lostOnce.Do(func() {
		close(k.lost)
		if k.OnLost != nil {
			k.OnLost()
		}
	})
}

// Stop ends the renewal without releasing the lease (it runs out after its
// TTL, or a later run of the same holder takes it over).
func (k *LeaseKeeper) Stop() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.stopLocked()
}

func (k *LeaseKeeper) stopLocked() bool {
	if k.stopped {
		return false
	}
	k.stopped = true
	close(k.stop)
	if k.started {
		<-k.done
	}
	return k.started
}

// Release ends the renewal and gives the lease up: call it after the final
// push. A lost lease is not released (it is not the keeper's any more).
func (k *LeaseKeeper) Release(ctx context.Context) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if !k.stopLocked() {
		return nil
	}
	select {
	case <-k.lost:
		return nil
	default:
	}
	return k.l.Release(ctx, k.epoch.Load())
}

// --- the lease calls of a copy ---

// Acquire takes the area's lease through the copy's targets (Leaser).
func (c *Copy) Acquire(ctx context.Context, holder string, ttl time.Duration) (areaclient.Lease, error) {
	var out areaclient.Lease
	err := c.do(ctx, func(cl *areaclient.Client) error {
		var err error
		out, err = cl.Acquire(ctx, holder, ttl)
		return err
	})
	return out, err
}

// Renew extends the lease of epoch through the copy's targets (Leaser).
func (c *Copy) Renew(ctx context.Context, epoch uint64) (time.Time, error) {
	var out time.Time
	err := c.do(ctx, func(cl *areaclient.Client) error {
		var err error
		out, err = cl.Renew(ctx, epoch)
		return err
	})
	return out, err
}

// Release gives the lease of epoch up through the copy's targets (Leaser).
func (c *Copy) Release(ctx context.Context, epoch uint64) error {
	return c.do(ctx, func(cl *areaclient.Client) error { return cl.Release(ctx, epoch) })
}

// LeaseLost stops the copy's pushes for good: its lease was lost, so every
// append would be refused (or, worse, race the new holder). State.Error is
// CodeLeaseLost from now on; pulls go on.
func (c *Copy) LeaseLost() {
	c.leaseLost.Store(true)
	c.smu.Lock()
	c.state.Error = CodeLeaseLost
	c.smu.Unlock()
}
