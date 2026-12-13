// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"fmt"
	"math/big"
	"op-ai-gateway/internal/inference"
	"slices"
	"strings"
	"time"
)

// The Copilot upstream endpoints the gateway can serve. These are literal
// copies of vendorauth.CopilotServableEndpoints (routing cannot import
// vendorauth); a portal test pins the two against drift.
// REVERSE-ENGINEERED / VERIFY-LIVE.
const (
	CopilotEndpointMessages          = "/v1/messages"
	CopilotEndpointResponses         = "/responses"
	CopilotEndpointChat              = "/chat/completions"
	CopilotEndpointDecisions         = "/v1/decisions"
	CopilotEndpointSystemOne         = "/v1/systemone"
	CopilotEndpointImagesGenerations = "/v1/images/generations"
	CopilotEndpointImagesEdits       = "/v1/images/edits"
)

// CopilotStaticHeaders is the five static Copilot request headers at their
// default versions: a literal copy of vendorauth.CopilotHeaders{}.Static()
// (routing cannot import vendorauth; a portal test pins the copy). The
// dispatch layer overrides the versions from the operator setting.
// REVERSE-ENGINEERED / VERIFY-LIVE.
func CopilotStaticHeaders() map[string]string {
	return map[string]string{
		"Editor-Version":         "vscode/1.150.0",
		"Editor-Plugin-Version":  "copilot-chat/0.78.0",
		"Copilot-Integration-Id": "vscode-chat",
		"User-Agent":             "GitHubCopilotChat/0.78.0",
		"Openai-Intent":          "conversation-panel",
	}
}

// CopilotRowServedFlavors is the one rule the resolver and the model listing
// share for the flavors a Copilot model row is served under. A row with any
// chat endpoint (messages, responses, chat completions) serves both inbound
// dialects, the other one by translation; a decision endpoint (/v1/decisions
// or /v1/systemone) adds the decisions flavor, under which both decision
// endpoints are served, the other one by translation (copilotDecisionTarget);
// image endpoints add their own flavors. A row with no servable endpoint
// serves nothing.
func CopilotRowServedFlavors(m VendorAccountModel) []string {
	var flavors []string
	if copilotHasChatEndpoint(m) {
		flavors = append(flavors, APIFlavorOpenAI, APIFlavorAnthropic)
	}
	if copilotHasDecisionEndpoint(m) {
		flavors = append(flavors, APIFlavorDecisions)
	}
	return flavors
}

// copilotHasDecisionEndpoint reports whether a Copilot row answers either
// decision wire natively. It reads the same endpoints IsVendorDecisionModel
// does for a Copilot account, so the listing and the resolver agree.
func copilotHasDecisionEndpoint(m VendorAccountModel) bool {
	return slices.Contains(m.Endpoints, CopilotEndpointDecisions) || slices.Contains(m.Endpoints, CopilotEndpointSystemOne)
}

func copilotHasChatEndpoint(m VendorAccountModel) bool {
	return copilotChatWire(m) != ""
}

// copilotChatWire is the native chat wire of a Copilot model row: Messages,
// else Responses, else Chat Completions, and "" for a row with none. It is the
// one rule both copilotHasChatEndpoint (the listing) and copilotChatTarget (the
// resolver) read, so the two cannot disagree on whether a row serves chat.
func copilotChatWire(m VendorAccountModel) string {
	for _, ep := range []string{CopilotEndpointMessages, CopilotEndpointResponses, CopilotEndpointChat} {
		if slices.Contains(m.Endpoints, ep) {
			return ep
		}
	}
	return ""
}

// copilotChatTarget builds the dispatch target of a Copilot model row for a
// chat request, on the row's own native wire (the routing table is the row's
// Endpoints, never its stored API flavor): Messages, else Responses, else
// Chat Completions. The inbound dialect equal to the native wire is relayed by
// passthrough, any other is translated. The target has no Endpoint: the host
// is the account's, substituted at dispatch. ok is false for a row with no
// chat endpoint (copilotChatWire, the rule the listing shares).
func copilotChatTarget(acc VendorAccount, m VendorAccountModel, model, apiFlavor, fineFlavor string) (Target, bool) {
	t := copilotCommonTarget(acc, m, model, apiFlavor)
	t.APIFlavors = []string{APIFlavorOpenAI, APIFlavorAnthropic}
	switch copilotChatWire(m) {
	case CopilotEndpointMessages:
		t.Provider = ProviderVendorAnthropic
		if fineFlavor == inference.APIFlavorAnthropicMessages {
			t.MessagesMode = EndpointModePassthrough
		}
	case CopilotEndpointResponses:
		t.Provider = ProviderVendorOpenAISubscription
		if fineFlavor == inference.APIFlavorOpenAIResponses {
			t.ResponsesMode = EndpointModePassthrough
		}
	case CopilotEndpointChat:
		t.Provider = ProviderVendorOpenAI
		t.OpenAIPathPrefix = OpenAIPathPrefixNone
	default:
		return Target{}, false
	}
	return t, true
}

// copilotCommonTarget is the part every Copilot target shares: the route and
// model names, the account's attribution, the subscription mark (the bearer and
// the API host are resolved at dispatch) and the static Copilot headers. No
// Endpoint, no APIToken, no masquerade.
func copilotCommonTarget(acc VendorAccount, m VendorAccountModel, model, apiFlavor string) Target {
	return Target{
		RouteID:                     vendorRoutePrefix + acc.ID + ":" + model,
		Model:                       model,
		ProviderModel:               m.UpstreamModel,
		Timeout:                     vendorAccountDefaultTimeout,
		APIFlavor:                   apiFlavor,
		Vendor:                      VendorGitHubCopilot,
		VendorAccountID:             acc.ID,
		VendorAccountOwnerUserID:    acc.OwnerUserID,
		VendorShareUsageWithMembers: acc.ShareUsageWithMembers,
		Subscription:                true,
		ExtraHeaders:                CopilotStaticHeaders(),
	}
}

// copilotDecisionTarget builds the dispatch target of a Copilot decision row
// for a decision request (either endpoint), on the OpenAI-compatible client
// with no path prefix (the decision paths are absolute: {api}/v1/decisions and
// {api}/v1/systemone). A row that answers OpenAI Decisions natively
// (IsVendorOpenAIDecisionsModel) takes the OpenAI api-key account's decision
// route (withVendorDecisionRoute: /v1/decisions passed through, /v1/systemone
// translated to it, ADR-100); a row that answers System One natively
// (IsVendorSystemOneModel) passes /v1/systemone through (ADR-097) and
// translates /v1/decisions to it with ADR-098's translator. The two verdict
// marks are what the gateway's decisionVerdicts reads, so its post-resolve
// route settles to exactly these modes. ok is false for a row with neither
// decision endpoint.
func copilotDecisionTarget(acc VendorAccount, m VendorAccountModel, model, apiFlavor string) (Target, bool) {
	decisions, systemOne := IsVendorOpenAIDecisionsModel(acc, m), IsVendorSystemOneModel(acc, m)
	if !decisions && !systemOne {
		return Target{}, false
	}
	t := copilotCommonTarget(acc, m, model, apiFlavor)
	t.Provider = ProviderVendorOpenAI
	t.OpenAIPathPrefix = OpenAIPathPrefixNone
	if decisions {
		t = withVendorDecisionRoute(t)
	} else {
		t.APIFlavors = []string{APIFlavorDecisions}
		t.DecisionsMode = EndpointModeTranslate
	}
	if systemOne {
		t.SystemOneMode = EndpointModePassthrough
		t.VendorSystemOneModel = true
	}
	return t, true
}

// CopilotCreditsExhausted reports whether a Copilot account's included credits
// are used up, so the resolver must skip it. It is true iff the account is a
// Copilot account with a usage snapshot (hasUsage) whose spend is at or past the
// limit (SpendUsedPct >= 100, or SpendRemaining parsing to <= 0), whose credit
// status is not "unlimited", whose reset date has not passed (a snapshot older
// than its reset counts as renewed until the next pull replaces it; an unknown
// reset keeps the block), and for which billed overage is not an option: the
// owner has not allowed it, or GitHub does not permit it.
func CopilotCreditsExhausted(acc VendorAccount, u VendorAccountUsage, hasUsage bool, now time.Time) bool {
	if !IsCopilotVendor(acc.Vendor) || !hasUsage || u.CreditStatus == "unlimited" {
		return false
	}
	if u.SpendResetAt != nil && !now.Before(*u.SpendResetAt) {
		return false
	}
	spent := u.SpendUsedPct >= 100
	if !spent {
		if rem, ok := new(big.Rat).SetString(strings.TrimSpace(u.SpendRemaining)); ok && rem.Sign() <= 0 {
			spent = true
		}
	}
	if !spent {
		return false
	}
	return !acc.AllowOverage || u.Overage == VendorOverageNotPermitted
}

// A usage-store error here fails the request (as the adjacent model-row read
// does) and is deliberately NOT fail-open: treating an unreadable snapshot as "not
// exhausted" could route into billed overage the owner did not allow.
//
// copilotAccountExhausted reads the account's usage snapshot and applies
// CopilotCreditsExhausted; only a Copilot account costs a store read.
func (r *Resolver) copilotAccountExhausted(ctx context.Context, acc VendorAccount, now time.Time) (VendorAccountUsage, bool, error) {
	if !IsCopilotVendor(acc.Vendor) {
		return VendorAccountUsage{}, false, nil
	}
	u, found, err := r.store.VendorAccountUsageByID(ctx, acc.ID)
	if err != nil {
		return VendorAccountUsage{}, false, fmt.Errorf("resolve copilot account usage: %w", err)
	}
	return u, CopilotCreditsExhausted(acc, u, found, now), nil
}
