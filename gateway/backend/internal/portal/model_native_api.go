// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import "op-ai-gateway/internal/routing"

// The native wire values of ModelDTO.NativeAPI: the inbound endpoint the
// gateway forwards a model's request on without translating it, so a client
// that sends on it loses nothing (thinking, caching, server tools).
const (
	// WireMessages is the Anthropic Messages endpoint (/v1/messages).
	WireMessages = "messages"
	// WireResponses is the OpenAI Responses endpoint (/v1/responses).
	WireResponses = "responses"
	// WireChatCompletions is the OpenAI Chat Completions endpoint
	// (/v1/chat/completions).
	WireChatCompletions = "chat_completions"
	// NativeAPICompletions is the legacy OpenAI completions endpoint
	// (/v1/completions) the listing's api array advertises for fim rows. It is
	// never a model's native_api: the gateway translates nothing onto it.
	NativeAPICompletions = "completions"
)

// applicationNativeAPI is the native wire of a model a local application
// serves: Messages when its messages mode is passthrough (the body is relayed
// raw to the upstream's /v1/messages), else Responses when its responses mode
// is, else Chat Completions, the wire every other request is translated to.
func applicationNativeAPI(app routing.Application) string {
	switch {
	case app.MessagesMode == routing.EndpointModePassthrough:
		return WireMessages
	case app.ResponsesMode == routing.EndpointModePassthrough:
		return WireResponses
	default:
		return WireChatCompletions
	}
}

// vendorNativeAPI is the native wire of model m of vendor account acc, read off
// the target the resolver dispatches it on: an Anthropic account (API key or
// subscription) relays Messages raw, an OpenAI account (API key or ChatGPT
// subscription) relays Responses raw, a native Gemini or OpenAI-compatible
// account is translate-only and so served as Chat Completions, and a GitHub
// Copilot row is served on its own endpoints (routing.CopilotChatWire, the rule
// its dispatch target is built from). "" for a Copilot row without a chat
// endpoint and for a vendor this does not know.
func vendorNativeAPI(acc routing.VendorAccount, m routing.VendorAccountModel) string {
	switch {
	case routing.IsCopilotVendor(acc.Vendor):
		switch routing.CopilotChatWire(m) {
		case routing.CopilotEndpointMessages:
			return WireMessages
		case routing.CopilotEndpointResponses:
			return WireResponses
		case routing.CopilotEndpointChat:
			return WireChatCompletions
		}
		return ""
	case acc.Vendor == routing.VendorAnthropic:
		return WireMessages
	case acc.Vendor == routing.VendorOpenAI:
		return WireResponses
	case routing.IsNativeGeminiVendor(acc.Vendor), routing.IsOpenAICompatibleVendor(acc.Vendor):
		return WireChatCompletions
	}
	return ""
}

// foldNativeAPI folds the native wires of every backend a listed name can reach
// (its mappings, a group's offerable members, a vendor model of the same name)
// into the one the name advertises: that wire when all of them share it, ""
// when they disagree, when one is unknown, or when there are none. A name whose
// backend can differ per request is then sent on Chat Completions by clients,
// which the gateway translates for every backend.
func foldNativeAPI(wires []string) string {
	if len(wires) == 0 || wires[0] == "" {
		return ""
	}
	for _, w := range wires[1:] {
		if w != wires[0] {
			return ""
		}
	}
	return wires[0]
}
