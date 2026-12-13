// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"net/http"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/routing"
	"time"
)

// writeResolveErrorCaptured answers a resolve error of a request of apiFlavor and
// returns the exact bytes written, for the capture pipeline. It is
// writeCompletionErrorCaptured except for a Copilot credits refusal
// (routing.VendorCreditsExhaustedError, #481) with a known reset on the two coding
// client flavors, which gets the client's own limit block, as the vendor cost
// refusal does (writeVendorCostRefusal): the Anthropic Messages flavor the
// billing_error block Claude Code prints verbatim (writeLimitBlockedAs), the OpenAI
// Responses flavor the usage_limit_reached block with resets_at and the promo
// sentence the Codex CLI prints (writeCodexLimitBlockedAs), each with the code
// vendor_account.credits_exhausted, Retry-After and X-Should-Retry false. The
// unified and x-codex window headers stay behind the token's send_usage_limits
// opt-in, as in those writers. Without a known reset the blocks have nothing to
// state, so every flavor gets the error envelope. The reset reaches the error only
// for a principal entitled to the account's figures (the resolver's
// vendorUsageFiguresVisible), so the blocks never disclose one.
func writeResolveErrorCaptured(w http.ResponseWriter, token auth.Token, apiFlavor string, err error) []byte {
	ce, ok := vendorCreditsExhausted(err)
	if !ok || ce.ResetAt == nil {
		return writeCompletionErrorCaptured(w, err)
	}
	reading := LimitReading{Reset: *ce.ResetAt}
	message := vendorCreditsExhaustedMessage(ce)
	now := time.Now()
	switch apiFlavor {
	case inference.APIFlavorAnthropicMessages:
		tee := &bodyTee{ResponseWriter: w}
		writeLimitBlockedAs(tee, reading, routing.CodeVendorCreditsExhausted, message, now, token.SendUsageLimits)
		return tee.buf.Bytes()
	case inference.APIFlavorOpenAIResponses:
		tee := &bodyTee{ResponseWriter: w}
		writeCodexLimitBlockedAs(tee, reading, codexBlock{code: routing.CodeVendorCreditsExhausted, promo: "OP AI Gateway: " + message, message: message}, now, token.SendUsageLimits, token.CodexModelSwitchPrompt)
		return tee.buf.Bytes()
	default:
		return writeCompletionErrorCaptured(w, err)
	}
}

// bodyTee is a ResponseWriter that keeps a copy of the body it writes, so a writer
// that does not return its bytes can still feed the capture pipeline.
type bodyTee struct {
	http.ResponseWriter
	buf bytes.Buffer
}

func (t *bodyTee) Write(p []byte) (int, error) {
	t.buf.Write(p)
	return t.ResponseWriter.Write(p)
}
