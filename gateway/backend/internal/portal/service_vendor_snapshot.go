// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"fmt"
	"log"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/usage"
	"sync"
	"time"
)

// vendorDeleteLateSweepDelay is when a vendor account delete sweeps its rows
// one last time: several times the longest upstream request timeout
// (routing's vendorAccountDefaultTimeout, 120 s), so a request still in
// flight at the delete has been recorded by then (ADR-198).
const vendorDeleteLateSweepDelay = 10 * time.Minute

// vendorSnapshotBatch is how many rows one snapshot pass reads and writes at
// a time.
const vendorSnapshotBatch = 500

// rowSnapshot is row's snapshot as the live read path prices it right now: the
// API-equivalent, and the vendor cost before EUR conversion (the same rowCost /
// stated-cost branch priceRow uses). info must be found.
func (vp *vendorPricer) rowSnapshot(info vendorAccountInfo, row usage.Row, deletedAt time.Time) usage.AccountSnapshot {
	snap := usage.AccountSnapshot{
		Name: info.acc.Name, OwnerUserID: info.acc.OwnerUserID, DeletedAt: deletedAt,
		VendorCostMethod: string(vendorCostNone),
	}
	rp := vp.rowPrice(info, &row)
	if rp.equiv != nil && finite(*rp.equiv) {
		snap.APIEquivUSD = rp.equiv
	}
	if !rp.costed || !finite(rp.cost.amount) {
		// like priceRow: a bad price is no cost
		return snap
	}
	amount := rp.cost.amount
	snap.VendorCost, snap.VendorCostUnit = &amount, rp.cost.currency
	snap.VendorCostMethod = string(rp.cost.method)
	if f, ok := shareFactor(rp.cost.share); ok {
		snap.VendorCostFactor = &f
	}
	return snap
}

// snapshotVendorAccount writes a snapshot onto the spend rows of info.acc (every
// one, an earlier snapshot overwritten, or only the unsnapshotted ones when
// unsnapshottedOnly), in batches of vendorSnapshotBatch, using vp (whose
// memoized plan and shares must already hold the account's pricing inputs). A
// failed read of a pricing input (vp.readErr, sticky for vp) fails the pass
// before the batch is written.
func (s *Service) snapshotVendorAccount(ctx context.Context, vp *vendorPricer, info vendorAccountInfo, deletedAt time.Time, unsnapshottedOnly bool) error {
	if s.usage == nil {
		return nil
	}
	var afterCreated time.Time
	var afterID string
	for {
		events, err := s.usage.VendorRowsForSnapshot(ctx, info.acc.ID, unsnapshottedOnly, afterCreated, afterID, vendorSnapshotBatch)
		if err != nil {
			return fmt.Errorf("list rows of vendor account %q to snapshot: %w", info.acc.ID, err)
		}
		if len(events) == 0 {
			return nil
		}
		rows := make([]usage.RowSnapshot, len(events))
		for i, e := range events {
			rows[i] = usage.RowSnapshot{EventID: e.ID, Snapshot: vp.rowSnapshot(info, usage.Row{Event: e}, deletedAt)}
		}
		if vp.readErr != nil {
			// a missing pricing input would freeze degraded figures for good
			return fmt.Errorf("price rows of vendor account %q to snapshot: %w", info.acc.ID, vp.readErr)
		}
		if err := s.usage.WriteAccountSnapshots(ctx, rows); err != nil {
			return fmt.Errorf("write snapshots of vendor account %q: %w", info.acc.ID, err)
		}
		if len(events) < vendorSnapshotBatch {
			return nil
		}
		last := events[len(events)-1]
		afterCreated, afterID = last.CreatedAt, last.ID
	}
}

// vendorDeleteSweeper snapshots one account being deleted. Its pricer is
// built and warmed before the delete, because the account's price history and
// usage readings cascade away with it; every sweep (before the delete, right
// after it, and the late one) prices with that same pricer, one at a time.
// The sweep before the delete rewrites every row, so a delete retried after a
// failed route delete freezes the figures of its own instant; the sweeps
// after it only add the rows recorded since.
type vendorDeleteSweeper struct {
	s         *Service
	mu        sync.Mutex
	vp        *vendorPricer
	info      vendorAccountInfo
	deletedAt time.Time
}

// newVendorDeleteSweeper prepares the snapshot of acc: the pricer knows the
// account without a lookup, and a subscription account's plan is loaded now.
// A late row whose slot was not memoized is priced with what the pricer still
// has (possibly method none; ADR-198).
func (s *Service) newVendorDeleteSweeper(ctx context.Context, acc routing.VendorAccount) *vendorDeleteSweeper {
	vp := s.newVendorPricer(ctx)
	info := vendorAccountInfo{acc: acc, found: true}
	vp.accounts[acc.ID] = info
	if acc.AuthType == routing.VendorAuthSubscription {
		vp.plan(info)
	}
	return &vendorDeleteSweeper{s: s, vp: vp, info: info, deletedAt: s.costNow().Truncate(time.Second)}
}

// sweep snapshots the account's rows on ctx: all of them, or only the not yet
// snapshotted ones when unsnapshottedOnly.
func (w *vendorDeleteSweeper) sweep(ctx context.Context, unsnapshottedOnly bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.vp.ctx = ctx
	return w.s.snapshotVendorAccount(ctx, w.vp, w.info, w.deletedAt, unsnapshottedOnly)
}

// afterDelete runs the sweeps that follow a successful delete: one now for
// the rows recorded since the first pass, and one after
// vendorDeleteLateSweepDelay for requests that were still in flight. Both are
// best effort (logged); such a row otherwise keeps the deleted-account
// fallback.
func (w *vendorDeleteSweeper) afterDelete(ctx context.Context) {
	w.logSweep(context.WithoutCancel(ctx), "post-delete")
	w.s.scheduleAfter(vendorDeleteLateSweepDelay, func() { w.logSweep(context.Background(), "late") })
}

func (w *vendorDeleteSweeper) logSweep(ctx context.Context, which string) {
	if err := w.sweep(ctx, true); err != nil {
		log.Printf("portal: %s snapshot sweep of deleted vendor account %q failed: %v", which, w.info.acc.ID, err)
	}
}

// scheduleAfter runs f after d through the Service's afterFunc, or
// time.AfterFunc when none is set.
func (s *Service) scheduleAfter(d time.Duration, f func()) {
	if s.afterFunc != nil {
		s.afterFunc(d, f)
		return
	}
	time.AfterFunc(d, f)
}
