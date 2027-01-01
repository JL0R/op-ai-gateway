// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"fmt"
	"log"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/pricing"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/usage"
	"time"
)

// vendorCostMethod says how a row's vendor cost was derived.
type vendorCostMethod string

const (
	vendorCostAPIPrice      vendorCostMethod = "api_price"
	vendorCostLearned       vendorCostMethod = "learned"
	vendorCostFallbackLearn vendorCostMethod = "fallback_learned"
	vendorCostManual        vendorCostMethod = "manual"
	vendorCostStated        vendorCostMethod = "stated" // GitHub Copilot's own per-request cost (ADR-126, amended)
	vendorCostNone          vendorCostMethod = "none"
	vendorCostUnitEUR                        = "EUR"
	vendorCostUnitUSD                        = "USD"
)

// vendorTokens is the token vector a vendor row is priced on.
func vendorTokens(e usage.Event) pricing.Tokens {
	return pricing.Tokens{
		Input:      int64(e.InputTokens),
		Output:     int64(e.OutputTokens),
		CacheRead:  int64(e.CachedTokens),
		CacheWrite: int64(e.CacheWriteTokens),
	}
}

// toEURIfPossible converts amount to EUR when it is in USD and a positive
// factor (USD per EUR) is known; otherwise the amount stays as it is.
func toEURIfPossible(amount float64, currency string, usdPerEUR float64) (float64, string) {
	if currency == vendorCostUnitUSD && usdPerEUR > 0 {
		return amount / usdPerEUR, vendorCostUnitEUR
	}
	return amount, currency
}

// vendorAccountInfo is what pricing needs of an account; found is false for a
// deleted (or unreadable) one.
type vendorAccountInfo struct {
	acc   routing.VendorAccount
	found bool
}

// attachVendorCost prices each vendor spend row (non-empty AccountID and
// usage.IsVendorSpendRow: token-metered, or a non-token row such as a GitHub
// Copilot image that carries a vendor-stated cost) at read time, right after
// attachUsageCost: APIEquivUSD is the row's tokens
// at the list price of its model, and an api-key account's request costs
// exactly that (VendorCost, converted to EUR when currency_usd_per_eur is
// set; otherwise it stays USD). A subscription account's request costs its
// share of the plan fee (vendor_cost_resolver.go), resolved once per distinct
// (account, window) rather than per row. Accounts are resolved once per
// distinct id and the factor is read once per call. CostEUR is never touched,
// and nothing here feeds budgets or limits. viewer decides, per account,
// whether a learned factor's evidence is shown (vendorEvidenceVisible).
func (s *Service) attachVendorCost(ctx context.Context, viewer auth.Token, rows []usage.Row) {
	vp := s.newVendorPricer(ctx)
	vp.viewer = viewer
	for i := range rows {
		row := &rows[i]
		if row.AccountID == "" || !usage.IsVendorSpendRow(row.Event) {
			continue
		}
		vp.priceRow(row)
	}
}

// rowCost is what one vendor row costs before the currency conversion: the
// amount in its currency, the method, and for a subscription share the window
// cost it came from (the tooltip's evidence).
type rowCost struct {
	amount   float64
	currency string
	method   vendorCostMethod
	share    windowCost
}

// priceRow sets row's API-equivalent and, when the account prices it, its
// vendor cost and tooltip evidence. Method is none until a cost is set. A
// non-token row (a stated-cost image) has no tokens to price: it gets no
// API-equivalent, only the cost its vendor stated.
func (vp *vendorPricer) priceRow(row *usage.Row) {
	info := vp.account(row.AccountID)
	row.VendorCostMethod = string(vendorCostNone)
	if snap := row.AccountSnapshot; !info.found && snap != nil {
		vp.snapshotRow(row, snap)
		return
	}
	rp := vp.rowPrice(info, row)
	if rp.equiv != nil {
		row.APIEquivUSD = rp.equiv
	}
	if !info.found || !rp.costed {
		return
	}
	cost, unit := toEURIfPossible(rp.cost.amount, rp.cost.currency, vp.usdPerEUR())
	if !finite(cost) {
		// a bad price never yields an unmarshalable figure
		return
	}
	row.VendorCost, row.VendorCostUnit = &cost, unit
	row.VendorCostMethod = string(rp.cost.method)
	attachCostEvidence(row, rp.cost.share, vp.evidenceVisible(info.acc))
}

// snapshotRow shows a row of a deleted account at the figures its delete
// snapshot froze (ADR-198): the API-equivalent, and the cost converted at the
// current currency factor like a live one. The evidence is gone with the
// account; only the factor stays.
func (vp *vendorPricer) snapshotRow(row *usage.Row, snap *usage.AccountSnapshot) {
	row.APIEquivUSD = snap.APIEquivUSD
	if snap.VendorCost == nil {
		return
	}
	cost, unit := toEURIfPossible(*snap.VendorCost, snap.VendorCostUnit, vp.usdPerEUR())
	if !finite(cost) {
		return
	}
	row.VendorCost, row.VendorCostUnit = &cost, unit
	row.VendorCostMethod = snap.VendorCostMethod
	row.VendorCostFactor = snap.VendorCostFactor
}

// rowPrice is what one vendor row is priced at before the currency
// conversion: its API-equivalent (nil for an unpriced model or a row without
// tokens) and, when costed, its cost.
type rowPrice struct {
	equiv  *float64
	cost   rowCost
	costed bool
}

// rowPrice prices row the way the read path does, short of the currency
// conversion: priceRow shows it, rowSnapshot freezes it. A row of an account
// that is not found is never costed.
func (vp *vendorPricer) rowPrice(info vendorAccountInfo, row *usage.Row) rowPrice {
	var rp rowPrice
	if row.BillingUnit == usage.BillingUnitTokens {
		if price, ok := vp.price(info, vendorModel(row.Event)); ok {
			equiv := price.CostUSD(vendorTokens(row.Event))
			rp.equiv = &equiv
		}
	}
	if !info.found {
		return rp
	}
	switch {
	case isStatedCostRow(info, row.Event):
		rp.cost, rp.costed = rowCost{amount: *row.VendorCostUSD, currency: vendorCostUnitUSD, method: vendorCostStated}, true
	case rp.equiv != nil:
		rp.cost, rp.costed = vp.rowCost(info, row, *rp.equiv)
	}
	return rp
}

// isStatedCostRow reports whether e's cost is the one its vendor stated: a
// GitHub Copilot subscription account's row that carries one. Such a cost is
// authoritative (ADR-126, amended); every other row, a Copilot row without a
// stated cost included, is priced through the price table.
func isStatedCostRow(info vendorAccountInfo, e usage.Event) bool {
	return info.found && info.acc.AuthType == routing.VendorAuthSubscription &&
		routing.IsCopilotVendor(info.acc.Vendor) && e.VendorCostUSD != nil
}

// rowCost prices a row of a found account: an api-key request at its
// API-equivalent, a subscription request at its share of the plan fee. ok is
// false when the account prices nothing (no price, no factor, another type).
func (vp *vendorPricer) rowCost(info vendorAccountInfo, row *usage.Row, equiv float64) (rowCost, bool) {
	switch info.acc.AuthType {
	case routing.VendorAuthAPIKey:
		return rowCost{amount: equiv, currency: vendorCostUnitUSD, method: vendorCostAPIPrice}, true
	case routing.VendorAuthSubscription:
		wc, ok := vp.rowShare(info, row)
		if !ok {
			return rowCost{}, false
		}
		return rowCost{amount: equiv * wc.perUSD(), currency: wc.Currency, method: wc.Method, share: wc}, true
	default:
		return rowCost{}, false
	}
}

// rowShare is the window cost a subscription row is priced with, memoized per
// (account, slot); ok is false without a plan or when the method is none.
func (vp *vendorPricer) rowShare(info vendorAccountInfo, row *usage.Row) (windowCost, bool) {
	plan := vp.plan(info)
	if plan == nil {
		return windowCost{}, false
	}
	slot := vp.slotFor(plan, row.CreatedAt, row.VendorWindowResetAt, row.VendorWindowMinutes)
	key := shareKey{account: info.acc.ID, slot: slot}
	wc, seen := vp.shares[key]
	if !seen {
		wc = vp.share(plan, slot)
		vp.shares[key] = wc
	}
	return wc, wc.Method != vendorCostNone
}

// evidenceVisible memoizes vendorEvidenceVisible for the pricer's viewer per
// account.
func (vp *vendorPricer) evidenceVisible(acc routing.VendorAccount) bool {
	visible, ok := vp.evidence[acc.ID]
	if !ok {
		visible = vp.s.vendorEvidenceVisible(vp.ctx, vp.viewer, acc)
		vp.evidence[acc.ID] = visible
	}
	return visible
}

// vendorEvidenceVisible reports whether principal may see the evidence of a
// learned factor on acc's rows: the API-equivalent spend it was learned from
// is the whole account's, every user's requests included. An admin (admin or
// system_admin, who may see every user's costs) may; otherwise the vendor
// operate gate decides (the owner, or a co-manager at share level shared or
// full). A mere user of a shared account may not, and a store error reads as
// no.
func (s *Service) vendorEvidenceVisible(ctx context.Context, principal auth.Token, acc routing.VendorAccount) bool {
	if isAdmin(principal) {
		return true
	}
	return s.authorizeVendorAccountOperate(ctx, principal, acc) == nil
}

// attachCostEvidence sets a subscription row's tooltip evidence: the factor it
// was priced with, and for a learned one the spend it was learned from when
// withSpend allows it. Nothing is set for a method without a factor or a
// non-finite figure.
func attachCostEvidence(row *usage.Row, wc windowCost, withSpend bool) {
	learned := wc.Method == vendorCostLearned || wc.Method == vendorCostFallbackLearn
	if usd := wc.Calibration.SumUSD; learned && withSpend && finite(usd) {
		row.VendorCostEvidenceUSD = &usd
	}
	if f, ok := shareFactor(wc); ok {
		row.VendorCostFactor = &f
	}
}

// shareFactor is the factor a subscription share was priced with, for a
// method that has one (learned, fallback_learned, manual) and when finite.
func shareFactor(wc windowCost) (float64, bool) {
	switch wc.Method {
	case vendorCostLearned, vendorCostFallbackLearn, vendorCostManual:
		return wc.Factor, finite(wc.Factor)
	default:
		return 0, false
	}
}

// shareKey memoizes a priced slot per account within one call.
type shareKey struct {
	account string
	slot    shareSlot
}

// vendorModel is the model a vendor row is priced on.
func vendorModel(e usage.Event) string {
	if e.ProviderModel != "" {
		return e.ProviderModel
	}
	return e.Model
}

// vendorPricer resolves what pricing needs once per call: the price table, the
// currency factor and each distinct account, all read lazily so a call without
// vendor rows reads nothing.
type vendorPricer struct {
	s         *Service
	ctx       context.Context
	table     *pricing.Table
	factor    float64
	factorSet bool
	accounts  map[string]vendorAccountInfo
	plans     map[string]*subscriptionPlan
	// shares memoizes a row's window cost per (account, slot).
	shares map[shareKey]windowCost
	// viewer is whom rows are priced for (attachVendorCost only); evidence
	// memoizes, per account id, whether the viewer may see a factor's evidence.
	viewer   auth.Token
	evidence map[string]bool
	// readErr is the first failed read of a pricing input (price table,
	// price history, usage snapshot, credit readings, window index,
	// calibration rows). Pricing stays fail-soft and only logs it; the delete
	// snapshot checks it so it never freezes figures priced without their
	// inputs.
	readErr error
}

// noteReadErr keeps the first failed read of a pricing input (nil is none).
func (vp *vendorPricer) noteReadErr(err error) {
	if vp.readErr == nil {
		vp.readErr = err
	}
}

func (s *Service) newVendorPricer(ctx context.Context) *vendorPricer {
	return &vendorPricer{
		s: s, ctx: ctx, accounts: map[string]vendorAccountInfo{}, plans: map[string]*subscriptionPlan{},
		shares: map[shareKey]windowCost{}, evidence: map[string]bool{},
	}
}

// priceTable is the call's price table, read once.
func (vp *vendorPricer) priceTable() *pricing.Table {
	if vp.table == nil {
		var err error
		vp.table, err = vp.s.readPriceTable(vp.ctx)
		vp.noteReadErr(err)
	}
	return vp.table
}

// account resolves id, memoized.
func (vp *vendorPricer) account(id string) vendorAccountInfo {
	info, ok := vp.accounts[id]
	if !ok {
		info = vp.s.lookupVendorAccountForCost(vp.ctx, id)
		vp.accounts[id] = info
	}
	return info
}

// price looks model up for the account (a deleted account uses the
// vendor-agnostic lookup).
func (vp *vendorPricer) price(info vendorAccountInfo, model string) (pricing.Price, bool) {
	table := vp.priceTable()
	if info.found {
		return table.Lookup(info.acc.Vendor, model, info.acc.ModelPrefix)
	}
	return table.Lookup("", model, "")
}

// usdPerEUR is the configured currency factor (0 = unset), read once.
func (vp *vendorPricer) usdPerEUR() float64 {
	if !vp.factorSet {
		vp.factorSet = true
		if vp.s.settings != nil {
			if values, err := vp.s.settings.SystemSettings(vp.ctx); err == nil {
				vp.factor = CurrencyUsdPerEur(values)
			}
		}
	}
	return vp.factor
}

// vendorCostSums is the priced total of a set of vendor token buckets.
// Estimated is set once a subscription share (method learned,
// fallback_learned or manual) entered CostEUR or CostUSD; api-key cost is
// exact and leaves it unset.
type vendorCostSums struct {
	APIEquivUSD, CostEUR, CostUSD float64
	Unpriced                      int
	Estimated                     bool
}

// priceVendorBuckets prices token buckets (usage.Store.VendorTokenSums of q
// grouped by groupBy) and totals them per bucket Key. The tier of a bucket
// comes from its LongContext flag, not from its summed tokens. A bucket whose
// model has no price counts its requests as Unpriced; deleted accounts get the
// API-equivalent only, an api-key account also its cost, a subscription
// account its share of the plan fee by the same per-row rule as
// attachVendorCost, per (account, window) (EUR when a factor is set, else
// USD). A subscription bucket whose rows the rule prices differently by
// creation time (a credit plan, or rows without a window) is split at the
// instants where the price can change (splitSubscriptionBuckets).
func (s *Service) priceVendorBuckets(ctx context.Context, q usage.Query, groupBy string, buckets []usage.VendorTokenBucket) map[string]vendorCostSums {
	return s.newVendorPricer(ctx).priceBuckets(q, groupBy, buckets)
}

// priceBuckets is priceVendorBuckets on an existing pricer, so a caller that
// prices several sets of buckets reads each account, its prices and its
// usage snapshot once.
func (vp *vendorPricer) priceBuckets(q usage.Query, groupBy string, buckets []usage.VendorTokenBucket) map[string]vendorCostSums {
	out := map[string]vendorCostSums{}
	split := splitQueue{byAccount: map[string][]pricedBucket{}}
	for _, b := range buckets {
		sums := out[b.Key]
		vp.priceBucket(&sums, b, &split)
		out[b.Key] = sums
	}
	for _, id := range split.order {
		vp.splitSubscriptionBuckets(q, groupBy, vp.plan(vp.account(id)), split.byAccount[id], out)
	}
	return out
}

// splitQueue collects, per account in first-seen order, the subscription
// buckets whose rows the per-row rule prices differently by creation time.
type splitQueue struct {
	order     []string
	byAccount map[string][]pricedBucket
}

func (sq *splitQueue) add(pb pricedBucket) {
	id := pb.bucket.AccountID
	if _, seen := sq.byAccount[id]; !seen {
		sq.order = append(sq.order, id)
	}
	sq.byAccount[id] = append(sq.byAccount[id], pb)
}

// priceBucket adds bucket b to sums: its requests as Unpriced when its model
// has no price, else its API-equivalent and, by the account, its cost. A
// subscription bucket that spans slots is queued on split instead, its cost
// left to splitSubscriptionBuckets.
func (vp *vendorPricer) priceBucket(sums *vendorCostSums, b usage.VendorTokenBucket, split *splitQueue) {
	info := vp.account(b.AccountID)
	if !info.found && b.Snapshotted {
		vp.addSnapshotBucket(sums, b)
		return
	}
	price, ok := vp.price(info, b.ProviderModel)
	if b.StatedCostRows > 0 && isStatedCostRow(info, usage.Event{VendorCostUSD: &b.StatedCostUSD}) {
		// The vendor's stated sum is the cost (a bucket is all stated rows, see
		// usage.VendorTokenBucket); the table only still supplies the
		// API-equivalent, and an unpriced model is no unpriced request.
		if ok {
			sums.APIEquivUSD += price.CostUSDTier(bucketTokens(b), b.LongContext)
		}
		vp.addCost(sums, b.StatedCostUSD, vendorCostUnitUSD, false)
		return
	}
	if !ok {
		sums.Unpriced += b.Requests
		return
	}
	equiv := price.CostUSDTier(bucketTokens(b), b.LongContext)
	sums.APIEquivUSD += equiv
	switch {
	case !info.found:
	case info.acc.AuthType == routing.VendorAuthAPIKey:
		vp.addCost(sums, equiv, vendorCostUnitUSD, false)
	case info.acc.AuthType == routing.VendorAuthSubscription:
		vp.priceSubscriptionBucket(sums, info, pricedBucket{bucket: b, price: price}, equiv, split)
	}
}

// addSnapshotBucket adds the delete-snapshot sums of a bucket of a deleted
// account: the frozen API-equivalent and unpriced count (not for a
// stated-cost bucket), and the frozen cost
// in its own currency (converted by addCost like a live one).
func (vp *vendorPricer) addSnapshotBucket(sums *vendorCostSums, b usage.VendorTokenBucket) {
	sums.APIEquivUSD += b.SnapAPIEquivUSD
	if b.StatedCostRows == 0 {
		// a stated-cost bucket never counts an unpriced request (its cost is
		// the vendor's own), exactly like its live twin
		sums.Unpriced += int(b.SnapUnpricedRows)
	}
	if b.SnapCostRows > 0 {
		vp.addCost(sums, b.SnapCost, b.SnapCostUnit, b.SnapEstimated)
	}
}

// priceSubscriptionBucket adds a subscription bucket's share of the plan fee
// when all its rows fall in one slot, and queues it on split otherwise.
func (vp *vendorPricer) priceSubscriptionBucket(sums *vendorCostSums, info vendorAccountInfo, pb pricedBucket, equiv float64, split *splitQueue) {
	plan := vp.plan(info)
	if plan == nil {
		return
	}
	b := pb.bucket
	first := vp.slotFor(plan, b.FirstAt, b.WindowResetAt, b.WindowMinutes)
	if first != vp.slotFor(plan, b.LastAt, b.WindowResetAt, b.WindowMinutes) {
		split.add(pb)
		return
	}
	if wc := vp.share(plan, first); wc.Method != vendorCostNone {
		vp.addCost(sums, equiv*wc.perUSD(), wc.Currency, true)
	}
}

// pricedBucket is a token bucket with its model price.
type pricedBucket struct {
	bucket usage.VendorTokenBucket
	price  pricing.Price
}

func bucketTokens(b usage.VendorTokenBucket) pricing.Tokens {
	return pricing.Tokens{Input: b.InputTokens, Output: b.OutputTokens, CacheRead: b.CachedTokens, CacheWrite: b.CacheWriteTokens}
}

// bucketIdentity is what VendorTokenSums groups a bucket by, the delete
// snapshot parts included: one logical bucket of a live account whose rows
// partly carry a snapshot (a failed, retried delete) comes back as several.
func bucketIdentity(b usage.VendorTokenBucket) string {
	reset := int64(-1)
	if b.WindowResetAt != nil {
		reset = b.WindowResetAt.UnixNano()
	}
	return fmt.Sprintf("%s\x00%s\x00%s\x00%t\x00%d\x00%d\x00%t\x00%t\x00%s\x00%t", b.Key, b.AccountID, b.ProviderModel, b.LongContext, reset, b.WindowMinutes, b.StatedCostRows > 0, b.Snapshotted, b.SnapCostUnit, b.SnapEstimated)
}

// splitSubscriptionBuckets prices buckets of one subscription account whose
// rows span instants at which the per-row rule changes: for each boundary b
// at which some bucket's slot actually changes, it reads the same aggregate
// restricted to the account and to rows created in [b, latest row the
// aggregate saw], so the rows between two boundaries are the difference of
// two reads (exact, no time-precision edge) and each piece is priced at its
// own slot. These reads are not cached: one per such boundary per call. A
// failed read leaves these buckets at their API-equivalent (best effort, like
// every vendor total).
func (vp *vendorPricer) splitSubscriptionBuckets(q usage.Query, groupBy string, plan *subscriptionPlan, list []pricedBucket, out map[string]vendorCostSums) {
	bounds := vp.splitBounds(plan, list)
	from, ok := vp.splitReads(q, groupBy, plan, bounds, latestRow(list))
	if !ok {
		return
	}
	for _, pb := range list {
		sums := out[pb.bucket.Key]
		vp.priceSplitBucket(&sums, plan, pb, bounds, from)
		out[pb.bucket.Key] = sums
	}
}

// latestRow is the creation time of the latest row the buckets hold.
func latestRow(list []pricedBucket) time.Time {
	hi := list[0].bucket.LastAt
	for _, pb := range list[1:] {
		if pb.bucket.LastAt.After(hi) {
			hi = pb.bucket.LastAt
		}
	}
	return hi
}

// slotChanges reports whether bucket b's rows are priced differently on the
// two sides of bound; only such bounds cost a read.
func (vp *vendorPricer) slotChanges(plan *subscriptionPlan, b usage.VendorTokenBucket, bound time.Time) bool {
	return bound.After(b.FirstAt) && !bound.After(b.LastAt) &&
		vp.slotFor(plan, bound.Add(-time.Nanosecond), b.WindowResetAt, b.WindowMinutes) !=
			vp.slotFor(plan, bound, b.WindowResetAt, b.WindowMinutes)
}

// splitBounds are the plan's boundaries, ascending and without repeats, at
// which the slot of at least one bucket of list changes.
func (vp *vendorPricer) splitBounds(plan *subscriptionPlan, list []pricedBucket) []time.Time {
	var bounds []time.Time
	for _, bound := range vp.boundaries(plan) {
		if len(bounds) > 0 && bound.Equal(bounds[len(bounds)-1]) {
			continue
		}
		if vp.anySlotChanges(plan, list, bound) {
			bounds = append(bounds, bound)
		}
	}
	return bounds
}

func (vp *vendorPricer) anySlotChanges(plan *subscriptionPlan, list []pricedBucket, bound time.Time) bool {
	for _, pb := range list {
		if vp.slotChanges(plan, pb.bucket, bound) {
			return true
		}
	}
	return false
}

// splitReads reads, per bound, the account's buckets of rows created from
// that bound to hi, keyed by bucketIdentity. ok is false when a read failed
// (logged).
func (vp *vendorPricer) splitReads(q usage.Query, groupBy string, plan *subscriptionPlan, bounds []time.Time, hi time.Time) ([]map[string]usage.VendorTokenBucket, bool) {
	from := make([]map[string]usage.VendorTokenBucket, len(bounds))
	for k, b := range bounds {
		got, err := vp.s.usage.VendorTokenSums(vp.ctx, splitQuery(q, plan.info.acc.ID, b, hi), groupBy)
		if err != nil {
			log.Printf("portal: vendor token sums split for %q failed: %v", plan.info.acc.ID, err)
			return nil, false
		}
		from[k] = make(map[string]usage.VendorTokenBucket, len(got))
		for _, g := range got {
			from[k][bucketIdentity(g)] = g
		}
	}
	return from, true
}

// splitQuery restricts q to the account's rows created from bound on, and
// at most up to hi: rows recorded after the aggregate must not enter a split
// read, so it is capped at the latest row the aggregate saw.
func splitQuery(q usage.Query, accountID string, bound, hi time.Time) usage.Query {
	sq := q
	sq.AccountID = accountID
	if sq.TimeFrom.Before(bound) {
		sq.TimeFrom = bound
	}
	if sq.TimeTo.IsZero() || sq.TimeTo.After(hi) {
		sq.TimeTo = hi
	}
	return sq
}

// priceSplitBucket adds pb's cost to sums piecewise: the rows between two of
// its slot changes are the difference of the reads at those bounds, priced at
// the slot in force there.
func (vp *vendorPricer) priceSplitBucket(sums *vendorCostSums, plan *subscriptionPlan, pb pricedBucket, bounds []time.Time, from []map[string]usage.VendorTokenBucket) {
	b := pb.bucket
	id := bucketIdentity(b)
	// remaining holds the tokens of b's rows created at or after at.
	remaining, at := bucketTokens(b), b.FirstAt
	priceUntil := func(rest pricing.Tokens) {
		wc := vp.share(plan, vp.slotFor(plan, at, b.WindowResetAt, b.WindowMinutes))
		if wc.Method != vendorCostNone {
			vp.addCost(sums, pb.price.CostUSDTier(tokensMinus(remaining, rest), b.LongContext)*wc.perUSD(), wc.Currency, true)
		}
		remaining = rest
	}
	for k, bound := range bounds {
		if !vp.slotChanges(plan, b, bound) {
			continue
		}
		priceUntil(bucketTokens(from[k][id]))
		at = bound
	}
	priceUntil(pricing.Tokens{})
}

// tokensMinus is a - b per token kind.
func tokensMinus(a, b pricing.Tokens) pricing.Tokens {
	return pricing.Tokens{
		Input: a.Input - b.Input, Output: a.Output - b.Output,
		CacheRead: a.CacheRead - b.CacheRead, CacheWrite: a.CacheWrite - b.CacheWrite,
	}
}

// lookupVendorAccountForCost resolves one account, fail-soft: a missing
// routing store, a deleted account or a lookup error all read as not found.
func (s *Service) lookupVendorAccountForCost(ctx context.Context, id string) vendorAccountInfo {
	if s.routes == nil {
		return vendorAccountInfo{}
	}
	acc, err := s.routes.VendorAccountByID(ctx, id)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			log.Printf("portal: vendor cost account lookup failed for %q: %v", id, err)
		}
		return vendorAccountInfo{}
	}
	return vendorAccountInfo{acc: acc, found: true}
}
