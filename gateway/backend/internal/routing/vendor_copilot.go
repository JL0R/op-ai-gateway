// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"op-ai-gateway/internal/auth"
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

// CopilotEndpointCompletions is the marker endpoint a Copilot completion
// model (capabilities.type "completion", ghost text) is stored with: a literal
// copy of vendorauth.CopilotEndpointCompletions, pinned by the same portal
// test. It is not one of the servable chat endpoints above: the row is served
// only on the gateway's POST /v1/completions, by the proxy host's
// /v1/engines/{model}/completions. REVERSE-ENGINEERED / VERIFY-LIVE.
const CopilotEndpointCompletions = "/v1/completions"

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
// an image endpoint (/v1/images/generations or /v1/images/edits) adds the
// openai_images flavor, under which each images endpoint is served only for
// a row that lists it (copilotImageEndpoint). A row with no servable endpoint
// serves nothing.
func CopilotRowServedFlavors(m VendorAccountModel) []string {
	var flavors []string
	if copilotHasChatEndpoint(m) {
		flavors = append(flavors, APIFlavorOpenAI, APIFlavorAnthropic)
	}
	if copilotHasDecisionEndpoint(m) {
		flavors = append(flavors, APIFlavorDecisions)
	}
	if vendorRowServesImages(m, CapabilityImage) || vendorRowServesImages(m, CapabilityImageEdit) {
		flavors = append(flavors, APIFlavorOpenAIImages)
	}
	return flavors
}

// copilotImageEndpoint is the Copilot endpoint that serves an images request
// of capability: /v1/images/generations for image (a generation),
// /v1/images/edits for image_edit (an edit), "" for any other capability.
func copilotImageEndpoint(capability string) string {
	switch capability {
	case CapabilityImage:
		return CopilotEndpointImagesGenerations
	case CapabilityImageEdit:
		return CopilotEndpointImagesEdits
	default:
		return ""
	}
}

// vendorRowServesImages reports whether a vendor row lists the images
// endpoint of capability (copilotImageEndpoint). An image row's
// capabilities are its endpoints: an edit is served only by a row that lists
// /v1/images/edits, never derived from the generation endpoint.
func vendorRowServesImages(m VendorAccountModel, capability string) bool {
	ep := copilotImageEndpoint(capability)
	return ep != "" && slices.Contains(m.Endpoints, ep)
}

// IsVendorImageModel reports whether model row m of vendor account acc serves
// an images request of capability (image: POST /v1/images/generations,
// image_edit: POST /v1/images/edits) on the vendor path. Only a GitHub Copilot
// row or an OpenAI subscription row does, and only for the images endpoint its
// catalog lists (vendorRowServesImages); no other vendor account serves images
// on the vendor path. It is the one rule the resolver (vendorAccountModelTarget,
// copilotImageTarget, openAISubscriptionImageTarget) and the listing's image
// and image_edit flags share.
func IsVendorImageModel(acc VendorAccount, m VendorAccountModel, capability string) bool {
	return (IsCopilotVendor(acc.Vendor) || IsOpenAISubscriptionAccount(acc)) && vendorRowServesImages(m, capability)
}

// isVendorImagesRequest reports whether req is an images request the vendor
// path may serve: the openai_images flavor (both images endpoints fold to it)
// with exactly one images capability, the one each images endpoint derives
// from its own identity -- image for /v1/images/generations, image_edit for
// /v1/images/edits. Any other list on the images flavor stays self-hosted.
func isVendorImagesRequest(req inference.Request, apiFlavor string) bool {
	return apiFlavor == APIFlavorOpenAIImages &&
		len(req.RequiredCapabilities) == 1 &&
		copilotImageEndpoint(req.RequiredCapabilities[0]) != ""
}

// copilotImageTarget builds the dispatch target of a Copilot image row for an
// images request of capability, on the OpenAI-compatible client with no path
// prefix (the images paths are absolute: {api}/v1/images/generations and
// {api}/v1/images/edits, chosen by the gateway's images endpoint). It serves
// the openai_images flavor only, by passthrough: the images relay has no
// endpoint mode and no translation. ok is false for a row that does not list
// the capability's endpoint (IsVendorImageModel).
func copilotImageTarget(acc VendorAccount, m VendorAccountModel, model, apiFlavor, capability string) (Target, bool) {
	if !IsVendorImageModel(acc, m, capability) {
		return Target{}, false
	}
	t := copilotCommonTarget(acc, m, model, apiFlavor)
	t.Provider = ProviderVendorOpenAI
	t.OpenAIPathPrefix = OpenAIPathPrefixNone
	t.APIFlavors = []string{APIFlavorOpenAIImages}
	return t, true
}

// IsVendorCompletionModel reports whether model row m of vendor account acc
// is a fill-in-the-middle (ghost text) model the gateway's POST
// /v1/completions may be routed to on the vendor path: a GitHub Copilot row
// stored with the marker endpoint CopilotEndpointCompletions. No other vendor
// account serves FIM. It is the one rule the resolver (copilotCompletionsTarget)
// and the listing's completion rows share. REVERSE-ENGINEERED / VERIFY-LIVE.
func IsVendorCompletionModel(acc VendorAccount, m VendorAccountModel) bool {
	return IsCopilotVendor(acc.Vendor) && slices.Contains(m.Endpoints, CopilotEndpointCompletions)
}

// isVendorCompletionsRequest reports whether req is a fill-in-the-middle
// request the vendor path may serve: the coarse openai flavor (POST
// /v1/completions folds to it) with exactly the fim requirement, which only
// that route carries. Any other list stays self-hosted.
func isVendorCompletionsRequest(req inference.Request, apiFlavor string) bool {
	return apiFlavor == APIFlavorOpenAI &&
		len(req.RequiredCapabilities) == 1 &&
		req.RequiredCapabilities[0] == CapabilityFIM
}

// copilotCompletionsTarget builds the dispatch target of a Copilot completion
// row for a fill-in-the-middle request: the OpenAI-compatible client with no
// path prefix (the path is absolute, /v1/engines/{model}/completions, chosen
// by the gateway's completions handler), the openai flavor and the
// CopilotCompletions mark, by which the gateway sends it to the account's
// proxy host with Openai-Intent copilot-ghost. ok is false for any row that is
// not a Copilot completion row (IsVendorCompletionModel).
// REVERSE-ENGINEERED / VERIFY-LIVE.
func copilotCompletionsTarget(acc VendorAccount, m VendorAccountModel, model, apiFlavor string) (Target, bool) {
	if !IsVendorCompletionModel(acc, m) {
		return Target{}, false
	}
	t := copilotCommonTarget(acc, m, model, apiFlavor)
	t.Provider = ProviderVendorOpenAI
	t.OpenAIPathPrefix = OpenAIPathPrefixNone
	t.APIFlavors = []string{APIFlavorOpenAI}
	t.CopilotCompletions = true
	return t, true
}

// copilotHasDecisionEndpoint reports whether a Copilot row answers either
// decision wire natively: IsVendorDecisionModel for a Copilot account, the one
// predicate the resolver's decision verdicts are made of, so the listing and
// the resolver cannot disagree.
func copilotHasDecisionEndpoint(m VendorAccountModel) bool {
	return IsVendorDecisionModel(VendorAccount{Vendor: VendorGitHubCopilot}, m)
}

func copilotHasChatEndpoint(m VendorAccountModel) bool {
	return CopilotChatWire(m) != ""
}

// CopilotChatWire is the native chat wire of a Copilot model row: Messages,
// else Responses, else Chat Completions, and "" for a row with none. It is the
// one rule both copilotHasChatEndpoint (the listing) and copilotChatTarget (the
// resolver) read, so the two cannot disagree on whether a row serves chat.
// Exported for the portal listing's native wire (portal.vendorNativeAPI), so
// the wire a listed Copilot row advertises is the one it is dispatched on.
func CopilotChatWire(m VendorAccountModel) string {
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
// chat endpoint (CopilotChatWire, the rule the listing shares).
func copilotChatTarget(acc VendorAccount, m VendorAccountModel, model, apiFlavor, fineFlavor string) (Target, bool) {
	t := copilotCommonTarget(acc, m, model, apiFlavor)
	t.APIFlavors = []string{APIFlavorOpenAI, APIFlavorAnthropic}
	switch CopilotChatWire(m) {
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

// copilotAccountExhausted reads the account's usage snapshot and applies
// CopilotCreditsExhausted; only a Copilot account costs a store read.
//
// A usage-store error here fails the request (as the adjacent model-row read
// does) and is deliberately NOT fail-open: treating an unreadable snapshot as "not
// exhausted" could route into billed overage the owner did not allow.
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

// CodeVendorCreditsExhausted is the stable error code of a
// VendorCreditsExhaustedError. It is API surface: clients branch on it.
const CodeVendorCreditsExhausted = "vendor_account.credits_exhausted"

// VendorCreditsExhaustedError is Resolve's answer, in place of ErrNoModelRoute,
// for a request that found no route anywhere after the vendor-account step
// skipped at least one Copilot account (single or group member) whose row matched
// only because its included credits are used up and billed overage is not an
// option (CopilotCreditsExhausted). It is a temporary quota limit, not a missing
// model: the gateway answers it 429 with the reset. It deliberately does not wrap
// ErrNoModelRoute, so no caller reads it as "no such model".
//
// ResetAt is the earliest KNOWN reset date (the usage snapshot's SpendResetAt) of
// the skipped accounts whose figures the principal may see
// (vendorUsageFiguresVisible); nil when none of them has one. It is not a promise:
// a skipped account with an unknown reset, or one hidden from the principal, may be
// freed earlier (its block lifts with the next snapshot that shows credits).
type VendorCreditsExhaustedError struct {
	ResetAt *time.Time
}

func (e *VendorCreditsExhaustedError) Error() string {
	if e.ResetAt == nil {
		return CodeVendorCreditsExhausted
	}
	return CodeVendorCreditsExhausted + ": resets " + e.ResetAt.UTC().Format(time.RFC3339)
}

// copilotCreditsSkips collects, over one resolve, the Copilot accounts the
// vendor-account step skipped because their included credits are exhausted
// (note), so Resolve can turn its final ErrNoModelRoute into the credits
// refusal (refusal). A nil receiver collects nothing: the probe path passes nil.
type copilotCreditsSkips struct {
	skipped bool
	resetAt *time.Time
}

// note records one skipped account with its usage snapshot u, keeping the
// earliest known reset among the accounts whose figures are visible to the
// principal (vendorUsageFiguresVisible). A hidden account still counts as skipped
// (the refusal is a status, not a figure), but its reset is never read.
func (s *copilotCreditsSkips) note(u VendorAccountUsage, visible bool) {
	if s == nil {
		return
	}
	s.skipped = true
	if visible && u.SpendResetAt != nil && (s.resetAt == nil || u.SpendResetAt.Before(*s.resetAt)) {
		reset := *u.SpendResetAt
		s.resetAt = &reset
	}
}

// refusal returns err unchanged unless it is ErrNoModelRoute and an exhausted
// account was skipped: then the VendorCreditsExhaustedError with the earliest
// known reset. Any other error, a model-not-capable refusal included, keeps its
// own answer.
func (s *copilotCreditsSkips) refusal(err error) error {
	if s == nil || !s.skipped || !errors.Is(err, ErrNoModelRoute) {
		return err
	}
	return &VendorCreditsExhaustedError{ResetAt: s.resetAt}
}

// vendorUsageFiguresVisible reports whether token's principal may see the usage
// figures of acc -- here the reset date of its credits: the account's owner, or
// anyone when the owner shares usage with members (ShareUsageWithMembers). It is
// the routing-side form of the gateway's rateLimitFiguresEntitled and of a group
// member's ThresholdsApply, without the portal lookup for a community manager, so a
// community manager fails closed. GitHub Copilot accounts are never shared today
// (ADR-145), so only the owner reaches one; the gate is defense in depth should a
// borrower ever reach one.
func vendorUsageFiguresVisible(token auth.Token, acc VendorAccount) bool {
	return TokenOwnsVendorAccount(token, acc) || acc.ShareUsageWithMembers
}
