// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"log/slog"
	"net/http"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"strings"
	"time"
)

// GitHub Copilot answers a seat whose included allowance is used up, and that may
// not buy overage, with a plain-text 429 (body "quota exceeded") that carries the
// structured marker header below, for every model, wire, initiator and stream mode
// (captured 2026-12-23, #482). The retry-after headers hold the seconds until the
// allowance resets. Only the marker is matched: the body is free text.
const (
	hdrCopilotExceeded        = "X-Ratelimit-Exceeded"
	copilotQuotaExceededValue = "quota_exceeded"
	hdrCopilotQuotaRetryAfter = "X-Ratelimit-Quota-Exceeded-Retry-After"
)

// copilotQuotaExceeded reports whether h, the headers of a Copilot limit answer
// (429 or 402), carry the quota-exceeded marker: X-Ratelimit-Exceeded equal to
// quota_exceeded, case-insensitive and trimmed. Any other value, or none, is an
// ordinary limit answer.
func copilotQuotaExceeded(h http.Header) bool {
	return strings.EqualFold(strings.TrimSpace(h.Get(hdrCopilotExceeded)), copilotQuotaExceededValue)
}

// copilotQuotaExceededUsage is the usage snapshot (before the merge over the stored
// one) a recognised quota answer stands for: the allowance fully spent, no credits,
// and overage not available now (GitHub refused it, whatever the owner allowed).
// SpendResetAt is now plus the seconds in X-Ratelimit-Quota-Exceeded-Retry-After,
// else in Retry-After, and stays nil when neither is positive. Every other field is
// left unknown so the merge keeps the stored value (limit, used, windows).
func copilotQuotaExceededUsage(accountID string, h http.Header, now time.Time) routing.VendorAccountUsage {
	u := routing.VendorAccountUsage{
		AccountID:      accountID,
		FiveHourPct:    -1,
		WeeklyPct:      -1,
		SpendUnit:      "credits",
		SpendRemaining: "0",
		SpendUsedPct:   100,
		CreditStatus:   "none",
		Overage:        routing.VendorOverageNotPermitted,
		UpdatedAt:      now,
	}
	wait := provider.ParseRetryAfter(http.Header{"Retry-After": {h.Get(hdrCopilotQuotaRetryAfter)}}, now)
	if wait <= 0 {
		wait = provider.ParseRetryAfter(h, now)
	}
	if wait > 0 {
		reset := now.Add(wait)
		u.SpendResetAt = &reset
	}
	return u
}

// noteCopilotQuotaExceeded stores the exhausted snapshot of a recognised quota
// answer for target's account, merged over the stored one, synchronously: it runs
// before a group failover re-resolves, so the very next resolve skips the account
// for every model. Best-effort: a store failure is logged at Debug and never fails
// the request. It reports whether h was recognised.
func (s *Server) noteCopilotQuotaExceeded(target routing.Target, h http.Header) bool {
	if !routing.IsCopilotVendor(target.Vendor) || target.VendorAccountID == "" || !copilotQuotaExceeded(h) {
		return false
	}
	if s.Routes == nil {
		return true
	}
	ctx := context.Background()
	snapshot := copilotQuotaExceededUsage(target.VendorAccountID, h, time.Now().UTC())
	switch existing, found, err := s.Routes.VendorAccountUsageByID(ctx, target.VendorAccountID); {
	case err != nil:
		slog.Debug("copilot quota usage read for merge failed", "account", target.VendorAccountID, "err", err)
	case found:
		snapshot = routing.MergeVendorAccountUsage(existing, snapshot)
		// A kept reset that has already passed would read as a renewed allowance
		// (CopilotCreditsExhausted); an unknown reset keeps the block instead.
		if snapshot.SpendResetAt != nil && !snapshot.SpendResetAt.After(snapshot.UpdatedAt) {
			snapshot.SpendResetAt = nil
		}
		// Remaining 0 at 100 % means the whole limit is used: keep the card consistent.
		if snapshot.SpendLimit != "" {
			snapshot.SpendUsed = snapshot.SpendLimit
		}
	}
	if err := s.Routes.UpsertVendorAccountUsage(ctx, snapshot); err != nil {
		slog.Debug("copilot quota usage upsert failed", "account", target.VendorAccountID, "err", err)
	}
	return true
}
