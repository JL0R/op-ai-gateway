// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/inference"
	"slices"
)

// openAIDecisionModels is the fixed allowlist of the OpenAI models that answer
// OpenAI Decisions (POST /v1/decisions) on api.openai.com (ADR-100). OpenAI
// Decisions went GA on 2026-10-22 with one model, gpt-6-luna. It is the ONLY
// source of a vendor decision verdict: there is no portal flag and no stored
// row, so a new decision model is a change to this set. Unexported and never
// handed out, so nothing can widen it at run time; IsOpenAIDecisionModel and
// OpenAIDecisionModelIDs read it.
var openAIDecisionModels = map[string]struct{}{
	"gpt-6-luna": {},
}

// IsOpenAIDecisionModel reports whether upstream, a model id as sent to
// api.openai.com, is an OpenAI Decisions model (openAIDecisionModels). The
// match is exact: no prefix, no case folding.
func IsOpenAIDecisionModel(upstream string) bool {
	_, ok := openAIDecisionModels[upstream]
	return ok
}

// OpenAIDecisionModelIDs returns the OpenAI Decisions model ids, sorted, in a
// fresh slice the caller may keep or modify.
func OpenAIDecisionModelIDs() []string {
	ids := make([]string, 0, len(openAIDecisionModels))
	for id := range openAIDecisionModels {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// IsVendorDecisionModel reports whether model row m of vendor account acc is a
// decision model, one a decision request (either endpoint) may be routed to:
// a row that answers OpenAI Decisions natively (IsVendorOpenAIDecisionsModel)
// or System One natively (IsVendorSystemOneModel). The gateway name never
// decides: a prefix renames a model, it does not make one.
func IsVendorDecisionModel(acc VendorAccount, m VendorAccountModel) bool {
	return IsVendorOpenAIDecisionsModel(acc, m) || IsVendorSystemOneModel(acc, m)
}

// IsVendorOpenAIDecisionsModel reports whether model row m of vendor account
// acc answers OpenAI Decisions (POST /v1/decisions) natively. Two backends do:
// an OpenAI API-KEY account (api.openai.com; a subscription account talks to
// the ChatGPT backend, which has none, and an Anthropic, Gemini or
// OpenAI-compatible preset account is another vendor's API, never the openai
// vendor id) whose row's UPSTREAM model, the id sent to OpenAI, is an OpenAI
// Decisions model (IsOpenAIDecisionModel); and a GitHub Copilot row whose
// catalog endpoints name /v1/decisions (a Copilot row is a decision model by
// its endpoints, not by an allowlist). It is the decision_openai verdict the
// resolver marks a target with (Target.VendorDecisionModel) and the listing
// flags (DecisionOpenAI).
func IsVendorOpenAIDecisionsModel(acc VendorAccount, m VendorAccountModel) bool {
	if IsCopilotVendor(acc.Vendor) {
		return slices.Contains(m.Endpoints, CopilotEndpointDecisions)
	}
	return isVendorDecisionAccount(acc) && IsOpenAIDecisionModel(m.UpstreamModel)
}

// IsVendorSystemOneModel reports whether model row m of vendor account acc
// answers System One (POST /v1/systemone) natively: a GitHub Copilot row whose
// catalog endpoints name /v1/systemone. No other vendor has a System One
// endpoint. It is the decision verdict the resolver marks a target with
// (Target.VendorSystemOneModel).
func IsVendorSystemOneModel(acc VendorAccount, m VendorAccountModel) bool {
	return IsCopilotVendor(acc.Vendor) && slices.Contains(m.Endpoints, CopilotEndpointSystemOne)
}

// isVendorDecisionAccount reports whether acc can serve a decision request at
// all, before its rows are read: an OpenAI api-key account (its decision
// models are an allowlist) or a GitHub Copilot account (its decision rows say
// so by their endpoints).
func isVendorDecisionAccount(acc VendorAccount) bool {
	return (acc.Vendor == VendorOpenAI && acc.AuthType == VendorAuthAPIKey) || IsCopilotVendor(acc.Vendor)
}

// isVendorDecisionEmulationAccount reports whether acc may serve a decision
// request by EMULATION for token (#380): an OpenAI SUBSCRIPTION account (the
// ChatGPT backend has no /v1/decisions, so its chat model answers the question
// instead) whose owner opted in (DecisionEmulation) asked by a token that opted
// in (DecisionsEmulation). Both opt-ins are required; either off keeps today's
// ADR-100 rule (no subscription account serves a decision request).
func isVendorDecisionEmulationAccount(acc VendorAccount, token auth.Token) bool {
	return acc.Vendor == VendorOpenAI && acc.AuthType == VendorAuthSubscription &&
		acc.DecisionEmulation && token.DecisionsEmulation
}

// IsVendorDecisionEmulationModel reports whether model row m of vendor account
// acc serves a decision request of token by emulation (#380): the account emulates
// decisions for token (both opt-ins, isVendorDecisionEmulationAccount) and the
// row's UPSTREAM model is an OpenAI Decisions model (IsOpenAIDecisionModel). It
// is the one rule the resolver (vendorAccountModelTarget) and the portal
// listings share, so a name is listed for the decision endpoints exactly when
// this token would be routed to it.
func IsVendorDecisionEmulationModel(acc VendorAccount, m VendorAccountModel, token auth.Token) bool {
	return isVendorDecisionEmulationAccount(acc, token) && IsOpenAIDecisionModel(m.UpstreamModel)
}

// isVendorDecisionRequest reports whether req is a decision request the vendor
// path may serve (ADR-100): a decision endpoint's flavor (coarse decisions,
// which both /v1/decisions and /v1/systemone fold to) with exactly the derived
// [any_decision] requirement both endpoints carry. It is the ONE capability
// list that opts into the vendor path; every other one stays self-hosted.
func isVendorDecisionRequest(req inference.Request, apiFlavor string) bool {
	return apiFlavor == APIFlavorDecisions &&
		len(req.RequiredCapabilities) == 1 &&
		req.RequiredCapabilities[0] == CapabilityAnyDecision
}

// vendorCapabilitiesEligible is the capability half of
// vendorAccountRoutingEligible: a request without a capability list, unless it
// is on the decisions or the images flavor (a decision or images endpoint
// always carries its requirement), a decision request
// (isVendorDecisionRequest), an images request (isVendorImagesRequest) or a
// fill-in-the-middle request (isVendorCompletionsRequest), which only a
// GitHub Copilot completion row serves (vendorAccountModelTarget refuses it on
// every other row and account).
func vendorCapabilitiesEligible(req inference.Request, apiFlavor string) bool {
	if len(req.RequiredCapabilities) == 0 {
		return apiFlavor != APIFlavorDecisions && apiFlavor != APIFlavorOpenAIImages
	}
	return isVendorDecisionRequest(req, apiFlavor) || isVendorImagesRequest(req, apiFlavor) || isVendorCompletionsRequest(req, apiFlavor)
}

// withVendorDecisionRoute turns an OpenAI api-key account's target into the
// target of a decision request for its decision model (ADR-100): the decisions
// flavor beside the chat ones, /v1/decisions passed through to the vendor's own
// endpoint and /v1/systemone translated to it, and the decision-model mark the
// gateway reads the verdicts from (a vendor target has no mapping rows). The
// kind stays vendor_openai, which is DecisionsPassthroughCapableKind.
func withVendorDecisionRoute(t Target) Target {
	t.APIFlavors = append(append([]string(nil), t.APIFlavors...), APIFlavorDecisions)
	t.DecisionsMode = EndpointModePassthrough
	t.SystemOneMode = EndpointModeTranslate
	t.VendorDecisionModel = true
	return t
}

// withVendorDecisionEmulation turns an OpenAI subscription account's target into
// the target of a decision request it serves by emulation (#380): the decisions
// flavor beside the chat one, both decision endpoints on the emulate route
// (EndpointModeEmulate, a route value only), and the emulation mark the gateway
// takes that route on without reading verdicts. VendorDecisionModel stays false:
// the account has no native decision endpoint to pass through or translate to.
func withVendorDecisionEmulation(t Target) Target {
	t.APIFlavors = append(append([]string(nil), t.APIFlavors...), APIFlavorDecisions)
	t.DecisionsMode = EndpointModeEmulate
	t.SystemOneMode = EndpointModeEmulate
	t.DecisionEmulated = true
	return t
}
