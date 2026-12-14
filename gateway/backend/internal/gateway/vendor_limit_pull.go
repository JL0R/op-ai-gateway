// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"time"
)

// vendorLimitPeekBytes bounds the peek of a native upstream limit answer's body
// that reads its JSON error.code / error.type for the log line.
const vendorLimitPeekBytes = 2 << 10

// vendorLimitLogEvery is the shortest time between two Info lines for one account.
const vendorLimitLogEvery = time.Minute

// claimVendorLimitLog reports whether the Info line of account's limit answer is
// due, and marks it logged: a sustained 429 logs once a minute, not per request.
// The state lives on the Server (lazily created, usable at the zero value).
func (s *Server) claimVendorLimitLog(account string, now time.Time) bool {
	s.vendorLimitLogMu.Lock()
	defer s.vendorLimitLogMu.Unlock()
	if last, ok := s.vendorLimitLogLast[account]; ok && now.Sub(last) < vendorLimitLogEvery {
		return false
	}
	if s.vendorLimitLogLast == nil {
		s.vendorLimitLogLast = map[string]time.Time{}
	}
	s.vendorLimitLogLast[account] = now
	return true
}

// noteVendorLimitAnswer reacts to the upstream of target answering a limit
// (provider.IsLimitStatus: 429 or 402, status). The shape of a GitHub Copilot
// "allowance exhausted" answer is not known, so nothing decides on its body:
// every Copilot limit answer asks the portal for a throttled (at most once per
// vendorGroupUsagePullInterval per account) and non-blocking usage pull of the account (RequestVendorUsagePull). The pulled
// snapshot then lets the resolver skip an exhausted account and answer 429
// credits_exhausted. It applies to a single account and to a group member alike;
// other vendors are unchanged (their limit headers are scraped elsewhere). The
// answer is logged at Info, at most once a minute per account, with the status and
// the upstream's JSON error.code / error.type when the caller has them (code, typ:
// each at most 100 characters; never the message, the body or a header), so the
// real shape can be captured (#482).
func (s *Server) noteVendorLimitAnswer(target routing.Target, status int, code, typ string) {
	if !routing.IsCopilotVendor(target.Vendor) || target.VendorAccountID == "" || s.Portal == nil {
		return
	}
	if s.claimVendorLimitLog(target.VendorAccountID, time.Now()) {
		slog.Info("copilot: upstream answered a limit; requesting a usage pull", "account", target.VendorAccountID, "status", status, "error_code", code, "error_type", typ)
	}
	s.Portal.RequestVendorUsagePull(target.VendorAccountID)
}

// noteVendorLimitError is noteVendorLimitAnswer for err when it is a vendor's
// limit answer (*provider.LimitError, with the code and type its client read);
// any other error is ignored.
func (s *Server) noteVendorLimitError(target routing.Target, err error) {
	var limit *provider.LimitError
	if err != nil && errors.As(err, &limit) {
		s.noteVendorLimitAnswer(target, limit.Status, limit.Code, limit.Type)
	}
}

// noteNativeLimitAnswer is noteVendorLimitAnswer for a native passthrough answer
// resp of a limit status. For a Copilot target it first peeks at most
// vendorLimitPeekBytes of the unread body for the error code and type and puts what
// it read back in front of the rest, so the client still gets the whole body.
func (s *Server) noteNativeLimitAnswer(target routing.Target, resp *provider.ProxyResponse) {
	if !routing.IsCopilotVendor(target.Vendor) || target.VendorAccountID == "" || s.Portal == nil {
		return
	}
	var code, typ string
	if resp.Body != nil {
		orig := resp.Body
		head, _ := io.ReadAll(io.LimitReader(orig, vendorLimitPeekBytes))
		resp.Body = replayedBody{Reader: io.MultiReader(bytes.NewReader(head), orig), Closer: orig}
		code, typ = provider.UpstreamErrorCodeType(head)
	}
	s.noteVendorLimitAnswer(target, resp.StatusCode, code, typ)
}
