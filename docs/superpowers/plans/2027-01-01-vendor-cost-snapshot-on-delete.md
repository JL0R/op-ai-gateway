# Vendor Cost Snapshot on Account Delete Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** When a vendor account is deleted, freeze the live read-time API-equivalent, vendor cost and account name onto its `usage_events` rows, so history, totals and the admin vendor budget look exactly as before the delete, and the portal shows the deleted provider muted with a "deleted" hint.

**Architecture:** Migration 172 adds snapshot columns to `usage_events`. `portal.Service.DeleteVendorAccount` prices every row of the account with the existing `vendorPricer` and writes the snapshot before deleting (snapshot failure aborts the delete), then sweeps again right after and once more after a delay for rows recorded late. The read path stays live while the account resolves and falls back to the snapshot when it does not; `VendorTokenSums` carries snapshot sums so totals and the budget use them.

**Tech Stack:** Go (SQLite + Postgres through one `SQLiteStore` with a dialect, in-memory `usage.Recorder`), React + TypeScript portal (vitest, prettier).

**Spec:** `docs/superpowers/specs/2027-01-01-vendor-cost-snapshot-on-delete-design.md`

## Global Constraints

- Migration number **172**, name `usage_vendor_account_snapshot`, `addColumnIfMissing` on both dialects, no backfill, re-runnable.
- ADR number **198**; it amends ADR-126 and ADR-127.
- While the account resolves (`vendorAccountInfo.found`), nothing in the read path changes.
- Snapshot cost is stored **before** EUR conversion, in its own currency; display converts with the current `currency_usd_per_eur` as today.
- The deleted account name is visible only to the stored former owner and to system admins.
- Late sweep delay: `vendorDeleteLateSweepDelay = 10 * time.Minute` (several times `routing.vendorAccountDefaultTimeout` = 120 s).
- Repo-facing text (commits, docs, code comments) in English; no co-author trailer naming Claude; branch `feat/595-vendor-cost-snapshot-on-delete`.
- Before each push: `golangci-lint fmt --diff` and `golangci-lint run` per Go module, `go test ./...` incl. the Postgres leg (`OP_AI_GATEWAY_TEST_POSTGRES_DSN`), archtest; frontend `npm test`, `npm run lint`, `npm run build`, `npm run format:check`.

## Review Focus

1. A row recorded **after** the first snapshot pass (in-flight request) must end up snapshotted by the post-delete sweep — test in Task 3.
2. A bucket mixing snapshotted and unsnapshotted rows of one deleted account must not double-count or drop either part — test in Task 2 (identity) and Task 4 (pricing).
3. A subscription account in EUR with a learned share: the stored amount is the plan currency amount, and the displayed EUR figure equals the pre-delete one — test in Task 4.
4. A retried delete after a failed route delete must overwrite, not duplicate or skip, the snapshot — test in Task 3.
5. A CM / resource-group member who saw the name while the account lived gets **no** name after the delete (id + deleted flag only) — test in Task 5.

---

### Task 1: Migration 172 and the row snapshot in the store

**Files:**
- Modify: `gateway/backend/internal/store/migrate.go` (register `{version: 172, name: "usage_vendor_account_snapshot", up: migration172Up}` after 171; `migration172Up` next to `migration171Up`)
- Modify: `gateway/backend/internal/usage/recorder.go` (Event field, in-memory methods)
- Modify: `gateway/backend/internal/usage/recorder.go` Store interface (two methods)
- Modify: `gateway/backend/internal/store/sqlite_usage.go` (`usageEventColumns` + scan, two methods)
- Test: `gateway/backend/internal/store/migration172_usage_vendor_account_snapshot_test.go`, `gateway/backend/internal/store/usage_vendor_snapshot_conformance_test.go`, `gateway/backend/internal/usage/recorder_vendor_snapshot_test.go`

**Interfaces:**
- Produces (package `usage`):

```go
// AccountSnapshot is what a vendor account delete froze onto one row (ADR-198).
type AccountSnapshot struct {
	Name, OwnerUserID string
	DeletedAt         time.Time
	APIEquivUSD       *float64 // nil = the model was unpriced
	VendorCost        *float64 // in VendorCostUnit, before EUR conversion; nil = no cost
	VendorCostUnit    string   // "USD" or the plan currency; "" when VendorCost is nil
	VendorCostMethod  string   // api_price | learned | fallback_learned | manual | stated | none
	VendorCostFactor  *float64 // the subscription factor, tooltip only
}
// on Event:
AccountSnapshot *AccountSnapshot `json:"-"` // nil = never snapshotted

// RowSnapshot pairs an event id with its snapshot for WriteAccountSnapshots.
type RowSnapshot struct {
	EventID  string
	Snapshot AccountSnapshot
}
// Store interface additions:
// UnsnapshottedVendorRows lists the vendor spend rows (IsVendorSpendRow) of accountID with no
// snapshot yet, ordered by (created_at, id), strictly after the cursor (zero cursor = from the
// start), at most limit.
UnsnapshottedVendorRows(ctx context.Context, accountID string, afterCreated time.Time, afterID string, limit int) ([]Event, error)
// WriteAccountSnapshots sets the snapshot columns of each listed event, overwriting any earlier
// snapshot, in one transaction.
WriteAccountSnapshots(ctx context.Context, rows []RowSnapshot) error
```

- Columns (exact): `account_name text not null default ''`, `account_owner_user_id text not null default ''`, `account_deleted_at <dl.timestampType()> null`, `snap_api_equiv_usd double precision null`, `snap_vendor_cost double precision null`, `snap_vendor_cost_unit text not null default ''`, `snap_vendor_cost_method text not null default ''`, `snap_vendor_cost_factor double precision null`. `account_deleted_at` non-NULL ⇔ `Event.AccountSnapshot != nil`.
- Every other usage-event writer (Record/insert) leaves the columns at their defaults.

- [ ] **Step 1: Write the failing tests**
  - `TestMigration172AddsSnapshotColumns`: migrate to 171, insert a usage row, migrate to 172, assert the eight columns exist, the old row reads `AccountSnapshot == nil`; run `Migrate` twice → no error.
  - `TestConformanceAccountSnapshotRoundTrip` (SQLite + Postgres + Recorder, the repo's conformance harness): record three vendor rows of `va_a` (one api-key token row, one stated-cost non-token row, one unpriced) and one of `va_b`; `UnsnapshottedVendorRows(va_a, zero, "", 2)` returns the first two in (created_at, id) order, the cursor call returns the third; `WriteAccountSnapshots` for all three with `DeletedAt` at whole seconds UTC; reading the rows back through the normal row query yields equal snapshots (nil pointers preserved); `UnsnapshottedVendorRows(va_a, …)` is empty; `va_b` untouched; a second `WriteAccountSnapshots` with changed values overwrites.
- [ ] **Step 2: Run them and see them fail** — `cd gateway/backend && go test ./internal/store/ -run 'Migration172|AccountSnapshot' && go test ./internal/usage/ -run Snapshot` → compile errors / FAIL.
- [ ] **Step 3: Implement** migration, Event field, `usageEventColumns` + scan (a NULL `account_deleted_at` leaves the pointer nil), both SQL methods (keyset `where (e.created_at > ? or (e.created_at = ? and e.id > ?))`, spend-row predicate shared with `VendorTokenSums`), both Recorder methods.
- [ ] **Step 4: Run them and see them pass**, SQLite and with `OP_AI_GATEWAY_TEST_POSTGRES_DSN` set; then `go test ./internal/archtest/`.
- [ ] **Step 5: Commit** — `feat(store): usage_events snapshot columns for a deleted vendor account (#595)`.

### Task 2: Snapshot sums in `VendorTokenSums`

**Files:**
- Modify: `gateway/backend/internal/usage/query.go` (`VendorTokenBucket`)
- Modify: `gateway/backend/internal/store/sqlite_usage.go` (`VendorTokenSums`)
- Modify: `gateway/backend/internal/usage/recorder.go` (`vendorBucketID`, `newVendorBucketID`, `bucket`, `add`)
- Test: extend `gateway/backend/internal/store/usage_vendor_tokens_test.go` (conformance) and the Recorder twin.

**Interfaces:**
- Consumes: Task 1 columns / `Event.AccountSnapshot`.
- Produces, on `VendorTokenBucket`:

```go
// Snapshotted is part of the bucket identity: all rows carry a delete snapshot, or none.
Snapshotted bool
// With Snapshotted, SnapCostUnit and SnapEstimated are part of the identity too
// (SnapEstimated = method in learned|fallback_learned|manual).
SnapAPIEquivUSD  float64 // sum over rows with a non-NULL snap_api_equiv_usd
SnapUnpricedRows int64   // rows with a NULL snap_api_equiv_usd
SnapCost         float64 // sum of snap_vendor_cost in SnapCostUnit
SnapCostRows     int64   // rows with a non-NULL snap_vendor_cost
SnapCostUnit     string
SnapEstimated    bool
```

- [ ] **Step 1: Failing test** `TestConformanceVendorTokenSumsSnapshot`: account `va_a` with 2 snapshotted api-key rows (equiv 1.5 and 2.5, cost 1.5/2.5 USD), 1 snapshotted unpriced row, 1 unsnapshotted row, same model/day; `VendorTokenSums(q, "")` → exactly two `va_a` buckets: snapshotted one with `Requests 3, SnapAPIEquivUSD 4.0, SnapUnpricedRows 1, SnapCost 4.0, SnapCostRows 2, SnapCostUnit "USD", SnapEstimated false`, and the unsnapshotted one with `Requests 1, Snapshotted false` and zero snap sums; a snapshotted `learned` EUR row lands in a third bucket with `SnapEstimated true, SnapCostUnit "EUR"`; also with `groupBy = usage.VendorGroupDay`.
- [ ] **Step 2: Run, see it fail** — `go test ./internal/store/ -run VendorTokenSumsSnapshot`.
- [ ] **Step 3: Implement** — SQL adds `case when e.account_deleted_at is null then 0 else 1 end`, `e.snap_vendor_cost_unit` and the estimated case to select and GROUP BY, and the five sums (`coalesce(sum(...),0)`, `count(...)`, `sum(case when e.account_deleted_at is not null and e.snap_api_equiv_usd is null then 1 else 0 end)`); Recorder mirrors it.
- [ ] **Step 4: Run, see it pass** (SQLite, Postgres, Recorder).
- [ ] **Step 5: Commit** — `feat(usage): vendor token sums carry delete-snapshot sums (#595)`.

### Task 3: Snapshot on delete, with post-delete sweeps

**Files:**
- Create: `gateway/backend/internal/portal/service_vendor_snapshot.go`
- Modify: `gateway/backend/internal/portal/service_vendor_accounts.go` (`DeleteVendorAccount`)
- Modify: `gateway/backend/internal/portal/service_vendor_cost.go` (factor out the pre-conversion cost of a row)
- Test: `gateway/backend/internal/portal/service_vendor_snapshot_test.go`

**Interfaces:**
- Consumes: Task 1 `UnsnapshottedVendorRows`, `WriteAccountSnapshots`, `usage.AccountSnapshot`, `usage.RowSnapshot`.
- Produces:

```go
const vendorDeleteLateSweepDelay = 10 * time.Minute
const vendorSnapshotBatch = 500

// rowSnapshot is row's snapshot as the live read path prices it right now: the
// API-equivalent, and the vendor cost before EUR conversion (the same rowCost /
// stated-cost branch priceRow uses). info must be found.
func (vp *vendorPricer) rowSnapshot(info vendorAccountInfo, row usage.Row, deletedAt time.Time) usage.AccountSnapshot

// snapshotVendorAccount writes a snapshot onto every unsnapshotted spend row of
// info.acc, in batches of vendorSnapshotBatch, using vp (whose memoized plan and
// shares must already hold the account's pricing inputs).
func (s *Service) snapshotVendorAccount(ctx context.Context, vp *vendorPricer, info vendorAccountInfo, deletedAt time.Time) error

// Service field for tests:
afterFunc func(time.Duration, func()) // defaults to time.AfterFunc-based scheduling
```

- Flow in `DeleteVendorAccount` after authorization: build `vp := s.newVendorPricer(ctx)`, `info := vendorAccountInfo{acc: acc, found: true}`, seed `vp.accounts[acc.ID] = info`, `deletedAt := now().UTC().Truncate(time.Second)`; `snapshotVendorAccount` → on error return it (no delete, the handler answers 500); `routes.DeleteVendorAccount`; on success run `snapshotVendorAccount` once more synchronously (errors logged, not returned) and schedule one more after `vendorDeleteLateSweepDelay` on a background context (errors logged). The pricer `vp` is reused for both sweeps (its ctx is swapped to the background ctx for the late one); `Name = acc.Name`, `OwnerUserID = acc.OwnerUserID` on every snapshot.
- Refactor `priceRow` so it and `rowSnapshot` share one function for "amount, currency, method, factor before conversion"; `priceRow` behaviour is unchanged (existing tests stay green).
- Before the first pass, warm `vp` for a subscription account (`vp.plan(info)`), because the account's price history and usage readings cascade away with the delete. A late row whose slot was not memoized is priced with what the pricer still has (possibly method `none`); that is accepted and named in ADR-198.

- [ ] **Step 1: Failing tests** in `service_vendor_snapshot_test.go` (memory stores, the fixtures of `service_vendor_cost_test.go`):
  - `TestDeleteSnapshotsAPIKeyRows`: an api-key account with two priced rows and one unpriced; capture `ListUsage` cost fields before; delete; stored snapshots equal the captured `APIEquivUSD` and pre-conversion cost, method `api_price`, unpriced row `APIEquivUSD nil`, `Name`/`OwnerUserID` set.
  - `TestDeleteSnapshotsSubscriptionShare`: subscription account with an EUR plan price and a learned factor (use the calibration fixtures of `vendor_cost_calibration_test.go`); stored `VendorCostUnit "EUR"`, method `learned`, factor set.
  - `TestDeleteSnapshotsCopilotStatedCost`: Copilot subscription row with `VendorCostUSD` → method `stated`.
  - `TestDeleteAbortsWhenSnapshotFails`: a usage store whose `WriteAccountSnapshots` errors → `DeleteVendorAccount` returns an error, the account still resolves.
  - `TestDeleteSweepsLateRows`: stub `afterFunc` capturing the callback; after delete record one more row of the account; run the callback; the row is snapshotted with the same method.
  - `TestRetriedDeleteOverwritesSnapshot`: a routing store whose first `DeleteVendorAccount` fails; second call succeeds; each row has exactly one snapshot, `DeletedAt` of the second call.
- [ ] **Step 2: Run, see them fail** — `go test ./internal/portal/ -run 'DeleteSnapshots|DeleteAborts|DeleteSweeps|RetriedDelete'`.
- [ ] **Step 3: Implement** as above.
- [ ] **Step 4: Run, see them pass**; `go test ./internal/portal/ -run 'VendorCost|Vendor'` stays green.
- [ ] **Step 5: Commit** — `feat(portal): snapshot a vendor account's costs before deleting it (#595)`.

### Task 4: Read path uses the snapshot (rows, totals, budget)

**Files:**
- Modify: `gateway/backend/internal/portal/service_vendor_cost.go` (`priceRow`, `priceBucket`)
- Test: extend `service_vendor_snapshot_test.go`

**Interfaces:**
- Consumes: Task 1 `Event.AccountSnapshot`, Task 2 bucket fields, Task 3 delete flow.
- `priceRow`: `!info.found && row.AccountSnapshot != nil` → `APIEquivUSD = snap.APIEquivUSD`; when `snap.VendorCost != nil`, `toEURIfPossible(*snap.VendorCost, snap.VendorCostUnit, vp.usdPerEUR())`, `VendorCostMethod = snap.VendorCostMethod`, factor from the snapshot, no evidence. `info.found` → unchanged even if a snapshot exists.
- `priceBucket`: `!info.found && b.Snapshotted` → `APIEquivUSD += SnapAPIEquivUSD`, `Unpriced += SnapUnpricedRows`, and when `SnapCostRows > 0` `vp.addCost(sums, b.SnapCost, b.SnapCostUnit, b.SnapEstimated)`; an unsnapshotted bucket of a missing account keeps today's path; `info.found && b.Snapshotted` is priced live like any bucket (snapshot ignored). This covers stats, groups, days and `loadVendorSpend` (budget) at once; no spend-cache invalidation is needed because the values do not change at delete.

- [ ] **Step 1: Failing tests**:
  - `TestDeletedAccountRowsKeepCost`: for each of api-key, subscription (EUR, learned), Copilot stated, unpriced: `ListUsage` cost fields and `usage/stats` totals (`total_api_equiv_usd`, `total_vendor_cost_eur`, `total_vendor_cost_usd`, `vendor_unpriced_requests`, `total_vendor_cost_estimated`) and `usage/groups` by day are identical before and after delete.
  - `TestDeletedAccountBudgetSpendUnchanged`: admin vendor budget set for the user; `loadVendorSpend` before and after delete return the same amount.
  - `TestSnapshotIgnoredWhileAccountExists`: write a snapshot with bogus values onto rows of a live account; reads show the live values.
  - `TestAccountDeletedBeforeFeatureKeepsFallback`: rows of a missing account without snapshot → today's behaviour (method `none`).
- [ ] **Step 2: Run, see them fail.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run, see them pass** plus the whole `./internal/portal/` package.
- [ ] **Step 5: Commit** — `feat(portal): price a deleted vendor account from its delete snapshot (#595)`.

### Task 5: Deleted account name and flag on usage rows

**Files:**
- Modify: `gateway/backend/internal/usage/query.go` (`Row`)
- Modify: `gateway/backend/internal/portal/service.go` (`attachUsageAccountNames`, `visibleVendorAccountName` caller)
- Test: extend `gateway/backend/internal/portal/service_usage_account_name_test.go`

**Interfaces:**
- Produces on `usage.Row`: `AccountDeleted bool \`json:"account_deleted,omitempty"\`` and `AccountDeletedAt *time.Time \`json:"account_deleted_at,omitempty"\`` (for the tooltip date). Update the `AccountName` doc comment.
- Rule: account resolves → today's rule. Does not resolve and `AccountSnapshot != nil` → `AccountDeleted = true`, `AccountDeletedAt = &snap.DeletedAt`, `AccountName = snap.Name` only when `principal` is the stored `OwnerUserID` or a system admin (same system-admin check `visibleVendorAccountName` uses). Not resolving and no snapshot → unchanged (empty name, flag false).

- [ ] **Step 1: Failing test** `TestDeletedAccountNameVisibility`: after delete of a **shared** account: owner → name + flag; system admin → name + flag; a CM of the account and a resource-group member → flag, no name; an unrelated user → flag, no name. Also JSON of a row contains `"account_deleted":true`.
- [ ] **Step 2: Run, see it fail.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run, see it pass.**
- [ ] **Step 5: Commit** — `feat(portal): keep a deleted vendor account's name on its usage rows (#595)`.

### Task 6: Portal UI — muted deleted provider label

**Files:**
- Modify: `gateway/frontend/src/api/usage.ts` (row type + comment), `gateway/frontend/src/components/shared/vendorServerLabel.ts`, `gateway/frontend/src/components/shared/ServerLabelText.tsx`, `gateway/frontend/src/i18n.ts` (de + en), the `Translation` type file if keys are declared there
- Test: `gateway/frontend/src/components/shared/vendorServerLabel.test.ts`, `ServerLabelText` test (create beside it if none)

**Interfaces:**
- `ServerLabelRow` gains `account_deleted?: boolean; account_deleted_at?: string`. `ServerLabel` gains `deleted?: boolean`; `title` for a deleted account is the tooltip text.
- i18n keys: `vendorAccountDeleted` = `'deleted'` / `'gelöscht'`; `vendorAccountDeletedTooltip` = `'This provider has been deleted; figures are as of {date}.'` / `'Dieser Anbieter wurde gelöscht; Werte Stand {date}.'` — `{date}` formatted with the app's existing date formatter for the active locale. When the name is withheld, the tooltip is prefixed with the full account id on its own line.
- `ServerLabelText` renders a deleted label in the theme's secondary text colour (`text.secondary`), the suffix ` · {vendorAccountDeleted}` in the same muted style, with `title` — no other layout change.

- [ ] **Step 1: Failing tests**: `serverLabel` with `account_deleted: true, account_name: 'Team key'` → `{ text: 'OpenAI · Team key', deleted: true, title: <tooltip with date> }`; without name → short id text, `deleted: true`, title contains the full id and the tooltip; `ServerLabelText` renders the "gelöscht" suffix with the muted colour in German; a live row renders exactly as before.
- [ ] **Step 2: Run, see them fail** — `cd gateway/frontend && npx vitest run src/components/shared`.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `npm test`, `npm run lint`, `npm run build`, `npm run format:check` → all pass.
- [ ] **Step 5: Commit** — `feat(portal-ui): show a deleted vendor account muted with a deleted hint (#595)`.

### Task 7: Architecture docs

**Files:**
- Modify: `docs/architecture/09-architecture-decisions.md` (new ADR-198 at the end; "Amended by ADR-198" notes on ADR-126 and ADR-127)
- Modify: `docs/architecture/reference/data-model.md` (`usage_events` paragraph; migration 172 row; migration count in the history heading/anchors if it states one)
- Modify: `docs/architecture/cross-cutting/external-vendor-accounts.md` (§5.6 "a deleted account gets…" sentence; the delete description; budget paragraph)
- Modify: `docs/architecture/reference/api-surface.md` (`account_deleted`, `account_deleted_at`, `account_name` on usage rows; delete may answer 500 when the snapshot fails)

- [ ] **Step 1:** Write ADR-198 ("A vendor account delete freezes its read-time cost and name onto its usage rows"): context (#595), decision (snapshot on delete, live while the account exists, late sweeps, budget counts), rejected (write-time storage; tombstone table), consequences (restart gap in the late-sweep window; accounts deleted earlier stay unrecoverable; a future user hard-delete must call the snapshot).
- [ ] **Step 2:** Update the other three files; check every changed anchor link resolves (`grep` the new headings).
- [ ] **Step 3: Commit** — `docs: ADR-198 vendor cost snapshot on account delete (#595)`.

### Task 8: Finish the branch

- [ ] **Step 1:** Full verification per Global Constraints, plus the local `make sonar-gate` + branch findings in the background.
- [ ] **Step 2:** Fold any durable content of `docs/superpowers/` into `docs/architecture/`, delete `docs/superpowers/`, commit; `git diff --name-only main...HEAD | grep -c docs/superpowers` → `0`.
- [ ] **Step 3:** Merge `origin/main`, re-check migration (172) and ADR (198) numbers are still free, push over SSH, open the PR (closes #595, English, substantive commit body), enable Auto-fix.
