// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"op-ai-gateway/internal/routing"
	"slices"
)

// REVERSE-ENGINEERED / update as vendors change.
//
// The curated per-vendor model catalog, kept in this ONE file so a refresh is a
// one-file change. It is deliberately SMALL: the handful of vendor-native public
// model ids users actually route to, not the vendor's full model list. Vendors
// rename, retire and add models without notice, and the subscription path in
// particular serves whatever the consumer plan currently exposes, so treat every
// id here as a best-effort snapshot to be re-verified (Milestone 5 spike), not a
// contract. This catalog is ONLY the create-time seed and the fallback: the
// vendor's real model list is discovered from the vendor itself when an account
// connects and on the explicit refresh (RefreshVendorAccountModels), and replaces
// these rows; a discovery that cannot be had leaves them in place. A change here
// only affects accounts created afterwards.
//
// The OpenAI set depends on the account's auth type, because the two auth types
// reach different backends: a subscription account is served by the Codex
// ChatGPT backend, which (as far as is known) does NOT serve gpt-4.1 or o3,
// while an api_key account talks to api.openai.com, which serves all four. Only
// the shared gpt-5 / gpt-5-mini are seeded on a subscription account, so that a
// working credential is never paired with a model its backend rejects. The
// api_key set also carries gpt-6-luna, the OpenAI Decisions model
// (routing.IsOpenAIDecisionModel, ADR-100): the listings offer it to the two
// decision endpoints beside the account's chat dialects, and a model refresh
// keeps it even when the vendor's listing omits it
// (withOpenAIDecisionModelRows). The ChatGPT backend has no Decisions
// endpoint, so a subscription account never gets it. The
// subscription set is the less certain of the two (VERIFY-LIVE: a plan may serve
// further codex-* ids that are not seeded until confirmed). Anthropic's OAuth
// Messages path and its api key serve the same ids, so its set does not vary.
var (
	openAISubscriptionModels = []string{"gpt-5", "gpt-5-mini"}
	openAIAPIKeyModels       = []string{"gpt-5", "gpt-5-mini", "gpt-4.1", "o3", "gpt-6-luna"}
	anthropicModels          = []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-4-5"}
)

// VendorCatalog returns the curated model set a new account of the given vendor
// and auth type (routing.VendorAuthSubscription or routing.VendorAuthAPIKey) is
// seeded with: OpenAI models are served over the OpenAI wire flavor, Anthropic
// models over the Anthropic one. The OpenAI set is narrower for a subscription
// account than for an api_key one (see the catalog comment above); the Anthropic
// set is the same for both.
//
// GatewayModel (what a caller asks the gateway for) is the vendor's own public
// model id and so is UpstreamModel: for an account with no model prefix the two
// coincide, which keeps the gateway a transparent pass-through (a client that
// already speaks "gpt-5" or "claude-sonnet-5-5" needs no renaming). They are
// separate columns in vendor_account_models because an account's ModelPrefix
// makes GatewayModel = prefix + UpstreamModel (relabelVendorModels applies it to
// this seed).
//
// AccountID is left empty (the store stamps it with the account being seeded).
// The result is a fresh slice the caller may modify; an unknown vendor or auth
// type yields an empty one.
func VendorCatalog(vendor, authType string) []routing.VendorAccountModel {
	if authType != routing.VendorAuthSubscription && authType != routing.VendorAuthAPIKey {
		return []routing.VendorAccountModel{}
	}
	var ids []string
	switch vendor {
	case routing.VendorOpenAI:
		ids = openAIAPIKeyModels
		if authType == routing.VendorAuthSubscription {
			ids = openAISubscriptionModels
		}
	case routing.VendorAnthropic:
		ids = anthropicModels
	default:
		// The preset vendors (OpenAI-compatible and native Gemini) intentionally seed
		// empty: model discovery fills their rows (RefreshVendorAccountModels).
		return []routing.VendorAccountModel{}
	}
	flavor, _ := vendorAPIFlavor(vendor)
	out := make([]routing.VendorAccountModel, 0, len(ids))
	for _, id := range ids {
		out = append(out, routing.VendorAccountModel{GatewayModel: id, UpstreamModel: id, APIFlavor: flavor})
	}
	// An OpenAI subscription account also seeds its gpt-image-2 image row, the
	// one a refresh adds back (withOpenAISubscriptionImageRow).
	return withOpenAISubscriptionImageRow(routing.VendorAccount{Vendor: vendor, AuthType: authType}, out)
}

// vendorAPIFlavor is the wire flavor a vendor's models are served over: OpenAI
// models over the OpenAI dialect, Anthropic ones over the Anthropic dialect, and
// every preset vendor (xai, openrouter, kilo, google, the Custom endpoint, and
// native Gemini, google_native) over the OpenAI dialect as well. It is shared by
// the static seed (VendorCatalog) and the discovered rows
// (RefreshVendorAccountModels), so the two cannot disagree. ok is false for a
// vendor with no flavor.
func vendorAPIFlavor(vendor string) (flavor string, ok bool) {
	switch vendor {
	case routing.VendorOpenAI:
		return routing.APIFlavorOpenAI, true
	case routing.VendorAnthropic:
		return routing.APIFlavorAnthropic, true
	}
	if routing.IsPresetVendor(vendor) {
		return routing.APIFlavorOpenAI, true
	}
	// A Copilot row's flavor is derived per model from its endpoints
	// (copilotAPIFlavor); the static default is the chat-completions dialect.
	if routing.IsCopilotVendor(vendor) {
		return routing.APIFlavorOpenAI, true
	}
	return "", false
}

// copilotAPIFlavor is the stored flavor of a Copilot model, derived from the
// endpoints it offers: anthropic when it takes /v1/messages, openai_responses when
// it takes /responses, decisions for the System One decision endpoints,
// openai_images for the image ones, else openai (chat completions). It is stored
// metadata; which upstream endpoint serves a request is decided at dispatch.
func copilotAPIFlavor(endpoints []string) string {
	has := func(e string) bool { return slices.Contains(endpoints, e) }
	switch {
	case has("/v1/messages"):
		return routing.APIFlavorAnthropic
	case has("/responses"):
		// The literal of inference.APIFlavorOpenAIResponses: portal's catalog layer
		// does not import inference for one stored string.
		return "openai_responses"
	case has("/chat/completions"):
		return routing.APIFlavorOpenAI
	case has("/v1/decisions"), has("/v1/systemone"):
		return routing.APIFlavorDecisions
	case has("/v1/images/generations"), has("/v1/images/edits"):
		return routing.APIFlavorOpenAIImages
	}
	return routing.APIFlavorOpenAI
}
