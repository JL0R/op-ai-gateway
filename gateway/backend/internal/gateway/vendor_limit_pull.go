// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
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
// (provider.IsLimitStatus: 429 or 402, status; h its headers). It applies to a
// single account and to a group member alike, to Copilot only (other vendors'
// limit headers are scraped elsewhere):
//
//   - an answer carrying GitHub's quota-exceeded marker (copilotQuotaExceeded, the
//     captured "allowance exhausted" answer, #482) stores an exhausted usage
//     snapshot for the account at once (noteCopilotQuotaExceeded), so the next
//     resolve skips it and answers 429 credits_exhausted without waiting for a pull;
//   - every Copilot limit answer, marked or not, asks the portal for a throttled (at
//     most once per vendorGroupUsagePullInterval per account) and non-blocking
//     usage pull of the account (RequestVendorUsagePull), which confirms or corrects
//     the snapshot: a pull that shows credits lifts the block.
//
// The answer is logged at Info, at most once a minute per account, with the status,
// whether it was recognised as quota exceeded and the upstream's JSON error.code /
// error.type when the caller has them (code, typ: each at most 100 characters;
// never the message, the body or a header value).
func (s *Server) noteVendorLimitAnswer(target routing.Target, status int, code, typ string, h http.Header) {
	if !routing.IsCopilotVendor(target.Vendor) || target.VendorAccountID == "" {
		return
	}
	quota := s.noteCopilotQuotaExceeded(target, h)
	if s.Portal == nil {
		return
	}
	if s.claimVendorLimitLog(target.VendorAccountID, time.Now()) {
		slog.Info("copilot: upstream answered a limit; requesting a usage pull", "account", target.VendorAccountID, "status", status, "quota_exceeded", quota, "error_code", code, "error_type", typ)
	}
	s.Portal.RequestVendorUsagePull(target.VendorAccountID)
}

// noteVendorLimitError is noteVendorLimitAnswer for err when it is a vendor's
// limit answer (*provider.LimitError, with the code and type its client read);
// any other error is ignored.
func (s *Server) noteVendorLimitError(target routing.Target, err error) {
	var limit *provider.LimitError
	if err != nil && errors.As(err, &limit) {
		s.noteVendorLimitAnswer(target, limit.Status, limit.Code, limit.Type, limit.Header)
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
	s.noteVendorLimitAnswer(target, resp.StatusCode, code, typ, resp.Header)
}
