# Spec: per-mapping "drop the first edit image" workaround (sd-server)

## Problem

On the operator's stable-diffusion.cpp sd-server build (sd-master-88411ef, 2026-09-24),
`POST /v1/images/edits` returns as its FIRST `data` item the source image in poor quality;
only items 2..n are real edits. No upstream issue or fix names this (research note in the
session notes folder). Upstream master changed the edit path a lot since (#2167, DGL #2396,
#2603); whether a newer build is affected is unknown.

## Decision

A per-mapping boolean switch, default off:

- Go field `routing.ModelMapping.ImageEditDropFirst bool`
- column `model_mappings.image_edit_drop_first integer not null default 0` (new migration 153,
  sqlite + postgres via the dialect seam, re-runnable via addColumnIfMissing)
- JSON `image_edit_drop_first` on the portal mapping DTOs (response: bool; create: bool;
  partial update: *bool, omitted = unchanged)
- portal mapping editor checkbox, DE + EN i18n

It is an operator-owned config column (like `status` / `app_model_name`), NOT a metric:
it is outside the `metrics_locked` group and no probe/benchmark writer touches it.

## Behavior (gateway, `/v1/images/edits` only)

Applies when ALL hold:
1. the request is an image edit (`endpointImagesEdit`) — generations are untouched;
2. the resolved target's mapping (`target.RouteID` = mapping id) has `ImageEditDropFirst`;
3. the target is self-hosted: `target.Vendor == ""` (not GitHub Copilot) and not an
   sglang_omni target;
4. the client's `n` is absent (treated as 1) or a base-10 integer >= 1 (surrounding
   whitespace trimmed). Any other `n` (non-integer, <= 0) → the workaround does NOT apply and
   the form is relayed as today (the upstream answers it).

Request side: the multipart form is rebuilt with `n = min(k+1, 8)` where k is the client's n
(1 when absent); a missing `n` field is ADDED. All other parts are relayed as they are
(model rewrite and mask conversion still apply as today). 8 is sd-server's max batch.

Response side (2xx only; a non-2xx keeps today's error relay):
- the body is read whole (bounded by a cap; past the cap → treated as a copy error the same
  way the existing buffered relays do), parsed as JSON;
- if `data` is an array with >= 2 items, `data[0]` is removed; every other top-level field is
  kept unchanged (key order not significant, values byte-preserved via json.RawMessage);
- if `data` has < 2 items, or the body is not a JSON object with a `data` array, the body is
  relayed unchanged (never answer an empty result because of the workaround);
- consequence for k = 8: 8 are requested, 7 delivered (documented).

Usage / capture:
- `BillingQuantity` = number of images DELIVERED to the client (after the drop);
- capture records the client's original request bytes and the body actually written;
- one Debug log line with requested n, sent n, upstream item count, delivered count.

The built-in image MCP server and the portal chat use this same route and therefore inherit
the behavior without changes.

## Non-goals

- No change to `/v1/images/generations`, to the async sd-server endpoints, or to non-sd-server
  targets.
- No automatic detection of affected sd-server builds.

## Docs

Fold into `docs/architecture/`: the mapping field (routing-and-model-selection, data model +
HTTP API reference), the edit-relay behavior (compatibility-and-inference), and the reason
(sd-server first-image defect on build 88411ef).
