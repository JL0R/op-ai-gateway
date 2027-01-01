# Vendor cost and account name survive a vendor account delete (#595)

## Intent

Deleting a vendor account (Anbieter) keeps its `usage_events` rows, but today the portal
loses every figure that is resolved through the live account at read time: the vendor
cost (api-key cost, subscription share, Copilot stated cost), the account-aware
API-equivalent lookup and the account name. Past cost reports therefore change after the
fact. The user wants the history to stay as it was at the moment of the delete, and a
deleted provider to stay named, visibly (but quietly) marked as no longer existing.

## Goals

- After a vendor account is deleted, every one of its past rows, and every total, group
  and day bucket built from them, shows the same API-equivalent and vendor cost (amount,
  unit, method, estimate flag) that the live computation showed right before the delete.
- The row keeps the account's last name and shows it, muted, with a "deleted" hint.
- While an account exists nothing changes: cost and name stay live, read-time (ADR-126
  keeps learning, price-list changes keep repricing).

## Non-goals

- Recovering accounts deleted before this feature (nothing to recompute from).
- Changing the per-account vendor cost limits (ADR-127 `per_user`, `total`): they go with
  the account. The admin vendor **budget** (kind 2, across all accounts) does change, see
  "Budget" below.
- Storing cost at request time (rejected, see Approaches).
- A per-account cost report for a deleted account (the report is reached through the
  account, which is gone).

## Anti-goals

- A delete that silently loses history: if the snapshot cannot be written, the account is
  not deleted.
- Leaking a deleted personal account's name to people who could not see it before.
- Any per-request cost on the request hot path.

## Approaches (decided with the user)

1. **Store at write time, refresh on delete.** Rejected: the stored value is never shown
   while the account lives (live wins), is overwritten at delete anyway, and puts pricing
   (including the subscription factor's DB reads) on the request path plus a full-history
   backfill job.
2. **Snapshot on delete (chosen).** Same columns; filled only when an account is deleted,
   from the live read-time computation at that moment. Same user-visible result, no
   hot-path cost, no backfill.
3. Tombstone table keeping the account's pricing inputs: rejected earlier in the issue
   discussion in favour of values on the rows; it would keep repricing a dead account.

The first question settled: stored values are a **backup**, used only once the account
no longer exists ("Sicherung, live rechnen solange das Konto existiert").

## Design

### Schema (migration 172, both dialects, `addColumnIfMissing`)

New nullable/defaulted columns on `usage_events`, all `''`/`NULL` on every existing row:

| column | type | meaning |
|---|---|---|
| `account_name` | `text not null default ''` | the account's name at delete time |
| `account_owner_user_id` | `text not null default ''` | its owner at delete time (name visibility) |
| `account_deleted_at` | timestamp, nullable | set by the snapshot; non-NULL = the row's account was deleted and the snapshot columns are authoritative |
| `snap_api_equiv_usd` | `double precision`, nullable | API-equivalent at delete time; NULL = model was unpriced |
| `snap_vendor_cost` | `double precision`, nullable | vendor cost in `snap_vendor_cost_unit`, **before** EUR conversion; NULL = no cost (method none) |
| `snap_vendor_cost_unit` | `text not null default ''` | currency of `snap_vendor_cost` (`USD`, or the plan's currency) |
| `snap_vendor_cost_method` | `text not null default ''` | `api_price`, `learned`, `fallback_learned`, `manual`, `stated`, `none` |
| `snap_vendor_cost_factor` | `double precision`, nullable | the factor a subscription share used (tooltip) |

Exact column names are the builder's call; the semantics above are fixed. The amount is
stored in its own currency, not in EUR, so the EUR conversion keeps using the current
`currency_usd_per_eur` like every other row (the conversion is a display concern, not part
of the frozen history). No backfill of existing rows.

### Snapshot on delete

`portal.Service.DeleteVendorAccount`, after authorization and before
`routes.DeleteVendorAccount`:

1. Price every row of the account with the **same** code the read path uses
   (`vendorPricer`, viewer = system context so nothing is withheld; evidence is not
   stored), in batches by `created_at` so a large account does not load all rows at once.
2. Write the snapshot columns plus `account_name`, `account_owner_user_id`,
   `account_deleted_at = now` through a new usage-store method (SQLite, Postgres, the
   in-memory recorder).
3. Only if the snapshot succeeded, delete the account. If the snapshot fails, the delete
   fails (5xx) and nothing is deleted. If the delete itself fails after a successful
   snapshot, the snapshot is harmless: while the account exists the read path ignores it
   (see below), and a retried delete overwrites it.

**Rows recorded after the snapshot** (requests still in flight at the delete; routing is
not stopped first). Builder's-call decision, recorded here: right after a successful
delete, sweep again for rows of the account with `account_deleted_at is null`, priced with
the account data captured in memory before the delete; schedule one more in-process
sweep after the longest upstream request timeout. The remaining gap (a gateway restart
inside that window) is accepted and documented: such rows keep today's fallback. Because
a bucket may transiently mix snapshotted and unsnapshotted rows, the snapshotted state is
part of the `VendorTokenBucket` identity; unsnapshotted rows of a deleted account are
priced as today.

No code path hard-deletes a user today (no `delete from users`), so the
`vendor_accounts.owner_user_id ... on delete cascade` path is dormant and needs no hook;
the spec records this so a future user hard-delete adds the same snapshot call.

### Read path

- **Rows** (`priceRow`): when the account resolves, unchanged (live). When it does not and
  the row has `account_deleted_at`, use the snapshot: `APIEquivUSD = snap_api_equiv_usd`,
  `VendorCost`/`Unit`/`Method`/`Factor` from the snapshot (converted to EUR as today),
  no evidence. Without a snapshot (deleted before this feature): today's behaviour.
- **Totals, groups, days** (`VendorTokenSums` → `priceBucket`): buckets of a deleted
  account must not be repriced. The store also sums the snapshot columns per bucket
  (API-equivalent, cost per unit, count of unpriced / none rows, estimate flag when any
  method is a share), and `priceBucket` uses those sums when the account does not resolve
  and the bucket is snapshotted. Rows of one bucket are either all snapshotted or none
  (one account, one delete), so no mixing is needed; the builder may add the
  `account_deleted_at is not null` state to the bucket identity to make that explicit.
- **Budget** (decided with the user: "weiter zählen"). The snapshot sums live in the
  shared bucket pricer (`priceBucket`), so `loadVendorSpend` counts a deleted account's
  frozen vendor cost toward the admin vendor budget (ADR-127 kind 2) exactly as before the
  delete. Deleting an account therefore no longer frees budget (today it does, which is a
  loophole). ADR-127's text and any vendor-spend cache invalidation on delete follow.
- **Account name** (`attachUsageAccountNames`): live account → unchanged. Deleted account
  with a stored name → `AccountName = account_name` and a new `AccountDeleted = true`,
  visible to the stored former owner and to system admins only (the live rule's CM/member
  paths cannot be checked any more; withholding is the safe side). Others get the id only,
  plus `AccountDeleted = true` (knowing an id is dead leaks nothing).

### API

Usage row DTO gains `account_deleted` (bool, omitempty). `account_name` keeps its meaning
and is now also set for a deleted, snapshotted account when visible. Cost fields keep
their names; their values come from the snapshot for a deleted account. Documented in
`docs/architecture/reference/api-surface.md`.

### Portal UI

The Server/provider cell (`vendorServerLabel` and its consumers, e.g. the Activity table):
a deleted account renders its name (or the short id when the name is withheld) in the
muted text colour with a small "deleted" suffix/chip and a tooltip "This provider has
been deleted; figures are as of <date>". i18n for English and German ("gelöscht" /
"Dieser Anbieter wurde gelöscht; Werte Stand <Datum>"). No other layout changes.
Screenshots in README only if a captured screen shows a deleted account (it does not
today, so none).

### Docs

- New ADR-198 amending ADR-126 ("never stored" now has a second exception: the delete
  snapshot) and the §5.6 sentence "a deleted account gets the API-equivalent only", and
  amending ADR-127 (a deleted account's snapshotted spend keeps counting toward the admin
  vendor budget).
- Data model: columns and migration 172 row; the `usage_events` paragraph.
- External Vendor Accounts §5.6 and the delete section.

## Testing

- Store conformance tests for the snapshot write and the snapshot sums on SQLite **and
  Postgres** (DSN provisioned like CI) and the in-memory recorder.
- Migration 172 test (columns added, idempotent, existing rows untouched).
- Portal tests: api-key, subscription (learned and manual), Copilot stated-cost rows and
  an unpriced model, each compared before/after delete for rows, for stats/groups
  totals and for the admin vendor budget spend; a row recorded after the snapshot is
  caught by the post-delete sweep; snapshot failure aborts the delete; name visibility (owner, system admin, other
  user, CM of a shared account after delete); an account deleted before the feature keeps
  today's behaviour.
- Frontend tests for the deleted label and tooltip; `format:check`, lint, build.
- archtest (new store method / imports).

## Left to the builder

Column names, the batch size, whether the snapshot and delete share a DB transaction
(allowed, not required, given the ordering above), where the new store method lives, the
exact chip styling within the existing theme.
