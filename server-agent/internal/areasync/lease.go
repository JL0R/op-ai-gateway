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
// (another run took it over, an admin broke it), is lost: OnLost runs, and
// every later append under its epoch is refused by the storage server anyway.
//
// A lost lease is not given up: the keeper keeps acquiring it again under
// the same holder, with a backoff, and once that succeeds (a new epoch) runs
// OnRegained -- the copy pulls first, then pushes again. When the lease
// turns out to be someone else's -- another holder's live lease, or one a
// later run of the same holder took over -- it is lost for good: Lost is
// closed and the keeper stops trying.

// Lease defaults (spec §6.6).
const (
	LeaseTTL        = 30 * time.Second
	LeaseRenewEvery = 10 * time.Second
)

// CodeLeaseLost is State.Error of a copy whose lease is lost: it pushes no
// more until the lease is taken again.
const CodeLeaseLost = "lease_lost"

// ErrLeaseLost is a push of a copy whose lease is lost.
var ErrLeaseLost = errors.New("areasync: the area's lease was lost")

// Leaser is the lease API of an exclusive area: *areaclient.Client, or a
// Copy, which tries its targets in order like every other call.
type Leaser interface {
	Acquire(ctx context.Context, holder string, ttl time.Duration) (areaclient.Lease, error)
	Renew(ctx context.Context, epoch uint64) (time.Time, error)
	Release(ctx context.Context, epoch uint64) error
	Lease(ctx context.Context) (areaclient.Lease, error)
}

// LeaseKeeper holds one exclusive area's lease. Its methods are safe for
// concurrent use. The zero value is not usable: see NewLeaseKeeper.
type LeaseKeeper struct {
	holder     string
	ttl, every time.Duration
	// OnLost, when set before Start, runs on every loss of the lease.
	OnLost func()
	// OnRegained, when set before Start, runs once a lost lease was acquired
	// again at epoch, on its own goroutine so the renewals go on meanwhile.
	// The lease may be lost again while it runs: it should act on the regain
	// only while HeldAt(epoch). An error runs it again after the next renew
	// that went through while the lease stays held.
	OnRegained func(ctx context.Context, epoch uint64) error
	// NoRegain, when set before Start, makes the first loss final: the
	// keeper stops and Lost is closed right after OnLost, without trying to
	// take the lease again. A workload volume's lapsed lease ends the run
	// (spec §6.6): its container is stopped rather than resumed.
	NoRegain bool

	epoch atomic.Uint64
	held  atomic.Bool
	l     Leaser

	// ctx is canceled by Stop and Release: it bounds every call the keeper's
	// goroutine makes, so stopping never waits for a hanging storage call.
	ctx    context.Context
	cancel context.CancelFunc

	// regaining: an OnRegained call runs; regainDue: one is still owed (the
	// last failed). regains tracks them for the keeper's goroutine to wait.
	regaining, regainDue atomic.Bool
	regains              sync.WaitGroup

	mu       sync.Mutex
	started  bool
	stopped  bool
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
	ctx, cancel := context.WithCancel(context.Background())
	return &LeaseKeeper{
		holder: holder, ttl: ttl, every: every, ctx: ctx, cancel: cancel,
		done: make(chan struct{}), lost: make(chan struct{}),
	}
}

// Epoch is the fencing epoch of the lease last acquired, 0 before Start
// succeeded. It fits Spec.Epoch.
func (k *LeaseKeeper) Epoch() uint64 { return k.epoch.Load() }

// Held reports whether the keeper holds the lease now.
func (k *LeaseKeeper) Held() bool { return k.held.Load() }

// HeldAt reports whether the keeper holds the lease now, at epoch.
func (k *LeaseKeeper) HeldAt(epoch uint64) bool {
	return k.held.Load() && k.epoch.Load() == epoch
}

// Lost is closed once the lease is lost for good: someone else holds it, or
// (NoRegain) it was lost at all.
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
	k.held.Store(true)
	go k.keep(time.Now())
	return nil
}

// leaseBackoffMax caps the wait between two tries to take a lost lease again.
func (k *LeaseKeeper) leaseBackoffMax() time.Duration { return 2 * k.ttl }

// keep renews the lease every k.every. A renew answered ErrFenced loses the
// lease at once; other failures are retried until the TTL counted from the
// last renew that went through has passed. A lost lease is acquired again
// (reacquire) until it is held again or someone else's.
func (k *LeaseKeeper) keep(since time.Time) {
	defer close(k.done)
	defer k.regains.Wait()
	wait, backoff := k.every, k.every
	checked := false
	for {
		if !k.sleep(wait) {
			return
		}
		wait = k.every
		var step keepStep
		if k.held.Load() {
			step = k.renewHeld(&since)
		} else {
			step = k.retakeLost(&since, &checked)
		}
		switch step {
		case keepStop:
			return
		case keepLostLease:
			wait, backoff, checked = 0, k.every, false
		case keepRetry:
			wait, backoff = backoff, min(2*backoff, k.leaseBackoffMax())
		}
	}
}

// keepStep is what keep does after one round.
type keepStep int

const (
	keepNext      keepStep = iota // wait k.every for the next round
	keepStop                      // the keeper ends
	keepLostLease                 // the lease was just lost: retake it at once
	keepRetry                     // retaking failed: back off
)

// renewHeld renews the held lease once; since is the time of the last renew
// that went through.
func (k *LeaseKeeper) renewHeld(since *time.Time) keepStep {
	err := k.renew()
	switch {
	case k.ctx.Err() != nil:
		return keepStop
	case err == nil:
		*since = time.Now()
		if k.regainDue.Load() {
			k.regain()
		}
		return keepNext
	case !errors.Is(err, areaclient.ErrFenced) && time.Since(*since) < k.ttl:
		return keepNext
	}
	k.held.Store(false)
	if k.OnLost != nil {
		k.OnLost()
	}
	if k.NoRegain {
		k.lostOnce.Do(func() { close(k.lost) })
		return keepStop
	}
	return keepLostLease
}

// retakeLost tries once to take the lost lease again (reacquire).
func (k *LeaseKeeper) retakeLost(since *time.Time, checked *bool) keepStep {
	switch k.reacquire(checked) {
	case reacquired:
		*since = time.Now()
		k.regainDue.Store(true)
		k.regain()
	case reacquireGone:
		k.lostOnce.Do(func() { close(k.lost) })
		return keepStop
	default:
		if k.ctx.Err() != nil {
			return keepStop
		}
		return keepRetry
	}
	return keepNext
}

// sleep waits d (none for 0); false once the keeper is stopped.
func (k *LeaseKeeper) sleep(d time.Duration) bool {
	if d <= 0 {
		return k.ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-k.ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// callTimeout bounds one lease call of the keeper's goroutine.
func (k *LeaseKeeper) callTimeout() time.Duration { return min(max(k.every, time.Second), k.ttl) }

func (k *LeaseKeeper) renew() error {
	ctx, cancel := context.WithTimeout(k.ctx, k.callTimeout())
	defer cancel()
	_, err := k.l.Renew(ctx, k.epoch.Load())
	return err
}

type reacquireResult int

const (
	reacquireRetry reacquireResult = iota
	reacquired
	reacquireGone
)

// reacquire tries once to take the lost lease again. Before its first
// acquire after a loss (*checked false) it reads the lease: only a lease
// still at the keeper's epoch -- one that merely ran out (expiry keeps the
// epoch) -- is taken again. An epoch that moved means someone ended the
// lease: an admin or the gateway broke it (spec §6.6: a broken lease ends
// the run), another holder acquired it (and maybe released it after
// writing), or a later run of the same holder took it over; the keeper gives
// up for good in every case. The check runs only once per loss and before
// any acquire of that loss, so no acquire of this keeper (one that timed out
// on the client but went through) can have moved the epoch it compares.
// Another holder's live lease refuses the acquire: gone as well.
func (k *LeaseKeeper) reacquire(checked *bool) reacquireResult {
	ctx, cancel := context.WithTimeout(k.ctx, k.callTimeout())
	defer cancel()
	if !*checked {
		cur, err := k.l.Lease(ctx)
		if err != nil {
			return reacquireRetry
		}
		if cur.Epoch != k.epoch.Load() {
			return reacquireGone
		}
		*checked = true
	}
	lease, err := k.l.Acquire(ctx, k.holder, k.ttl)
	switch {
	case err == nil:
		k.epoch.Store(lease.Epoch)
		k.held.Store(true)
		return reacquired
	case errors.Is(err, areaclient.ErrLeased):
		return reacquireGone
	}
	return reacquireRetry
}

// regain runs OnRegained on its own goroutine unless one runs already; a
// failed one stays due and is started again by a later renew.
func (k *LeaseKeeper) regain() {
	if k.OnRegained == nil {
		k.regainDue.Store(false)
		return
	}
	if !k.regaining.CompareAndSwap(false, true) {
		return
	}
	k.regains.Add(1)
	epoch := k.epoch.Load()
	go func() {
		defer k.regains.Done()
		defer k.regaining.Store(false)
		if k.OnRegained(k.ctx, epoch) == nil {
			k.regainDue.Store(false)
		}
	}()
}

// Stop ends the renewal without releasing the lease (it runs out after its
// TTL, or a later run of the same holder takes it over). It cancels any call
// in flight and returns once the keeper's goroutine has ended.
func (k *LeaseKeeper) Stop() { k.stopAndWait() }

// stopAndWait stops the keeper; true for the call that stopped a started
// one. It never waits while holding k.mu.
func (k *LeaseKeeper) stopAndWait() bool {
	k.mu.Lock()
	first := !k.stopped
	k.stopped = true
	started := k.started
	k.mu.Unlock()
	k.cancel()
	if started {
		<-k.done
	}
	return first && started
}

// Release ends the renewal and gives the lease up: call it after the final
// push. A lease not held (lost) is not released: it is not the keeper's.
func (k *LeaseKeeper) Release(ctx context.Context) error {
	if !k.stopAndWait() || !k.held.Load() {
		return nil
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

// Lease reads the area's lease through the copy's targets (Leaser).
func (c *Copy) Lease(ctx context.Context) (areaclient.Lease, error) {
	var out areaclient.Lease
	err := c.do(ctx, func(cl *areaclient.Client) error {
		var err error
		out, err = cl.Lease(ctx)
		return err
	})
	return out, err
}

// LeaseLost stops the copy's pushes: its lease was lost, so every append
// would be refused (or, worse, race the new holder). State.Error is
// CodeLeaseLost until LeaseRegained; pulls go on.
func (c *Copy) LeaseLost() {
	c.leaseLost.Store(true)
	c.smu.Lock()
	c.state.Error = CodeLeaseLost
	c.smu.Unlock()
}

// LeaseRegained resumes the pushes of a copy whose lost lease was acquired
// again (the spec's Epoch already returns the new epoch): it pulls first, so
// whatever reached the area meanwhile is applied (a path changed on both
// sides keeps a conflict copy), then clears the loss -- only while held
// reports that the lease is still held at the regained epoch, checked again
// after the clear, so a loss that came meanwhile (LeaseLost) stays reported.
// The next push sends the changes kept while the lease was lost. A failed
// pull leaves the copy lost and is returned; a lease lost again is
// ErrLeaseLost.
func (c *Copy) LeaseRegained(ctx context.Context, held func() bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.begin(); err != nil {
		return err
	}
	err := c.pullLocked(ctx)
	if err == nil {
		if held() {
			c.leaseLost.Store(false)
			if !held() { // lost between the check and the clear
				c.leaseLost.Store(true)
			}
		}
		if c.leaseLost.Load() {
			err = ErrLeaseLost
		}
	}
	pulled := err == nil || errors.Is(err, ErrLeaseLost)
	c.finish(err, func(s *State) {
		if pulled {
			s.LastPull = c.now()
		}
	})
	return err
}
