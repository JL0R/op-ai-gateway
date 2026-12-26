// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areastore

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/http"
	"strings"
	"time"
)

// Bounds of a lease request.
const (
	// MaxLeaseHolder bounds a holder string (opaque to the store).
	MaxLeaseHolder = 256
	// MinLeaseTTL and MaxLeaseTTL bound a lease's time to live.
	MinLeaseTTL = time.Second
	MaxLeaseTTL = time.Hour
)

const leaseFile = "lease.json"

// Lease errors.
var (
	// ErrLeased is an acquire while another holder's lease is live; the
	// error is a *LeasedError.
	ErrLeased = errors.New("areastore: area is leased by another holder")
	// ErrFenced is a renew or a fenced append whose epoch is not the
	// current lease's, or whose lease expired or was released or broken.
	ErrFenced = errors.New("areastore: lease epoch is not current")
)

// LeasedError is ErrLeased with the live lease's holder and the time it has
// left on the storage clock.
type LeasedError struct {
	Holder    string
	ExpiresIn time.Duration
}

func (e *LeasedError) Error() string { return ErrLeased.Error() }

func (e *LeasedError) Unwrap() error { return ErrLeased }

// LeaseInfo is an area's lease as GET /lease reports it. Holder and
// ExpiresAt are empty when no lease is live; Epoch is the current fencing
// epoch either way (0 before the first lease).
type LeaseInfo struct {
	Holder    string    `json:"holder"`
	Epoch     uint64    `json:"epoch"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
}

// leaseDoc is lease.json: the current lease and the epoch high-water mark.
// Epoch is the current lease's fencing epoch; HighWater is the greatest
// epoch ever issued (also by a write whose rename a crash cut off), and the
// next epoch is HighWater + 1, so epochs never repeat or decrease.
type leaseDoc struct {
	Holder     string    `json:"holder,omitempty"`
	Epoch      uint64    `json:"epoch"`
	ExpiresAt  time.Time `json:"expires_at,omitzero"`
	TTLSeconds int64     `json:"ttl_seconds,omitempty"`
	HighWater  uint64    `json:"high_water"`
}

// liveAt reports whether the lease has a holder and has not expired at now.
func (d *leaseDoc) liveAt(now time.Time) bool {
	return d.Holder != "" && now.Before(d.ExpiresAt)
}

// loadLease reads lease.json and raises the high-water mark to the greatest
// epoch any leftover lease temp file carries: a crash between a temp file's
// fsync and its rename leaves one, and its epoch may have been about to be
// issued. Open calls it before the temp sweep removes such files; a raised
// mark is written back at once, so it survives the sweep.
func (s *Store) loadLease() error {
	raw, err := s.root.ReadFile(leaseFile)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	default:
		if err := json.Unmarshal(raw, &s.lease); err != nil {
			return fmt.Errorf("%w: lease.json does not parse", ErrCorrupt)
		}
	}
	stored := s.lease.HighWater
	s.lease.HighWater = max(stored, s.lease.Epoch, s.leftoverLeaseEpoch())
	if s.lease.HighWater > stored {
		return s.writeLease(s.lease)
	}
	return nil
}

// leftoverLeaseEpoch returns the greatest epoch of the lease temp files a
// crash left; a torn one (never fsynced, so never answered) is ignored.
func (s *Store) leftoverLeaseEpoch() uint64 {
	entries, err := readDir(s.root, ".")
	if err != nil {
		return 0
	}
	var hw uint64
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasPrefix(e.Name(), "."+leaseFile+tmpMarker) {
			continue
		}
		raw, err := s.root.ReadFile(e.Name())
		if err != nil {
			continue
		}
		var d leaseDoc
		if json.Unmarshal(raw, &d) == nil {
			hw = max(hw, d.HighWater, d.Epoch)
		}
	}
	return hw
}

// writeLease makes d durable (temp file fsynced, renamed, directory
// fsynced) before the caller answers; only then does it become s.lease. A
// failed write still raises the high-water mark in memory: its epoch may
// have reached the disk (a rename whose directory fsync failed), so it is
// never issued again. Called with s.mu held, or from Open.
func (s *Store) writeLease(d leaseDoc) error {
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(s.root, ".", leaseFile, raw); err != nil {
		s.lease.HighWater = max(s.lease.HighWater, d.HighWater)
		return err
	}
	s.lease = d
	return nil
}

// leaseOpenLocked refuses lease operations on a closed store. Called with
// s.mu held.
func (s *Store) leaseOpenLocked() error {
	if s.closed {
		return ErrClosed
	}
	return nil
}

// Acquire takes the area's lease for holder with a time to live of ttl on
// the storage clock and returns its fresh epoch and expiry. A live lease of
// another holder is a *LeasedError. A live lease of the same holder is
// replaced with a new epoch, which fences the holder's earlier run: a
// restarted holder re-acquires under its old name without waiting out the
// TTL. The holder string is therefore the identity that may take over a
// live lease, and any key holder can present it; holders must be names
// only one writer uses (a ServerAgent's "<server>/<instance>", the
// gateway's "gateway-restore/<job id>").
func (s *Store) Acquire(holder string, ttl time.Duration) (uint64, time.Time, error) {
	if holder == "" || len(holder) > MaxLeaseHolder || ttl < MinLeaseTTL || ttl > MaxLeaseTTL || ttl%time.Second != 0 {
		return 0, time.Time{}, fmt.Errorf("%w: lease holder or ttl", ErrInvalid)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.leaseOpenLocked(); err != nil {
		return 0, time.Time{}, err
	}
	now := s.now().UTC()
	if s.lease.liveAt(now) && s.lease.Holder != holder {
		return 0, time.Time{}, &LeasedError{Holder: s.lease.Holder, ExpiresIn: s.lease.ExpiresAt.Sub(now)}
	}
	epoch := s.lease.HighWater + 1
	d := leaseDoc{Holder: holder, Epoch: epoch, ExpiresAt: now.Add(ttl), TTLSeconds: int64(ttl / time.Second), HighWater: epoch}
	if err := s.writeLease(d); err != nil {
		return 0, time.Time{}, err
	}
	return epoch, d.ExpiresAt, nil
}

// Renew extends the live lease of epoch by its time to live from now. An
// epoch that is not the current lease's, or a lease that expired, was
// released or was broken, is ErrFenced.
func (s *Store) Renew(epoch uint64) (time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.leaseOpenLocked(); err != nil {
		return time.Time{}, err
	}
	now := s.now().UTC()
	if err := s.fenceLocked(epoch, now); err != nil {
		return time.Time{}, err
	}
	d := s.lease
	d.ExpiresAt = now.Add(time.Duration(d.TTLSeconds) * time.Second)
	if err := s.writeLease(d); err != nil {
		return time.Time{}, err
	}
	return d.ExpiresAt, nil
}

// Release gives up the lease of epoch; the epoch stays the current one
// until the next acquire or break, so no further append is accepted. A
// release with any other epoch changes nothing (it is idempotent).
func (s *Store) Release(epoch uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.leaseOpenLocked(); err != nil {
		return err
	}
	if s.lease.Holder == "" || epoch != s.lease.Epoch {
		return nil
	}
	d := s.lease
	d.Holder, d.ExpiresAt, d.TTLSeconds = "", time.Time{}, 0
	return s.writeLease(d)
}

// Break ends any lease: it issues a new epoch without a holder, so the old
// holder's appends and renewals are fenced, and returns it.
func (s *Store) Break() (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.leaseOpenLocked(); err != nil {
		return 0, err
	}
	epoch := s.lease.HighWater + 1
	if err := s.writeLease(leaseDoc{Epoch: epoch, HighWater: epoch}); err != nil {
		return 0, err
	}
	return epoch, nil
}

// BreakIf is Break when expected is 0, and otherwise a compare-and-break: the
// lease is broken only while its epoch is still expected (the epoch a caller
// read with Lease and judged lost). broken false leaves the lease alone and
// returns its current epoch, so a holder that took the area meanwhile (a new
// run of the same holder string included) keeps it.
func (s *Store) BreakIf(expected uint64) (epoch uint64, broken bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.leaseOpenLocked(); err != nil {
		return 0, false, err
	}
	if expected != 0 && s.lease.Epoch != expected {
		return s.lease.Epoch, false, nil
	}
	next := s.lease.HighWater + 1
	if err := s.writeLease(leaseDoc{Epoch: next, HighWater: next}); err != nil {
		return 0, false, err
	}
	return next, true, nil
}

// Lease reports the area's lease on the storage clock.
func (s *Store) Lease() (LeaseInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.leaseOpenLocked(); err != nil {
		return LeaseInfo{}, err
	}
	info := LeaseInfo{Epoch: s.lease.Epoch}
	if s.lease.liveAt(s.now().UTC()) {
		info.Holder, info.ExpiresAt = s.lease.Holder, s.lease.ExpiresAt
	}
	return info, nil
}

// fenceLocked accepts epoch only when it is the current lease's and that
// lease is live at now. Called with s.mu held.
func (s *Store) fenceLocked(epoch uint64, now time.Time) error {
	if epoch == 0 || epoch != s.lease.Epoch || !s.lease.liveAt(now) {
		return ErrFenced
	}
	return nil
}

// --- routes ---

type acquireRequest struct {
	Holder     string `json:"holder"`
	TTLSeconds int64  `json:"ttl_seconds"`
}

type epochRequest struct {
	Epoch uint64 `json:"epoch"`
}

// handleLeaseAcquire backs POST /lease/acquire {"holder","ttl_seconds"}.
func (s *Service) handleLeaseAcquire(w http.ResponseWriter, r *http.Request, c *call) {
	var req acquireRequest
	if !s.decode(w, r, maxSmallBody, &req) {
		return
	}
	if req.Holder == "" || len(req.Holder) > MaxLeaseHolder ||
		req.TTLSeconds < int64(MinLeaseTTL/time.Second) || req.TTLSeconds > int64(MaxLeaseTTL/time.Second) {
		writeError(w, codeInvalidRequest)
		return
	}
	epoch, expires, err := c.st.Acquire(req.Holder, time.Duration(req.TTLSeconds)*time.Second)
	var leased *LeasedError
	if errors.As(err, &leased) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"code": codeLeased, "holder": leased.Holder,
			"expires_in_seconds": int64(math.Ceil(leased.ExpiresIn.Seconds())),
		})
		return
	}
	if err != nil {
		s.fail(w, c.areaID, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"epoch": epoch, "expires_at": expires})
}

// handleLeaseRenew backs POST /lease/renew {"epoch"}.
func (s *Service) handleLeaseRenew(w http.ResponseWriter, r *http.Request, c *call) {
	var req epochRequest
	if !s.decode(w, r, maxSmallBody, &req) {
		return
	}
	expires, err := c.st.Renew(req.Epoch)
	if err != nil {
		s.fail(w, c.areaID, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"expires_at": expires})
}

// handleLeaseRelease backs POST /lease/release {"epoch"}.
func (s *Service) handleLeaseRelease(w http.ResponseWriter, r *http.Request, c *call) {
	var req epochRequest
	if !s.decode(w, r, maxSmallBody, &req) {
		return
	}
	if err := c.st.Release(req.Epoch); err != nil {
		s.fail(w, c.areaID, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleLeaseBreak backs POST /lease/break (admin) with an optional body
// {"epoch": N}: with it the lease is broken only while its epoch is still N
// (compare-and-break). The answer is {"epoch", "broken"}: broken false is the
// no-op of a lease that moved on, epoch then its current one. Without a body
// -- none, or an empty one of unknown length (chunked) -- the break is
// unconditional, as before.
func (s *Service) handleLeaseBreak(w http.ResponseWriter, r *http.Request, c *call) {
	var req struct {
		Epoch uint64 `json:"epoch"`
	}
	if r.ContentLength != 0 && !s.decodeOptional(w, r, maxSmallBody, &req) {
		return
	}
	epoch, broken, err := c.st.BreakIf(req.Epoch)
	if err != nil {
		s.fail(w, c.areaID, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"epoch": epoch, "broken": broken})
}

// handleLease backs GET /lease.
func (s *Service) handleLease(w http.ResponseWriter, _ *http.Request, c *call) {
	info, err := c.st.Lease()
	if err != nil {
		s.fail(w, c.areaID, err)
		return
	}
	writeJSON(w, http.StatusOK, info)
}
