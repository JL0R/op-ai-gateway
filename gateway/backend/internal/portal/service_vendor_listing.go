// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"sort"
)

// ownVendorAccountModels is the single source every principal-facing listing reads
// the principal's vendor-account models from: each ACTIVE vendor account the
// principal can ROUTE to, together with the models it serves. The listing overlay
// (vendorModelFlavorSets: /v1/models, the Anthropic list, the chat picker,
// /api/v1/models) and the dashboard's route table (vendorDashboardRoutes) both
// go through it, so which accounts and models they surface cannot drift.
//
// The accounts are enumerated by VendorAccountsForRouting, the very enumerator the
// resolver routes by (#183, spec 2026-10-15 section 8): the principal's OWN accounts
// first, then the accounts SHARED with it through a resource group it is provisioned
// into, with the same live share level and the same fail direction. That is what
// makes ADVERTISED == ROUTABLE: a shared account the principal can route to is
// advertised, one it cannot is not, with the master sharing flag off only the own
// accounts are, and when the shared arm cannot be computed the shared accounts are
// left out here exactly as the resolver leaves them out (the own accounts stay). The
// name of this function is the one it had before sharing; the set is no longer
// owner-only.
//
// Only the accounts the TOKEN may use are listed (token.VendorAccess, strict by
// default: none unless the token opts in) and each is named under the
// token-effective prefix (routing.TokenVendorPrefix, the same helper the resolver
// uses, so a listed name is exactly a routable name). Downstream consumers key on
// the relabeled GatewayModel. Reach and opt-in are separate questions: the
// enumerator answers the first, the token's policy the second.
//
// Returns nil (nothing to overlay) unless the vendor_accounts_enabled master flag
// is on, the principal carries an identity the grant can be asked about (a USER, or
// a SERVICE token with its service id: vendorListingPrincipal, the resolver's own
// eligibility), and a routing store is wired. While the vendor_subscriptions_enabled
// switch is off, SUBSCRIPTION accounts are left out too (their api_key accounts are
// not), mirroring the resolver's skip so that no model is advertised that cannot be
// routed. Both switches come from ONE settings read, because the store read is an
// uncached full-table SELECT; the enumerator reads the sharing flags itself, as it
// does for the resolver.
//
// Best-effort and FAIL-OPEN like the group overlay: a store error yields what was
// read so far (nil on the first read) rather than blanking the whole listing, and
// an account whose model rows cannot be read is skipped.
//
// The second result, loaded, says whether that set is COMPLETE, so a consumer
// that must not act on a partial one can tell. It is true when no vendor ACCOUNT
// or MODEL read failed, INCLUDING the no-vendor-access cases above (a
// legitimately empty set is not a failure), and false when the principal's own
// accounts could not be read (VendorAccountsForRouting: nil, false) or an account's
// model rows could not (VendorAccountModels: the partial set, false). A failure of
// the SHARED arm alone is not an incomplete set: it is the routable set, the one
// the resolver uses in that same window. The listing overlays ignore loaded and
// stay fail-open; the generated-alias derivation fails CLOSED on it, because its
// vendor-shadow exclusion needs the whole set.
//
// The vendor_accounts_enabled master-flag read is NOT covered: a missing or
// unreadable settings store counts as the flag being off (it fails closed, like
// Service.VendorAccountsEnabled), which lands in the no-vendor-access case above
// (nil, true), so a failed flag read stays fail-open for the alias derivation too,
// as it does in the resolver.
func (s *Service) ownVendorAccountModels(ctx context.Context, token auth.Token) (owned []vendorAccountModels, loaded bool) {
	if s.routes == nil || !vendorListingPrincipal(token) || s.settings == nil {
		return nil, true
	}
	// One settings read for both switches: the master flag (off when the store
	// cannot be read) and the subscriptions switch (the pure readers, so default-on
	// for an absent or unparseable value).
	values, err := s.settings.SystemSettings(ctx)
	if err != nil || !VendorAccountsEnabled(values) {
		return nil, true
	}
	accounts, err := s.VendorAccountsForRouting(ctx, token)
	if err != nil {
		return nil, false
	}
	return s.advertisedVendorAccountModels(ctx, token, accounts, VendorSubscriptionsEnabled(values))
}

// vendorListingPrincipal reports whether token carries an identity the vendor grant
// can be asked about: a USER (UserID set) or a SERVICE token with a service id. It
// is the resolver's eligibility (routing.vendorPrincipalEligible) and the two must
// move together, or an advertised name stops being a routable one: a token with
// neither identity owns nothing and is provisioned nowhere, and a service token
// whose id is blank must not be asked either.
func vendorListingPrincipal(token auth.Token) bool {
	return token.UserID != "" || (token.IsService() && token.ServiceID != "")
}

// advertisedVendorAccountModels keeps, from the enumerated accounts, the ones the
// resolver would serve for this token (active, the subscriptions switch, token
// access) together with their models under the token-effective prefix. accounts is in
// the enumerator's order and the result keeps it: it is the precedence the resolver
// applies, which decides which account serves a name on a dialect. loaded is false
// when an account's models could not be read; the accounts that could be are still
// returned.
func (s *Service) advertisedVendorAccountModels(ctx context.Context, token auth.Token, accounts []routing.VendorAccount, subscriptionsOn bool) (out []vendorAccountModels, loaded bool) {
	out, loaded = s.advertisedVendorGroupModels(ctx, token, accounts, subscriptionsOn)
	for _, acc := range accounts {
		if acc.Status != routing.VendorAccountStatusActive {
			continue
		}
		// While vendor_subscriptions_enabled is off a SUBSCRIPTION account is not
		// advertised, exactly as the resolver (resolveVendorAccount) no longer routes it,
		// so the two stay in lock-step. api_key accounts are untouched.
		if acc.AuthType == routing.VendorAuthSubscription && !subscriptionsOn {
			continue
		}
		prefix, allowed := routing.TokenVendorPrefix(token, acc)
		if !allowed {
			continue
		}
		models, err := s.routes.VendorAccountModels(ctx, acc.ID)
		if err != nil {
			// Keep collecting the accounts that can be read (the listing overlay
			// folds in what it has), but the set is no longer complete.
			loaded = false
			continue
		}
		// Token-effective public names (prefix + upstream model). With All or no
		// override the prefix is the account's own, so this equals the stored
		// GatewayModel and the listing is unchanged.
		models, _ = relabelVendorModels(models, prefix)
		out = append(out, vendorAccountModels{Account: acc, Models: models})
	}
	return out, loaded
}

// vendorAccountModels is one active vendor account with the models it serves.
// GroupID and GroupName are set when the entry is a member's models relabeled to a
// vendor account group's prefix (advertisedVendorGroupModels), empty for a plain
// account entry.
type vendorAccountModels struct {
	Account   routing.VendorAccount
	Models    []routing.VendorAccountModel
	GroupID   string
	GroupName string
}

// advertisedVendorGroupModels is the group half of the listing and mirrors the
// resolver's group step (routing.Resolver.resolveVendorGroup): for each of the
// token's own ACTIVE groups the token uses (routing.TokenVendorGroupPrefix), one
// entry per usable member -- reachable (accounts is the enumerator's answer), of
// the group's vendor, active, subscriptions switch on -- with that member's models
// relabeled to the group prefix. Thresholds and cooldowns do not affect the
// listing: they decide which member serves, not whether the name exists. Groups
// come first because the resolver tries them before any single account (a group
// shadows its members' names). loaded is false when a store read failed; what was
// read is still returned. Nothing is read for a token that can use no group
// (routing.TokenUsesVendorGroups: no user -- groups are personal -- or neither
// all + include_groups nor a listed group), so its listing never depends on the
// group tables.
func (s *Service) advertisedVendorGroupModels(ctx context.Context, token auth.Token, accounts []routing.VendorAccount, subscriptionsOn bool) (out []vendorAccountModels, loaded bool) {
	if !routing.TokenUsesVendorGroups(token) {
		return nil, true
	}
	groups, err := s.routes.VendorAccountGroupsByOwner(ctx, token.UserID)
	if err != nil {
		return nil, false
	}
	loaded = true
	reachable := make(map[string]routing.VendorAccount, len(accounts))
	for _, acc := range accounts {
		reachable[acc.ID] = acc
	}
	for _, g := range groups {
		if g.Status != routing.VendorAccountGroupStatusActive {
			continue
		}
		prefix, allowed := routing.TokenVendorGroupPrefix(token, g)
		if !allowed {
			continue
		}
		members, complete := s.advertisedVendorGroupMembers(ctx, g, prefix, reachable, subscriptionsOn)
		out = append(out, members...)
		loaded = loaded && complete
	}
	return out, loaded
}

// advertisedVendorGroupMembers is group g's entries of the listing: one per usable
// member (vendorGroupMemberListable) with that member's models relabeled to prefix,
// in member order. complete is false when the member list or a member's models could
// not be read; what could be read is still returned.
func (s *Service) advertisedVendorGroupMembers(ctx context.Context, g routing.VendorAccountGroup, prefix string, reachable map[string]routing.VendorAccount, subscriptionsOn bool) (out []vendorAccountModels, complete bool) {
	members, err := s.routes.VendorAccountGroupMembers(ctx, g.ID)
	if err != nil {
		return nil, false
	}
	complete = true
	for _, m := range members {
		acc, ok := reachable[m.AccountID]
		if !ok || !vendorGroupMemberListable(g, acc, subscriptionsOn) {
			continue
		}
		models, err := s.routes.VendorAccountModels(ctx, acc.ID)
		if err != nil {
			complete = false
			continue
		}
		models, _ = relabelVendorModels(models, prefix)
		out = append(out, vendorAccountModels{Account: acc, Models: models, GroupID: g.ID, GroupName: g.Name})
	}
	return out, complete
}

// vendorGroupMemberListable reports whether reachable account acc counts as a usable
// member of g for the listing: of the group's vendor, active, and not a subscription
// while vendor_subscriptions_enabled is off (the resolver's structural rules).
func vendorGroupMemberListable(g routing.VendorAccountGroup, acc routing.VendorAccount, subscriptionsOn bool) bool {
	if acc.Vendor != g.Vendor || acc.Status != routing.VendorAccountStatusActive {
		return false
	}
	return acc.AuthType != routing.VendorAuthSubscription || subscriptionsOn
}

// vendorModelFlavorSets returns, for the PRINCIPAL, each gateway model one of
// the vendor accounts it can route to serves → the coarse inbound flavors dispatch
// serves it under. It is the listing half of the resolver's resolveVendorAccount
// branch, and the two are deliberately kept in lock-step (served_flavors parity):
//
//   - Most accounts (api_key OpenAI/Anthropic, Anthropic subscription) serve a
//     model over BOTH the openai and anthropic inbound dialects via translate (their
//     Target carries APIFlavors [openai, anthropic]), so the model maps to
//     {openai, anthropic} here.
//   - An OpenAI SUBSCRIPTION account (the ChatGPT backend, Responses-only) serves a
//     model over the OPENAI dialect only — openai_responses via native passthrough
//     and chat/completions via translate, both coarse "openai" — and NOT the
//     anthropic dialect (its Target carries [openai] only). So its models map to
//     {openai} here. Listing them under anthropic would put them in
//     /anthropic/v1/models where an anthropic call then 404s, breaking parity.
//   - A DECISION model of an OpenAI api-key account (routing.IsVendorDecisionModel,
//     gpt-6-luna, ADR-100) is listed under its account's dialects AND the
//     decisions flavor (vendorModelServedFlavors): the resolver routes a chat
//     request for it exactly as for any other model of the account, and opts a
//     decision request into the vendor path for it, so each of those flavors is
//     routable and advertised. A GitHub Copilot decision row (a /v1/decisions
//     or /v1/systemone endpoint) is listed under the decisions flavor alone,
//     and a vendor image row (a Copilot row with a /v1/images/generations or
//     /v1/images/edits endpoint, or the OpenAI subscription's gpt-image-2 row)
//     under the openai_images flavor alone (routing.CopilotRowServedFlavors).
//
// A name several accounts serve is advertised under the UNION of the dialects they
// serve it on, because the resolver chooses an account per (name, dialect), not per
// name (spec 2026-10-15 section 8, Precedence & parity). The accounts arrive in the
// resolver's order (the principal's own accounts first, then the shared ones by id) and
// the precedence winner decides WHICH account serves each dialect: the first account,
// in that order, that serves the name on it. An account that does not serve the
// requested dialect (an OpenAI subscription for the anthropic one) is skipped and the
// request falls through to the next account, so a name whose first account is
// openai-only is still routable on the anthropic dialect through a later both-dialect
// account, and is advertised on it. A dialect is in a name's set exactly when some
// eligible account serves the name on it, which is exactly when the resolver can
// route it: the union never advertises a dialect that is not routable, and never drops
// one that is. Only active, reachable, token-allowed accounts get here, so an inactive
// account contributes nothing.
//
// Gating, reach, principal scope and the fail-open behaviour are
// ownVendorAccountModels's.
//
// loaded is ownVendorAccountModels's: false exactly when the set is incomplete
// because a vendor account or model read failed (the map is then nil or partial),
// true for a complete set and for the legitimately empty no-vendor-access one
// (an unreadable vendor_accounts_enabled flag counts as that, fail-open like the
// resolver). The listing overlay uses the map either way (fail-open); the alias
// derivation refuses an incomplete one (fail-closed).
func (s *Service) vendorModelFlavorSets(ctx context.Context, token auth.Token) (sets map[string]map[string]struct{}, loaded bool) {
	listing, loaded := s.vendorModelListing(ctx, token)
	return listing.flavors, loaded
}

// vendorListing is one read of the principal's vendor models for the
// listings: flavors is vendorModelFlavorSets's per-name flavor set,
// decisionOpenAI the names listed under the decisions flavor whose row answers
// OpenAI Decisions natively (vendorModelDecisionOpenAI), the source of their
// DecisionOpenAI flag (overlayVendorDecisionFlags), and image / imageEdit the
// names a row serves image generations / edits for on the vendor path
// (routing.IsVendorImageModel: a GitHub Copilot or OpenAI subscription row
// listing the endpoint), the source of their Image and ImageEdit flags
// (overlayVendorImageFlags) and of
// their image redirect candidacy (addVendorImageCandidates). wires is each
// name's native wire per listed row (vendorNativeAPI), one entry per account
// row serving it, the vendor half of ModelDTO.NativeAPI. completion is the
// names a row serves as a fill-in-the-middle (ghost text) model
// (routing.IsVendorCompletionModel: a GitHub Copilot completion row), which
// have no flavor and become ModelsResponse.Completions. All are nil
// exactly when no vendor model was read.
type vendorListing struct {
	flavors        map[string]map[string]struct{}
	decisionOpenAI map[string]bool
	image          map[string]bool
	imageEdit      map[string]bool
	wires          map[string][]string
	completion     map[string]bool
}

// vendorModelListing is vendorModelFlavorSets with the per-name native
// /v1/decisions verdict and the per-name image verdicts beside the flavor
// sets, from the same one vendor store read (neither can be derived from a
// name's flavor set: a Copilot /v1/systemone row and a /v1/decisions row both
// list under decisions, a generations-only and an edits-capable image row
// both under openai_images).
// loaded is vendorModelFlavorSets's.
func (s *Service) vendorModelListing(ctx context.Context, token auth.Token) (listing vendorListing, loaded bool) {
	owned, loaded := s.ownVendorAccountModels(ctx, token)
	if owned == nil {
		return vendorListing{}, loaded
	}
	listing = vendorListing{flavors: make(map[string]map[string]struct{}), decisionOpenAI: make(map[string]bool), image: make(map[string]bool), imageEdit: make(map[string]bool), wires: make(map[string][]string), completion: make(map[string]bool)}
	for _, am := range owned {
		for _, m := range am.Models {
			listing.addModel(am.Account, m, token)
		}
	}
	return listing, loaded
}

// addModel records model m of account acc for token: its served flavors, its
// decision and image verdicts and its native wire, or -- for a completion row,
// which serves no flavor -- its completion verdict.
func (l *vendorListing) addModel(acc routing.VendorAccount, m routing.VendorAccountModel, token auth.Token) {
	if routing.IsVendorCompletionModel(acc, m) {
		l.completion[m.GatewayModel] = true
		return
	}
	flavors := vendorModelServedFlavors(acc, m, token)
	if len(flavors) == 0 {
		return // a row nothing can serve (a Copilot model with no servable endpoint) is not listed
	}
	l.wires[m.GatewayModel] = append(l.wires[m.GatewayModel], vendorNativeAPI(acc, m))
	set := l.flavors[m.GatewayModel]
	if set == nil {
		set = make(map[string]struct{}, len(flavors))
		l.flavors[m.GatewayModel] = set
	}
	for _, f := range flavors {
		set[f] = struct{}{}
	}
	if vendorModelDecisionOpenAI(acc, m, token) {
		l.decisionOpenAI[m.GatewayModel] = true
	}
	if routing.IsVendorImageModel(acc, m, routing.CapabilityImage) {
		l.image[m.GatewayModel] = true
	}
	if routing.IsVendorImageModel(acc, m, routing.CapabilityImageEdit) {
		l.imageEdit[m.GatewayModel] = true
	}
}

// vendorCompletionRows is ModelsResponse.Completions: one row per completion
// name of vendor (routing.IsVendorCompletionModel) that the listing's flavor
// map does not already carry, sorted by id, with no flavor, FIM and
// CompletionOnly set and visibility "shown". A name that is also a chat name
// (a vendor chat row or a local model of the same name, or an alias) stays
// that chat row only, which the vendor-name rule lists without fim: the
// listing does not offer a name as two kinds. REVERSE-ENGINEERED /
// VERIFY-LIVE (the Copilot completion models behind it).
func vendorCompletionRows(vendor vendorListing, flavors map[string]map[string]struct{}) []ModelDTO {
	names := make([]string, 0, len(vendor.completion))
	for name := range vendor.completion {
		if _, taken := flavors[name]; !taken {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	out := make([]ModelDTO, 0, len(names))
	for _, name := range names {
		out = append(out, ModelDTO{
			ID: name, DisplayName: listingLabel(name), Flavors: []string{}, Visibility: "shown",
			FIM: true, CompletionOnly: true, Role: string(routing.RoleOther),
		})
	}
	return out
}

// vendorModelDecisionOpenAI is the listing's DecisionOpenAI verdict of model m
// of account acc for token: the row answers POST /v1/decisions natively
// (routing.IsVendorOpenAIDecisionsModel: an OpenAI api-key account's decision
// model, a GitHub Copilot /v1/decisions row), or the account emulates
// decisions on it for this token (routing.IsVendorDecisionEmulationModel,
// #380), which has always listed both decision flags. A Copilot /v1/systemone
// row answers System One natively and /v1/decisions only by translation, so it
// is not.
func vendorModelDecisionOpenAI(acc routing.VendorAccount, m routing.VendorAccountModel, token auth.Token) bool {
	return routing.IsVendorOpenAIDecisionsModel(acc, m) || routing.IsVendorDecisionEmulationModel(acc, m, token)
}

// vendorDashboardRoutes is the dashboard half of the vendor overlay: one row per
// model of every active vendor account the principal can route to (its own and the
// ones shared with it), under the model's PREFIXED gateway name (the id a caller
// requests). A vendor model has no server and no mapping, so the row carries the
// vendor as its provider, the account's name as its host and, as its id, the account
// id and the model (the pair is the vendor_account_models key, so two accounts of the
// same name serving the same model still get distinct, stably ordered rows); its
// status is active, because only active accounts are read.
// Like the model listings' overlay it is NOT subject to the hidden/locked
// suppression (that is a gateway-wide setting on self-hosted models, and these
// are the principal's own or shared with it), and it never reaches the admin
// management surface.
func (s *Service) vendorDashboardRoutes(ctx context.Context, token auth.Token) []RouteDTO {
	var out []RouteDTO
	owned, _ := s.ownVendorAccountModels(ctx, token) // best-effort listing: a partial set is shown as is
	for _, am := range owned {
		for _, m := range am.Models {
			id, host := am.Account.ID+":"+m.GatewayModel, am.Account.Name
			if am.GroupID != "" {
				// A group row is one member's view of the group name; the group id
				// keeps it distinct from the account's own row for the same name.
				id, host = am.GroupID+":"+id, am.GroupName+" · "+am.Account.Name
			}
			out = append(out, RouteDTO{
				ID:       id,
				Model:    m.GatewayModel,
				Provider: am.Account.Vendor,
				Host:     host,
				Status:   routing.ServerStatusActive,
			})
		}
	}
	return out
}

// vendorModelServedFlavors is the flavors model m of account acc is listed
// under for token. A GitHub Copilot row is listed by its own endpoints
// (routing.CopilotRowServedFlavors: chat dialects, decisions for a
// /v1/decisions or /v1/systemone row, openai_images for an images row). An
// OpenAI subscription image row (gpt-image-2) is listed under openai_images
// only. Any other row: its account's dialects (vendorAccountServedFlavors), plus
// the decisions flavor for a decision model (routing.IsVendorDecisionModel,
// served by /v1/decisions via passthrough and by /v1/systemone via translate,
// ADR-100) and for a model the account emulates decisions on for this token
// (routing.IsVendorDecisionEmulationModel, #380: both opt-ins, an OpenAI
// subscription account, the decision model's upstream), which both decision
// endpoints serve on the emulated route. A chat request for either routes as
// before, so its chat dialects stay listed.
func vendorModelServedFlavors(acc routing.VendorAccount, m routing.VendorAccountModel, token auth.Token) []string {
	if routing.IsCopilotVendor(acc.Vendor) {
		// A Copilot row is served per its own endpoints, by the one rule the
		// resolver shares; the account says nothing about it.
		return routing.CopilotRowServedFlavors(m)
	}
	if routing.IsVendorImageModel(acc, m, routing.CapabilityImage) || routing.IsVendorImageModel(acc, m, routing.CapabilityImageEdit) {
		// An OpenAI subscription image row (gpt-image-2) is served on the images
		// relay only, never as a chat model.
		return []string{routing.APIFlavorOpenAIImages}
	}
	flavors := vendorAccountServedFlavors(acc)
	if routing.IsVendorDecisionModel(acc, m) || routing.IsVendorDecisionEmulationModel(acc, m, token) {
		flavors = append(flavors, routing.APIFlavorDecisions)
	}
	return flavors
}

// vendorAccountServedFlavors is the dialects a non-Copilot account's models are
// dispatched under. An OpenAI subscription account serves the openai dialect only
// (the ChatGPT backend speaks Responses only); every other account serves both via
// translate. A Copilot account never reaches it: its flavors are per row, and
// vendorModelServedFlavors answers those (routing.CopilotRowServedFlavors) first.
func vendorAccountServedFlavors(acc routing.VendorAccount) []string {
	if acc.AuthType == routing.VendorAuthSubscription && acc.Vendor == routing.VendorOpenAI {
		return []string{routing.APIFlavorOpenAI}
	}
	return []string{routing.APIFlavorOpenAI, routing.APIFlavorAnthropic}
}

// overlayVendorDecisionFlags sets the Decision and DecisionOpenAI listing flags
// of the vendor decision models in vendor (the names it lists under the
// decisions flavor, vendorModelServedFlavors) as their route implies (ADR-100):
// every such name has a System One route (decision) -- passed through to a
// Copilot /v1/systemone row, translated to an OpenAI Decisions row, or
// emulated -- and DecisionOpenAI is the native /v1/decisions verdict
// (vendor.decisionOpenAI, vendorModelDecisionOpenAI), so a Copilot
// /v1/systemone row, which serves /v1/decisions only by translation, does not
// carry it. The flags are ORed in: a name a self-hosted model shares is a
// decision model of the vendor too, and under vendor_first the vendor serves
// it, so it is listed as one. The offering's Capable makes the same choice
// (addVendorDecisionCandidates), so the listing and the redirect agree.
func overlayVendorDecisionFlags(decisionOn, decisionOpenAIOn map[string]bool, vendor vendorListing) {
	for name, flavors := range vendor.flavors {
		if _, ok := flavors[routing.APIFlavorDecisions]; !ok {
			continue
		}
		decisionOn[name] = true
		if vendor.decisionOpenAI[name] {
			decisionOpenAIOn[name] = true
		}
	}
}

// overlayVendorImageFlags sets the Image and ImageEdit listing flags of the
// vendor image models in vendor (vendor.image, vendor.imageEdit: a GitHub
// Copilot or OpenAI subscription row's images endpoints,
// routing.IsVendorImageModel), which is what the resolver serves an images request of either capability on. Like the
// decision flags they are ORed in: a name a self-hosted model shares is an
// image model of the vendor too, and under vendor_first the vendor serves it.
// The offering's Capable makes the same choice (addVendorImageCandidates), so
// the listing and the redirect agree.
func overlayVendorImageFlags(imageOn, imageEditOn map[string]bool, vendor vendorListing) {
	for name := range vendor.image {
		imageOn[name] = true
	}
	for name := range vendor.imageEdit {
		imageEditOn[name] = true
	}
}

// overlayVendorToolsFlags sets the Tools listing flag of every vendor model in
// vendor (the vendorModelFlavorSets names). No vendor reports tool support --
// only the llama.cpp and Ollama probes do -- so a vendor model is unknown and
// hence capable, the fail-open toolsFlagsByName applies to a mapping without a
// verdict. It is ORed in like the decision and image flags: a name a
// self-hosted model shares is the vendor's too, which the fold's "mixed counts
// as capable" already makes capable. Without it a vendor-only name has no entry
// at all and ModelDTO.Tools reads the zero value, false, which disables the
// chat's MCP server picker for it.
//
// The groups in entries were folded (groupToolsFlags) before the vendor
// listing was read, so a group whose offerable member is such a shared name
// still carries that member's self-hosted false. They are folded again over
// the raised flags, and the result is ORed in too: the overlay only raises
// flags, so a fold can only raise a group, and a group name a vendor model
// shares stays capable.
func overlayVendorToolsFlags(toolsOn map[string]bool, vendor map[string]map[string]struct{}, entries []groupOverlayEntry) {
	for name := range vendor {
		toolsOn[name] = true
	}
	for name, capable := range groupToolsFlags(entries, toolsOn) {
		if capable {
			toolsOn[name] = true
		}
	}
}

// overlayVendorModels unions a principal's vendor-model flavor overlay (the
// vendorModelFlavorSets result the caller has read) into an existing per-name
// flavor set map, in place. Both listing paths use it: the per-flavor path
// (modelFlavorSets → ModelsForFlavor, the ids-only reference the HTTP listings
// are pinned against; no gateway handler reads it) and the DTO path
// (modelsResponse → Models() → the chat picker, plus /v1/models, /api/v1/models
// and /anthropic/v1/models through openAIModelDTOs and anthropicModelDTOs). A
// name a vendor account shares with a self-hosted model simply gets the union of
// their flavors, so there is one entry per name (deduped).
//
// The caller reads vendor once and hands the same set to the generated-alias
// derivation (claudeAliasesFromListing) too, so a listing costs one vendor
// store read, not one per consumer. vendor is only read here, and each flavor is
// copied into sets, so sets never aliases it.
//
// It overlays whatever vendor holds, nil or partial after a vendor store-read
// error included: the listing fails OPEN and never blanks. It is the alias
// derivation, not this overlay, that refuses an incomplete set (vendorLoaded).
func overlayVendorModels(sets, vendor map[string]map[string]struct{}) {
	for name, flavors := range vendor {
		set := sets[name]
		if set == nil {
			set = make(map[string]struct{})
			sets[name] = set
		}
		for f := range flavors {
			set[f] = struct{}{}
		}
	}
}
