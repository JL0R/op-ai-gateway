// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"errors"
	"log/slog"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
)

// noteVendorLimitAnswer reacts to the upstream of target answering a limit
// (provider.IsLimitStatus: 429 or 402, status). The shape of a GitHub Copilot
// "allowance exhausted" answer is not known, so nothing is read from its body:
// every Copilot limit answer asks the portal for an immediate, throttled and
// non-blocking usage pull of the account (RequestVendorUsagePull). The pulled
// snapshot then lets the resolver skip an exhausted account and answer 429
// credits_exhausted. It applies to a single account and to a group member alike;
// other vendors are unchanged (their limit headers are scraped elsewhere). The
// answer is logged once at Info with the status only: no body is at hand on
// these paths, and never a header.
func (s *Server) noteVendorLimitAnswer(target routing.Target, status int) {
	if !routing.IsCopilotVendor(target.Vendor) || target.VendorAccountID == "" || s.Portal == nil {
		return
	}
	slog.Info("copilot: upstream answered a limit; requesting a usage pull", "account", target.VendorAccountID, "status", status)
	s.Portal.RequestVendorUsagePull(target.VendorAccountID)
}

// noteVendorLimitError is noteVendorLimitAnswer for err when it is a vendor's
// limit answer (*provider.LimitError); any other error is ignored.
func (s *Server) noteVendorLimitError(target routing.Target, err error) {
	var limit *provider.LimitError
	if err != nil && errors.As(err, &limit) {
		s.noteVendorLimitAnswer(target, limit.Status)
	}
}
