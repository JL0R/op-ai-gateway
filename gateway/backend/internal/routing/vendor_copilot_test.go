// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"errors"
	"op-ai-gateway/internal/inference"
	"slices"
	"testing"
	"time"
)

func copilotTestAccount() VendorAccount {
	return VendorAccount{
		ID: "acc_cop", OwnerUserID: vendorOwner, Vendor: VendorGitHubCopilot,
		AuthType: VendorAuthSubscription, Status: VendorAccountStatusActive,
	}
}

func TestCopilotChatTargetTable(t *testing.T) {
	messages := []string{CopilotEndpointMessages, CopilotEndpointChat}
	responses := []string{CopilotEndpointResponses}
	chatOnly := []string{CopilotEndpointChat}
	cases := []struct {
		name         string
		model        string
		endpoints    []string
		fine         string
		wantProvider string
		wantMessages EndpointMode
		wantResp     EndpointMode
		wantPrefix   string
	}{
		{"claude messages passthrough", "claude-sonnet-5.5", messages, "anthropic_messages", ProviderVendorAnthropic, EndpointModePassthrough, "", ""},
		{"claude chat translate", "claude-sonnet-5.5", messages, "openai_chat", ProviderVendorAnthropic, "", "", ""},
		{"gpt responses passthrough", "gpt-5.3-codex", responses, "openai_responses", ProviderVendorOpenAISubscription, "", EndpointModePassthrough, ""},
		{"gpt anthropic translate", "gpt-5.3-codex", responses, "anthropic_messages", ProviderVendorOpenAISubscription, "", "", ""},
		{"gemini chat only", "gemini-4-hydrogen", chatOnly, "anthropic_messages", ProviderVendorOpenAI, "", "", OpenAIPathPrefixNone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := VendorAccountModel{UpstreamModel: tc.model, APIFlavor: APIFlavorAnthropic, Endpoints: tc.endpoints}
			target, ok := copilotChatTarget(copilotTestAccount(), m, tc.model, APIFlavorAnthropic, tc.fine)
			if !ok {
				t.Fatal("copilotChatTarget ok = false")
			}
			if target.Provider != tc.wantProvider {
				t.Errorf("Provider = %q, want %q", target.Provider, tc.wantProvider)
			}
			if target.MessagesMode != tc.wantMessages {
				t.Errorf("MessagesMode = %q, want %q", target.MessagesMode, tc.wantMessages)
			}
			if target.ResponsesMode != tc.wantResp {
				t.Errorf("ResponsesMode = %q, want %q", target.ResponsesMode, tc.wantResp)
			}
			if target.OpenAIPathPrefix != tc.wantPrefix {
				t.Errorf("OpenAIPathPrefix = %q, want %q", target.OpenAIPathPrefix, tc.wantPrefix)
			}
			if !target.Subscription || target.Vendor != "github_copilot" || target.APIToken != "" || target.Masquerade != "" || target.Endpoint != "" {
				t.Errorf("common fields wrong: %+v", target)
			}
			if target.ExtraHeaders["Copilot-Integration-Id"] == "" || len(target.ExtraHeaders) != 5 {
				t.Errorf("ExtraHeaders = %v, want the five static Copilot headers", target.ExtraHeaders)
			}
			if !slices.Contains(target.APIFlavors, APIFlavorAnthropic) || !slices.Contains(target.APIFlavors, APIFlavorOpenAI) {
				t.Errorf("APIFlavors = %v, want openai+anthropic", target.APIFlavors)
			}
		})
	}
}

func TestCopilotRowWithoutServableEndpointNotRouted(t *testing.T) {
	for _, eps := range [][]string{nil, {"ws:/responses"}} {
		m := VendorAccountModel{UpstreamModel: "x", Endpoints: eps}
		if _, ok := copilotChatTarget(copilotTestAccount(), m, "x", APIFlavorOpenAI, "openai_chat"); ok {
			t.Errorf("endpoints %v routed, want ok=false", eps)
		}
		if got := CopilotRowServedFlavors(m); len(got) != 0 {
			t.Errorf("CopilotRowServedFlavors(%v) = %v, want none", eps, got)
		}
	}
}

func TestOpenAIPathPrefixNone(t *testing.T) {
	if got := (Target{OpenAIPathPrefix: OpenAIPathPrefixNone}).OpenAIPathPrefixOrDefault(); got != "" {
		t.Errorf("none prefix = %q, want empty", got)
	}
	if got := (Target{}).OpenAIPathPrefixOrDefault(); got != "/v1" {
		t.Errorf("default prefix = %q, want /v1", got)
	}
}

func TestResolveCopilotAnthropicDialectToGPT(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	store := NewMemoryStore()
	acc := copilotTestAccount()
	acc.CreatedAt, acc.UpdatedAt = now, now
	must(t, store.CreateVendorAccount(ctx, acc))
	must(t, store.SetVendorAccountModels(ctx, acc.ID, []VendorAccountModel{
		{AccountID: acc.ID, GatewayModel: "gpt-5.3-codex", UpstreamModel: "gpt-5.3-codex", APIFlavor: APIFlavorOpenAI, Endpoints: []string{CopilotEndpointResponses}},
		{AccountID: acc.ID, GatewayModel: "ws-only", UpstreamModel: "ws-only", APIFlavor: APIFlavorOpenAI, Endpoints: []string{"ws:/responses"}},
	}))
	resolver := vendorResolver(store, now, true, vendorRoutingModeVendorFirst)

	target, err := resolver.Resolve(ctx, ownerToken(), inference.Request{Model: "gpt-5.3-codex", APIFlavor: "anthropic_messages"})
	if err != nil {
		t.Fatalf("Resolve = %v, want a Copilot target", err)
	}
	if target.Vendor != VendorGitHubCopilot || target.Provider != ProviderVendorOpenAISubscription || target.ResponsesMode != "" {
		t.Errorf("target = %+v, want translate Copilot responses target", target)
	}
	if _, err := resolver.Resolve(ctx, ownerToken(), inference.Request{Model: "ws-only", APIFlavor: "openai_chat"}); err == nil {
		t.Error("a row without a servable endpoint resolved")
	}
}

func TestCopilotCreditsExhausted(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	past, future := now.Add(-time.Hour), now.Add(48*time.Hour)
	cp := copilotTestAccount()
	withOverage := cp
	withOverage.AllowOverage = true
	exhausted := VendorAccountUsage{AccountID: cp.ID, SpendUsedPct: 100, SpendRemaining: "0", CreditStatus: "none", SpendResetAt: &future}
	with := func(f func(u *VendorAccountUsage)) VendorAccountUsage {
		u := exhausted
		f(&u)
		return u
	}
	openai := cp
	openai.Vendor = VendorOpenAI

	cases := []struct {
		name string
		acc  VendorAccount
		u    VendorAccountUsage
		has  bool
		want bool
	}{
		{"remaining 0, allow off", cp, exhausted, true, true},
		{"remaining 0, allow on, permitted", withOverage, with(func(u *VendorAccountUsage) { u.Overage = VendorOveragePermitted }), true, false},
		{"remaining 0, allow on, unknown overage", withOverage, exhausted, true, false},
		{"remaining 0, allow on, not permitted", withOverage, with(func(u *VendorAccountUsage) { u.Overage = VendorOverageNotPermitted }), true, true},
		{"remaining 0, allow off, permitted", cp, with(func(u *VendorAccountUsage) { u.Overage = VendorOveragePermitted }), true, true},
		{"reset date passed (stale snapshot)", cp, with(func(u *VendorAccountUsage) { u.SpendResetAt = &past }), true, false},
		{"no reset date", cp, with(func(u *VendorAccountUsage) { u.SpendResetAt = nil }), true, true},
		{"remaining 100", cp, VendorAccountUsage{SpendUsedPct: 10, SpendRemaining: "100", CreditStatus: "has_credits", SpendResetAt: &future}, true, false},
		{"pct unknown, remaining parses to 0", cp, with(func(u *VendorAccountUsage) { u.SpendUsedPct = -1 }), true, true},
		{"pct unknown, remaining unknown", cp, with(func(u *VendorAccountUsage) { u.SpendUsedPct, u.SpendRemaining = -1, "" }), true, false},
		{"no usage", cp, VendorAccountUsage{}, false, false},
		{"unlimited", cp, with(func(u *VendorAccountUsage) { u.CreditStatus = "unlimited" }), true, false},
		{"non-copilot account", openai, exhausted, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := CopilotCreditsExhausted(tc.acc, tc.u, tc.has, now); got != tc.want {
				t.Errorf("CopilotCreditsExhausted = %v, want %v", got, tc.want)
			}
		})
	}
}

// copilotAccountServing seeds an active Copilot account serving gpt-5.3-codex.
func copilotAccountServing(t *testing.T, store *MemoryStore, now time.Time, id string) VendorAccount {
	t.Helper()
	ctx := context.Background()
	acc := copilotTestAccount()
	acc.ID, acc.Name, acc.CreatedAt, acc.UpdatedAt = id, id, now, now
	must(t, store.CreateVendorAccount(ctx, acc))
	must(t, store.SetVendorAccountModels(ctx, id, []VendorAccountModel{
		{AccountID: id, GatewayModel: "gpt-5.3-codex", UpstreamModel: "gpt-5.3-codex", APIFlavor: APIFlavorOpenAI, Endpoints: []string{CopilotEndpointResponses}},
	}))
	return acc
}

func exhaustCopilot(t *testing.T, store *MemoryStore, now time.Time, id string, resetAt *time.Time) {
	t.Helper()
	must(t, store.UpsertVendorAccountUsage(context.Background(), VendorAccountUsage{
		AccountID: id, FiveHourPct: -1, WeeklyPct: -1, SpendUsedPct: 100, SpendRemaining: "0",
		CreditStatus: "none", SpendResetAt: resetAt, UpdatedAt: now,
	}))
}

func TestResolveSkipsExhaustedCopilot(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	reset := now.Add(24 * time.Hour)
	req := inference.Request{Model: "gpt-5.3-codex", APIFlavor: "openai_chat"}

	t.Run("falls through to the next account", func(t *testing.T) {
		store := NewMemoryStore()
		copilotAccountServing(t, store, now, "acc_a")
		copilotAccountServing(t, store, now, "acc_b")
		resolver := vendorResolver(store, now, true, vendorRoutingModeVendorFirst)
		// Control: unexhausted, acc_a is the first pick, so skipping it is what the
		// exhaustion check does and not the enumeration order.
		if first, err := resolver.Resolve(ctx, ownerToken(), req); err != nil || first.VendorAccountID != "acc_a" {
			t.Fatalf("control Resolve = %+v, %v, want account acc_a first", first, err)
		}
		exhaustCopilot(t, store, now, "acc_a", &reset)
		target, err := resolver.Resolve(ctx, ownerToken(), req)
		if err != nil || target.VendorAccountID != "acc_b" {
			t.Fatalf("Resolve = %+v, %v, want account acc_b", target, err)
		}
	})
	t.Run("the only account exhausted is a credits refusal", func(t *testing.T) {
		store := NewMemoryStore()
		copilotAccountServing(t, store, now, "acc_a")
		exhaustCopilot(t, store, now, "acc_a", &reset)
		_, err := vendorResolver(store, now, true, vendorRoutingModeVendorFirst).Resolve(ctx, ownerToken(), req)
		assertCreditsExhausted(t, err, &reset)
	})
	t.Run("a snapshot past its reset does not block", func(t *testing.T) {
		store := NewMemoryStore()
		copilotAccountServing(t, store, now, "acc_a")
		past := now.Add(-time.Minute)
		exhaustCopilot(t, store, now, "acc_a", &past)
		target, err := vendorResolver(store, now, true, vendorRoutingModeVendorFirst).Resolve(ctx, ownerToken(), req)
		if err != nil || target.VendorAccountID != "acc_a" {
			t.Fatalf("Resolve = %+v, %v, want account acc_a", target, err)
		}
	})
	t.Run("allow overage keeps an exhausted account routable", func(t *testing.T) {
		store := NewMemoryStore()
		copilotAccountServing(t, store, now, "acc_a")
		must(t, store.UpdateVendorAccountAllowOverage(ctx, "acc_a", true))
		exhaustCopilot(t, store, now, "acc_a", &reset)
		target, err := vendorResolver(store, now, true, vendorRoutingModeVendorFirst).Resolve(ctx, ownerToken(), req)
		if err != nil || target.VendorAccountID != "acc_a" {
			t.Fatalf("Resolve = %+v, %v, want account acc_a", target, err)
		}
	})
}

func TestVendorGroupSkipsExhaustedCopilotMember(t *testing.T) {
	ctx := context.Background()
	f := newGroupFixture(t)
	reset := f.now.Add(24 * time.Hour)
	for _, id := range []string{"cpA", "cpB"} {
		copilotAccountServing(t, f.store, f.now, id)
	}
	g := VendorAccountGroup{
		ID: "vag_cp", OwnerUserID: groupTestOwner, Vendor: VendorGitHubCopilot, Name: "cp", ModelPrefix: "",
		Status:               VendorAccountGroupStatusActive,
		ThresholdFiveHourPct: 99, ThresholdWeeklyPct: 99, ThresholdCreditsPct: 99,
		CreatedAt: f.now, UpdatedAt: f.now,
	}
	must(t, f.store.CreateVendorAccountGroup(ctx, g))
	must(t, f.store.SetVendorAccountGroupMembers(ctx, "vag_cp", []string{"cpA", "cpB"}))
	exhaustCopilot(t, f.store, f.now, "cpA", &reset)

	// The candidate itself: unusable, credits block, free at the reset date.
	vr := vendorGroupRequest{
		token: groupToken(), req: inference.Request{Model: "gpt-5.3-codex", APIFlavor: "openai_chat"}, apiFlavor: APIFlavorOpenAI, now: f.now,
		reachable: map[string]VendorAccount{},
	}
	for _, id := range []string{"cpA", "cpB"} {
		acc, err := f.store.VendorAccountByID(ctx, id)
		must(t, err)
		vr.reachable[id] = acc
	}
	cand, _, err := f.r.vendorGroupCandidate(ctx, g, "cpA", "gpt-5.3-codex", vr)
	must(t, err)
	if cand.Usable {
		t.Fatal("exhausted member is Usable")
	}
	blocks := VendorGroupMemberBlocks(cand, g.Thresholds(), f.now)
	if len(blocks) != 1 || blocks[0].Category != VendorBlockCredits || blocks[0].FreeAt == nil || !blocks[0].FreeAt.Equal(reset) {
		t.Errorf("blocks = %+v, want one credits block freeing at %v", blocks, reset)
	}
	cb, _, err := f.r.vendorGroupCandidate(ctx, g, "cpB", "gpt-5.3-codex", vr)
	must(t, err)
	if !cb.Usable {
		t.Error("the unexhausted member is not Usable")
	}
}

func TestResolveVendorGroupPicksSecondWhenFirstCopilotExhausted(t *testing.T) {
	ctx := context.Background()
	f := newGroupFixture(t)
	reset := f.now.Add(24 * time.Hour)
	for _, id := range []string{"cpA", "cpB"} {
		copilotAccountServing(t, f.store, f.now, id)
	}
	must(t, f.store.CreateVendorAccountGroup(ctx, VendorAccountGroup{
		ID: "vag_cp", OwnerUserID: groupTestOwner, Vendor: VendorGitHubCopilot, Name: "cp",
		Status:               VendorAccountGroupStatusActive,
		ThresholdFiveHourPct: 99, ThresholdWeeklyPct: 99, ThresholdCreditsPct: 99,
		CreatedAt: f.now, UpdatedAt: f.now,
	}))
	must(t, f.store.SetVendorAccountGroupMembers(ctx, "vag_cp", []string{"cpA", "cpB"}))
	exhaustCopilot(t, f.store, f.now, "cpA", &reset)
	target, err := f.r.Resolve(ctx, groupToken(), inference.Request{Model: "gpt-5.3-codex", APIFlavor: "openai_chat"})
	if err != nil || target.VendorAccountID != "cpB" {
		t.Fatalf("Resolve = %+v, %v, want member cpB", target, err)
	}
}

// A credits block of a member whose usage does not count for the group owner
// (ThresholdsApply false) is reported without the figures behind it: no percent,
// no scraped reset date (spec section 9).
func TestVendorGroupCreditsBlockHidesFiguresWithoutThresholdsApply(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	reset := now.Add(24 * time.Hour)
	c := VendorGroupCandidate{
		AccountID: "cp", CreditsExhausted: true, HasUsage: true,
		Usage: VendorAccountUsage{SpendUsedPct: 100, SpendResetAt: &reset},
	}
	th := VendorGroupThresholds{FiveHourPct: 99, WeeklyPct: 99, CreditsPct: 99}

	blocks := VendorGroupMemberBlocks(c, th, now)
	if len(blocks) != 1 || blocks[0].Category != VendorBlockCredits || blocks[0].Pct != 0 || blocks[0].FreeAt != nil {
		t.Errorf("blocks without ThresholdsApply = %+v, want one bare credits block", blocks)
	}
	c.ThresholdsApply = true
	blocks = VendorGroupMemberBlocks(c, th, now)
	if len(blocks) != 1 || blocks[0].Pct != 100 || blocks[0].FreeAt == nil || !blocks[0].FreeAt.Equal(reset) {
		t.Errorf("blocks with ThresholdsApply = %+v, want credits 100%% freeing at %v", blocks, reset)
	}
}

// Every member of a Copilot group exhausted: the group serves nothing and the
// request falls through to the account loop, which skips the same accounts, so the
// client gets the credits refusal (a 429 at the gateway, never a 500) until a reset.
func TestResolveVendorGroupAllCopilotMembersExhausted(t *testing.T) {
	ctx := context.Background()
	f := newGroupFixture(t)
	reset := f.now.Add(24 * time.Hour)
	for _, id := range []string{"cpA", "cpB"} {
		copilotAccountServing(t, f.store, f.now, id)
		exhaustCopilot(t, f.store, f.now, id, &reset)
	}
	must(t, f.store.CreateVendorAccountGroup(ctx, VendorAccountGroup{
		ID: "vag_cp", OwnerUserID: groupTestOwner, Vendor: VendorGitHubCopilot, Name: "cp",
		Status:               VendorAccountGroupStatusActive,
		ThresholdFiveHourPct: 99, ThresholdWeeklyPct: 99, ThresholdCreditsPct: 99,
		CreatedAt: f.now, UpdatedAt: f.now,
	}))
	must(t, f.store.SetVendorAccountGroupMembers(ctx, "vag_cp", []string{"cpA", "cpB"}))
	_, err := f.r.Resolve(ctx, groupToken(), inference.Request{Model: "gpt-5.3-codex", APIFlavor: "openai_chat"})
	assertCreditsExhausted(t, err, &reset)
}

// The group step reports its own exhausted members: a group whose prefix differs
// from its members' own (so the account loop matches none of them) still answers
// the credits refusal, with the earliest reset of the members it skipped.
func TestResolveVendorGroupExhaustedMembersAnswerCreditsRefusal(t *testing.T) {
	ctx := context.Background()
	f := newGroupFixture(t)
	early, late := f.now.Add(6*time.Hour), f.now.Add(48*time.Hour)
	copilotAccountServing(t, f.store, f.now, "cpA")
	copilotAccountServing(t, f.store, f.now, "cpB")
	exhaustCopilot(t, f.store, f.now, "cpA", &late)
	exhaustCopilot(t, f.store, f.now, "cpB", &early)
	must(t, f.store.CreateVendorAccountGroup(ctx, VendorAccountGroup{
		ID: "vag_cp", OwnerUserID: groupTestOwner, Vendor: VendorGitHubCopilot, Name: "cp", ModelPrefix: "grp/",
		Status:               VendorAccountGroupStatusActive,
		ThresholdFiveHourPct: 99, ThresholdWeeklyPct: 99, ThresholdCreditsPct: 99,
		CreatedAt: f.now, UpdatedAt: f.now,
	}))
	must(t, f.store.SetVendorAccountGroupMembers(ctx, "vag_cp", []string{"cpA", "cpB"}))
	for _, mode := range []string{vendorRoutingModeVendorFirst, vendorRoutingModeFallbackOnly} {
		r := vendorResolver(f.store, f.now, true, mode)
		_, err := r.Resolve(ctx, groupToken(), inference.Request{Model: "grp/gpt-5.3-codex", APIFlavor: "openai_chat"})
		assertCreditsExhausted(t, err, &early)
	}
}

// The reset is a figure of the account's usage snapshot, so the refusal carries it
// only for a principal entitled to that account's figures: its owner, or anyone when
// the owner shares usage with members. A borrower of an account whose owner has not
// opted in still gets the refusal, without the reset. Copilot accounts are never
// shared today (ADR-145), so the borrower case is defense in depth.
func TestResolveCreditsRefusalHidesResetFromBorrower(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	reset := now.Add(24 * time.Hour)
	req := inference.Request{Model: "gpt-5.3-codex", APIFlavor: "openai_chat"}
	for _, share := range []bool{false, true} {
		store := NewMemoryStore()
		acc := copilotAccountServing(t, store, now, "acc_a")
		acc.ShareUsageWithMembers = share
		exhaustCopilot(t, store, now, "acc_a", &reset)
		resolver := vendorResolver(store, now, true, vendorRoutingModeVendorFirst)
		resolver.SetVendorAccountEnumerator(&fakeVendorEnumerator{accounts: []VendorAccount{acc}})
		_, err := resolver.Resolve(ctx, borrowerToken("acc_a"), req)
		if share {
			assertCreditsExhausted(t, err, &reset)
		} else {
			assertCreditsExhausted(t, err, nil)
		}
	}
	// A group member owned by someone else: the same rule.
	f := newGroupFixture(t)
	acc := copilotTestAccount()
	acc.ID, acc.Name, acc.OwnerUserID, acc.CreatedAt, acc.UpdatedAt = "cp_foreign", "cp_foreign", "usr_other", f.now, f.now
	must(t, f.store.CreateVendorAccount(ctx, acc))
	must(t, f.store.SetVendorAccountModels(ctx, "cp_foreign", []VendorAccountModel{
		{AccountID: "cp_foreign", GatewayModel: "gpt-5.3-codex", UpstreamModel: "gpt-5.3-codex", APIFlavor: APIFlavorOpenAI, Endpoints: []string{CopilotEndpointResponses}},
	}))
	freset := f.now.Add(24 * time.Hour)
	exhaustCopilot(t, f.store, f.now, "cp_foreign", &freset)
	must(t, f.store.CreateVendorAccountGroup(ctx, VendorAccountGroup{
		ID: "vag_cp", OwnerUserID: groupTestOwner, Vendor: VendorGitHubCopilot, Name: "cp", ModelPrefix: "grp/",
		Status:               VendorAccountGroupStatusActive,
		ThresholdFiveHourPct: 99, ThresholdWeeklyPct: 99, ThresholdCreditsPct: 99,
		CreatedAt: f.now, UpdatedAt: f.now,
	}))
	must(t, f.store.SetVendorAccountGroupMembers(ctx, "vag_cp", []string{"cp_foreign"}))
	f.r.SetVendorAccountEnumerator(&fakeVendorEnumerator{accounts: []VendorAccount{acc}})
	_, err := f.r.Resolve(ctx, groupToken(), inference.Request{Model: "grp/gpt-5.3-codex", APIFlavor: "openai_chat"})
	assertCreditsExhausted(t, err, nil)
}

// assertCreditsExhausted fails unless err is a *VendorCreditsExhaustedError whose
// ResetAt equals want (nil: unknown), and is not ErrNoModelRoute.
func assertCreditsExhausted(t *testing.T, err error, want *time.Time) {
	t.Helper()
	var ce *VendorCreditsExhaustedError
	if !errors.As(err, &ce) {
		t.Fatalf("Resolve err = %v, want *VendorCreditsExhaustedError", err)
	}
	if errors.Is(err, ErrNoModelRoute) {
		t.Fatalf("Resolve err = %v also reads as ErrNoModelRoute", err)
	}
	switch {
	case want == nil && ce.ResetAt != nil:
		t.Fatalf("ResetAt = %v, want unknown (nil)", *ce.ResetAt)
	case want != nil && (ce.ResetAt == nil || !ce.ResetAt.Equal(*want)):
		t.Fatalf("ResetAt = %v, want %v", ce.ResetAt, *want)
	}
}

// TestResolveExhaustedCopilotCreditsRefusal pins when an exhausted Copilot account
// turns the no-route answer into the credits refusal (#481): only where the request
// finds no route at all, in both routing modes, with the earliest known reset; a
// model no account serves stays ErrNoModelRoute, and a route that serves the name
// still wins.
func TestResolveExhaustedCopilotCreditsRefusal(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	early, late := now.Add(6*time.Hour), now.Add(48*time.Hour)
	req := inference.Request{Model: "gpt-5.3-codex", APIFlavor: "openai_chat"}

	for _, mode := range []string{vendorRoutingModeVendorFirst, vendorRoutingModeFallbackOnly} {
		t.Run(mode+" only an exhausted account matches", func(t *testing.T) {
			store := NewMemoryStore()
			copilotAccountServing(t, store, now, "acc_a")
			exhaustCopilot(t, store, now, "acc_a", &late)
			_, err := vendorResolver(store, now, true, mode).Resolve(ctx, ownerToken(), req)
			assertCreditsExhausted(t, err, &late)
		})
	}
	t.Run("the earliest known reset of the skipped accounts", func(t *testing.T) {
		store := NewMemoryStore()
		copilotAccountServing(t, store, now, "acc_a")
		copilotAccountServing(t, store, now, "acc_b")
		copilotAccountServing(t, store, now, "acc_c")
		exhaustCopilot(t, store, now, "acc_a", &late)
		exhaustCopilot(t, store, now, "acc_b", nil)
		exhaustCopilot(t, store, now, "acc_c", &early)
		_, err := vendorResolver(store, now, true, vendorRoutingModeVendorFirst).Resolve(ctx, ownerToken(), req)
		assertCreditsExhausted(t, err, &early)
	})
	t.Run("an unknown reset stays unknown", func(t *testing.T) {
		store := NewMemoryStore()
		copilotAccountServing(t, store, now, "acc_a")
		exhaustCopilot(t, store, now, "acc_a", nil)
		_, err := vendorResolver(store, now, true, vendorRoutingModeVendorFirst).Resolve(ctx, ownerToken(), req)
		assertCreditsExhausted(t, err, nil)
	})
	t.Run("a model no account serves is no route", func(t *testing.T) {
		store := NewMemoryStore()
		copilotAccountServing(t, store, now, "acc_a")
		exhaustCopilot(t, store, now, "acc_a", &late)
		_, err := vendorResolver(store, now, true, vendorRoutingModeVendorFirst).Resolve(ctx, ownerToken(), inference.Request{Model: "no-such-model", APIFlavor: "openai_chat"})
		if !errors.Is(err, ErrNoModelRoute) {
			t.Fatalf("Resolve err = %v, want ErrNoModelRoute", err)
		}
	})
	t.Run("exhausted with overage allowed is served", func(t *testing.T) {
		store := NewMemoryStore()
		copilotAccountServing(t, store, now, "acc_a")
		must(t, store.UpdateVendorAccountAllowOverage(ctx, "acc_a", true))
		exhaustCopilot(t, store, now, "acc_a", &late)
		target, err := vendorResolver(store, now, true, vendorRoutingModeVendorFirst).Resolve(ctx, ownerToken(), req)
		if err != nil || target.VendorAccountID != "acc_a" {
			t.Fatalf("Resolve = %+v, %v, want account acc_a", target, err)
		}
	})
	t.Run("a self-hosted route serving the name still wins", func(t *testing.T) {
		store := NewMemoryStore()
		must(t, store.CreateAIServer(ctx, AIServer{ID: "srv_fast", Name: "srv_fast", Domain: "srv_fast.test", Status: ServerStatusActive, HealthStatus: HealthHealthy, CreatedAt: now, UpdatedAt: now}))
		must(t, store.CreateApplication(ctx, Application{ID: "app_fast", ServerID: "srv_fast", Type: ProviderMock, Port: 8000, Scheme: "http", APIFlavors: []string{APIFlavorOpenAI}, Priority: 10, Weight: 50, TimeoutMS: 30000, Status: ServerStatusActive, CreatedAt: now, UpdatedAt: now}))
		must(t, store.CreateMapping(ctx, ModelMapping{ID: "map_fast", ApplicationID: "app_fast", GatewayModelName: "gpt-5.3-codex", AppModelName: "self-hosted-7b", Status: ServerStatusActive, CreatedAt: now, UpdatedAt: now}))
		must(t, store.UpsertTelemetry(ctx, ServerTelemetry{ServerID: "srv_fast", ReportedAt: now, LatencyMS: 100, ProviderHealth: "{}", Capabilities: "{}", RawSummary: "{}", UpdatedAt: now}))
		copilotAccountServing(t, store, now, "acc_a")
		exhaustCopilot(t, store, now, "acc_a", &late)
		target, err := vendorResolver(store, now, true, vendorRoutingModeVendorFirst).Resolve(ctx, ownerToken(), req)
		if err != nil || target.RouteID != "map_fast" {
			t.Fatalf("Resolve = %+v, %v, want the self-hosted map_fast target", target, err)
		}
	})
	t.Run("a request that skips vendor accounts is no route", func(t *testing.T) {
		store := NewMemoryStore()
		copilotAccountServing(t, store, now, "acc_a")
		exhaustCopilot(t, store, now, "acc_a", &late)
		skip := req
		skip.SkipVendorAccounts = true
		_, err := vendorResolver(store, now, true, vendorRoutingModeVendorFirst).Resolve(ctx, ownerToken(), skip)
		if !errors.Is(err, ErrNoModelRoute) {
			t.Fatalf("Resolve err = %v, want ErrNoModelRoute", err)
		}
	})
	t.Run("a probe is no route", func(t *testing.T) {
		store := NewMemoryStore()
		copilotAccountServing(t, store, now, "acc_a")
		exhaustCopilot(t, store, now, "acc_a", &late)
		probe := req
		probe.ProbeVendorAccounts = true
		_, err := vendorResolver(store, now, true, vendorRoutingModeVendorFirst).Resolve(ctx, ownerToken(), probe)
		if !errors.Is(err, ErrNoModelRoute) {
			t.Fatalf("Resolve err = %v, want ErrNoModelRoute", err)
		}
	})
}

// The two Copilot decision rows the live catalog lists: one answering OpenAI
// Decisions (/v1/decisions), one answering System One (/v1/systemone).
func copilotDecisionRows(accountID string) []VendorAccountModel {
	return []VendorAccountModel{
		{AccountID: accountID, GatewayModel: "gpt-6-luna-decisions", UpstreamModel: "gpt-6-luna-decisions", APIFlavor: APIFlavorOpenAI, Endpoints: []string{CopilotEndpointDecisions}},
		{AccountID: accountID, GatewayModel: "microsoft-decision-1-1", UpstreamModel: "microsoft-decision-1-1", APIFlavor: APIFlavorOpenAI, Endpoints: []string{CopilotEndpointSystemOne}},
	}
}

// TestCopilotDecisionTargets: a decision request (either endpoint's flavor) for
// a Copilot decision row builds the Copilot target with the row's route. The
// /v1/decisions row passes OpenAI Decisions through and translates System One
// to it (withVendorDecisionRoute); the /v1/systemone row passes System One
// through and translates OpenAI Decisions to it (ADR-098's translator). Both
// sit on the OpenAI-compatible client with no path prefix and carry the Copilot
// common fields; the verdict marks say which wire the row answers natively.
func TestCopilotDecisionTargets(t *testing.T) {
	rows := copilotDecisionRows("acc_cop")
	cases := []struct {
		name                 string
		row                  VendorAccountModel
		wantDecisions        EndpointMode
		wantSystemOne        EndpointMode
		wantDecisionModel    bool
		wantSystemOneModel   bool
		wantDecisionsRoute   EndpointMode
		wantSystemOneRoute   EndpointMode
		wantRoutesForVerdict bool
	}{
		{"decisions row", rows[0], EndpointModePassthrough, EndpointModeTranslate, true, false, EndpointModePassthrough, EndpointModeTranslate, true},
		{"systemone row", rows[1], EndpointModeTranslate, EndpointModePassthrough, false, true, EndpointModeTranslate, EndpointModePassthrough, true},
	}
	for _, tc := range cases {
		for _, flavor := range decisionFlavors {
			t.Run(tc.name+"/"+flavor, func(t *testing.T) {
				target, ok := vendorAccountModelTarget(copilotTestAccount(), tc.row, ownerToken(), decisionRequest(tc.row.GatewayModel, flavor), NormalizeAPIFlavor(flavor))
				if !ok {
					t.Fatal("vendorAccountModelTarget ok = false, want the Copilot decision target")
				}
				if target.Provider != ProviderVendorOpenAI || target.OpenAIPathPrefix != OpenAIPathPrefixNone {
					t.Errorf("Provider/OpenAIPathPrefix = %q/%q, want %q/%q", target.Provider, target.OpenAIPathPrefix, ProviderVendorOpenAI, OpenAIPathPrefixNone)
				}
				if !target.Subscription || target.Vendor != VendorGitHubCopilot || target.VendorAccountID != "acc_cop" || target.APIToken != "" || target.Endpoint != "" || target.Masquerade != "" {
					t.Errorf("common fields wrong: %+v", target)
				}
				if target.ExtraHeaders["Copilot-Integration-Id"] == "" || len(target.ExtraHeaders) != 5 {
					t.Errorf("ExtraHeaders = %v, want the five static Copilot headers", target.ExtraHeaders)
				}
				if target.ProviderModel != tc.row.UpstreamModel || target.Model != tc.row.GatewayModel {
					t.Errorf("Model/ProviderModel = %q/%q, want %q/%q", target.Model, target.ProviderModel, tc.row.GatewayModel, tc.row.UpstreamModel)
				}
				if !slices.Equal(target.APIFlavors, []string{APIFlavorDecisions}) {
					t.Errorf("APIFlavors = %v, want [decisions]", target.APIFlavors)
				}
				if target.DecisionsMode != tc.wantDecisions || target.SystemOneMode != tc.wantSystemOne {
					t.Errorf("DecisionsMode/SystemOneMode = %q/%q, want %q/%q", target.DecisionsMode, target.SystemOneMode, tc.wantDecisions, tc.wantSystemOne)
				}
				if target.VendorDecisionModel != tc.wantDecisionModel || target.VendorSystemOneModel != tc.wantSystemOneModel {
					t.Errorf("VendorDecisionModel/VendorSystemOneModel = %v/%v, want %v/%v", target.VendorDecisionModel, target.VendorSystemOneModel, tc.wantDecisionModel, tc.wantSystemOneModel)
				}
				if target.DecisionEmulated {
					t.Error("DecisionEmulated = true, want a native route")
				}
				// The gateway's post-resolve route over the target's own modes and
				// verdict marks settles to the row's route on both endpoints.
				kind := target.EffectiveKind()
				if route, ok := EffectiveDecisionsRoute(kind, target.DecisionsMode, target.VendorSystemOneModel, target.VendorDecisionModel); route != tc.wantDecisionsRoute || ok != tc.wantRoutesForVerdict {
					t.Errorf("EffectiveDecisionsRoute = %q/%v, want %q/true", route, ok, tc.wantDecisionsRoute)
				}
				if route, ok := EffectiveSystemOneRoute(kind, target.SystemOneMode, target.VendorSystemOneModel, target.VendorDecisionModel); route != tc.wantSystemOneRoute || ok != tc.wantRoutesForVerdict {
					t.Errorf("EffectiveSystemOneRoute = %q/%v, want %q/true", route, ok, tc.wantSystemOneRoute)
				}
			})
		}
	}
	// A chat request for a decision row builds no target, and a decision request
	// for a chat row builds none either.
	if _, ok := vendorAccountModelTarget(copilotTestAccount(), rows[0], ownerToken(), inference.Request{Model: rows[0].GatewayModel, APIFlavor: "openai_chat_completions"}, APIFlavorOpenAI); ok {
		t.Error("a chat request for the decisions row built a target")
	}
	chat := VendorAccountModel{GatewayModel: "gpt-5.3-codex", UpstreamModel: "gpt-5.3-codex", Endpoints: []string{CopilotEndpointResponses}}
	if _, ok := vendorAccountModelTarget(copilotTestAccount(), chat, ownerToken(), decisionRequest(chat.GatewayModel, APIFlavorOpenAIDecisions), APIFlavorDecisions); ok {
		t.Error("a decision request for a chat row built a target")
	}
}

// TestCopilotDecisionRowServedFlavors: the shared per-row rule lists a decision
// row under the decisions flavor only, and the decision-model predicates read
// the same endpoints.
func TestCopilotDecisionRowServedFlavors(t *testing.T) {
	acc := copilotTestAccount()
	rows := copilotDecisionRows(acc.ID)
	for _, m := range rows {
		if got := CopilotRowServedFlavors(m); !slices.Equal(got, []string{APIFlavorDecisions}) {
			t.Errorf("CopilotRowServedFlavors(%s) = %v, want [decisions]", m.GatewayModel, got)
		}
		if !IsVendorDecisionModel(acc, m) {
			t.Errorf("IsVendorDecisionModel(%s) = false, want true", m.GatewayModel)
		}
	}
	if IsVendorSystemOneModel(acc, rows[0]) || !IsVendorSystemOneModel(acc, rows[1]) {
		t.Error("IsVendorSystemOneModel must be true for the /v1/systemone row only")
	}
	chat := VendorAccountModel{UpstreamModel: "gpt-6-luna", Endpoints: []string{CopilotEndpointResponses}}
	if IsVendorDecisionModel(acc, chat) || IsVendorSystemOneModel(acc, chat) {
		t.Error("a Copilot chat row named like the OpenAI decision model is not a decision model")
	}
	// Endpoints decide only for Copilot: an OpenAI api-key row carrying them is
	// still judged by the allowlist.
	oai := VendorAccount{ID: "acc_oai", Vendor: VendorOpenAI, AuthType: VendorAuthAPIKey, Status: VendorAccountStatusActive}
	if IsVendorDecisionModel(oai, rows[1]) || IsVendorSystemOneModel(oai, rows[1]) {
		t.Error("a non-Copilot row became a decision model by its endpoints")
	}
}

// TestCopilotDecisionRequestAdmitted: a decision request reaches a Copilot
// account's decision rows end to end through Resolve, while an OpenAI
// subscription account without the emulation opt-ins is still refused.
func TestCopilotDecisionRequestAdmitted(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	store := NewMemoryStore()
	acc := copilotTestAccount()
	acc.CreatedAt, acc.UpdatedAt = now, now
	must(t, store.CreateVendorAccount(ctx, acc))
	must(t, store.SetVendorAccountModels(ctx, acc.ID, copilotDecisionRows(acc.ID)))
	seedDecisionVendorAccount(t, store, now, "acc_openai_sub", VendorOpenAI, VendorAuthSubscription, "", vendorDecisionModel)
	resolver := vendorResolver(store, now, true, vendorRoutingModeVendorFirst)

	for _, model := range []string{"gpt-6-luna-decisions", "microsoft-decision-1-1"} {
		for _, flavor := range decisionFlavors {
			target, err := resolver.Resolve(ctx, ownerToken(), decisionRequest(model, flavor))
			if err != nil {
				t.Fatalf("Resolve(%s, %s) = %v, want the Copilot decision target", model, flavor, err)
			}
			if target.Vendor != VendorGitHubCopilot || target.VendorAccountID != acc.ID || !slices.Contains(target.APIFlavors, APIFlavorDecisions) {
				t.Fatalf("Resolve(%s, %s) = %+v, want the Copilot decision target", model, flavor, target)
			}
		}
	}
	for _, flavor := range decisionFlavors {
		if target, err := resolver.Resolve(ctx, ownerToken(), decisionRequest(vendorDecisionModel, flavor)); !errors.Is(err, ErrNoModelRoute) {
			t.Fatalf("Resolve(%s, OpenAI subscription) = %+v, %v; want ErrNoModelRoute without emulation", flavor, target, err)
		}
	}
}

// copilotImageModel is the image model of the 2026-12-13 live catalog: type
// image, endpoints /v1/images/generations and /v1/images/edits.
const copilotImageModel = "gpt-image-2.5-flare"

// imageRequest is the request an images endpoint hands Resolve: the
// openai_images flavor and the endpoint's one capability (image for
// generations, image_edit for edits).
func imageRequest(model, capability string) inference.Request {
	return inference.Request{Model: model, APIFlavor: APIFlavorOpenAIImages, RequiredCapabilities: []string{capability}}
}

// TestVendorImagesReachOnlyCopilotAndOpenAISubscriptionRows: an images
// request (generation or edit) reaches a GitHub Copilot image row or an OpenAI
// subscription image row and no other vendor account. An OpenAI api-key and an
// Anthropic account that serve the same name and come first in the account
// order are passed over; with only them, the request has no vendor route at
// all.
func TestVendorImagesReachOnlyCopilotAndOpenAISubscriptionRows(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	store := NewMemoryStore()
	seedDecisionVendorAccount(t, store, now, "acc_a_openai", VendorOpenAI, VendorAuthAPIKey, "", copilotImageModel, "gpt-image-1")
	seedDecisionVendorAccount(t, store, now, "acc_b_anthropic", VendorAnthropic, VendorAuthAPIKey, "", copilotImageModel, "gpt-image-1")
	seedDecisionVendorAccount(t, store, now, "acc_b_oaisub", VendorOpenAI, VendorAuthSubscription, "", "gpt-image-1")
	// The subscription account lists a real image row (endpoints), which no
	// api-key account ever does; only that row is servable.
	must(t, store.SetVendorAccountModels(ctx, "acc_b_oaisub", []VendorAccountModel{
		{AccountID: "acc_b_oaisub", GatewayModel: OpenAISubscriptionImageModel, UpstreamModel: OpenAISubscriptionImageModel, APIFlavor: APIFlavorOpenAI, Endpoints: []string{CopilotEndpointImagesGenerations, CopilotEndpointImagesEdits}},
	}))
	acc := copilotTestAccount()
	acc.CreatedAt, acc.UpdatedAt = now, now
	must(t, store.CreateVendorAccount(ctx, acc))
	must(t, store.SetVendorAccountModels(ctx, acc.ID, []VendorAccountModel{
		{AccountID: acc.ID, GatewayModel: copilotImageModel, UpstreamModel: copilotImageModel, APIFlavor: APIFlavorOpenAI, Endpoints: []string{CopilotEndpointImagesGenerations, CopilotEndpointImagesEdits}},
	}))
	resolver := vendorResolver(store, now, true, vendorRoutingModeVendorFirst)

	for _, capability := range []string{CapabilityImage, CapabilityImageEdit} {
		target, err := resolver.Resolve(ctx, ownerToken(), imageRequest(copilotImageModel, capability))
		if err != nil {
			t.Fatalf("Resolve(%s, %s) = %v, want the Copilot image target", copilotImageModel, capability, err)
		}
		if target.VendorAccountID != acc.ID || target.Vendor != VendorGitHubCopilot {
			t.Fatalf("Resolve(%s, %s) = account %q vendor %q, want only the Copilot account", copilotImageModel, capability, target.VendorAccountID, target.Vendor)
		}
		// The subscription account serves its image row alongside Copilot.
		if target, err := resolver.Resolve(ctx, ownerToken(), imageRequest(OpenAISubscriptionImageModel, capability)); err != nil || target.VendorAccountID != "acc_b_oaisub" {
			t.Fatalf("Resolve(%s, %s) = %+v, %v; want the OpenAI subscription account", OpenAISubscriptionImageModel, capability, target, err)
		}
		// A name only the other vendors serve has no vendor route for images.
		if target, err := resolver.Resolve(ctx, ownerToken(), imageRequest("gpt-image-1", capability)); !errors.Is(err, ErrNoModelRoute) {
			t.Fatalf("Resolve(gpt-image-1, %s) = %+v, %v; want ErrNoModelRoute (no non-Copilot account serves images)", capability, target, err)
		}
	}
	// Each other account is refused by the per-account gate itself.
	for _, id := range []string{"acc_a_openai", "acc_b_anthropic"} {
		other, err := store.VendorAccountByID(ctx, id)
		must(t, err)
		if resolver.vendorAccountUsable(other, ownerToken(), APIFlavorOpenAIImages, false) {
			t.Errorf("vendorAccountUsable(%s, openai_images) = true, want only Copilot and OpenAI subscription accounts", id)
		}
	}
	sub, err := store.VendorAccountByID(ctx, "acc_b_oaisub")
	must(t, err)
	if !resolver.vendorAccountUsable(sub, ownerToken(), APIFlavorOpenAIImages, false) {
		t.Error("vendorAccountUsable(OpenAI subscription, openai_images) = false, want true")
	}
	if !resolver.vendorAccountUsable(acc, ownerToken(), APIFlavorOpenAIImages, false) {
		t.Error("vendorAccountUsable(Copilot, openai_images) = false, want true")
	}
}

// TestCopilotImageTarget: an images request for a Copilot image row builds the
// image target -- OpenAI-compatible client, no path prefix (the images paths
// are absolute), the openai_images flavor only, the Copilot common fields --
// for the capability whose endpoint the row lists, and nothing otherwise.
func TestCopilotImageTarget(t *testing.T) {
	both := VendorAccountModel{AccountID: "acc_cop", GatewayModel: copilotImageModel, UpstreamModel: copilotImageModel, Endpoints: []string{CopilotEndpointImagesGenerations, CopilotEndpointImagesEdits}}
	genOnly := VendorAccountModel{AccountID: "acc_cop", GatewayModel: "gen-only", UpstreamModel: "gen-only", Endpoints: []string{CopilotEndpointImagesGenerations}}
	chat := VendorAccountModel{AccountID: "acc_cop", GatewayModel: "gpt-5.3-codex", UpstreamModel: "gpt-5.3-codex", Endpoints: []string{CopilotEndpointResponses}}
	for _, capability := range []string{CapabilityImage, CapabilityImageEdit} {
		target, ok := vendorAccountModelTarget(copilotTestAccount(), both, ownerToken(), imageRequest(copilotImageModel, capability), APIFlavorOpenAIImages)
		if !ok {
			t.Fatalf("%s: vendorAccountModelTarget ok = false, want the Copilot image target", capability)
		}
		if target.Provider != ProviderVendorOpenAI || target.OpenAIPathPrefix != OpenAIPathPrefixNone {
			t.Errorf("%s: Provider/OpenAIPathPrefix = %q/%q, want %q/%q", capability, target.Provider, target.OpenAIPathPrefix, ProviderVendorOpenAI, OpenAIPathPrefixNone)
		}
		if !slices.Equal(target.APIFlavors, []string{APIFlavorOpenAIImages}) {
			t.Errorf("%s: APIFlavors = %v, want [openai_images]", capability, target.APIFlavors)
		}
		if !target.Subscription || target.Vendor != VendorGitHubCopilot || target.VendorAccountID != "acc_cop" || target.APIToken != "" || target.Endpoint != "" || target.Masquerade != "" {
			t.Errorf("%s: common fields wrong: %+v", capability, target)
		}
		if target.ExtraHeaders["Copilot-Integration-Id"] == "" || len(target.ExtraHeaders) != 5 {
			t.Errorf("%s: ExtraHeaders = %v, want the five static Copilot headers", capability, target.ExtraHeaders)
		}
		if target.ProviderModel != copilotImageModel || target.Model != copilotImageModel || target.APIFlavor != APIFlavorOpenAIImages {
			t.Errorf("%s: Model/ProviderModel/APIFlavor = %q/%q/%q", capability, target.Model, target.ProviderModel, target.APIFlavor)
		}
		if target.MessagesMode != "" || target.ResponsesMode != "" || target.DecisionsMode != "" || target.SystemOneMode != "" {
			t.Errorf("%s: endpoint modes set on an image target: %+v", capability, target)
		}
	}
	if _, ok := vendorAccountModelTarget(copilotTestAccount(), genOnly, ownerToken(), imageRequest("gen-only", CapabilityImage), APIFlavorOpenAIImages); !ok {
		t.Error("a generations row refused a generation")
	}
	if _, ok := vendorAccountModelTarget(copilotTestAccount(), genOnly, ownerToken(), imageRequest("gen-only", CapabilityImageEdit), APIFlavorOpenAIImages); ok {
		t.Error("a generations-only row built an edit target")
	}
	if _, ok := vendorAccountModelTarget(copilotTestAccount(), chat, ownerToken(), imageRequest(chat.GatewayModel, CapabilityImage), APIFlavorOpenAIImages); ok {
		t.Error("an images request for a chat row built a target")
	}
	// A chat or decision request for the image row builds none either.
	if _, ok := vendorAccountModelTarget(copilotTestAccount(), both, ownerToken(), inference.Request{Model: copilotImageModel, APIFlavor: "openai_chat_completions"}, APIFlavorOpenAI); ok {
		t.Error("a chat request for the image row built a target")
	}
	if _, ok := vendorAccountModelTarget(copilotTestAccount(), both, ownerToken(), decisionRequest(copilotImageModel, APIFlavorOpenAIDecisions), APIFlavorDecisions); ok {
		t.Error("a decision request for the image row built a target")
	}
}

// TestCopilotImageRowServedFlavors: the shared per-row rule lists an image row
// under openai_images only, a chat row never under it, and the per-capability
// image verdict reads the same endpoints (Copilot accounts only).
func TestCopilotImageRowServedFlavors(t *testing.T) {
	acc := copilotTestAccount()
	both := VendorAccountModel{UpstreamModel: copilotImageModel, Endpoints: []string{CopilotEndpointImagesGenerations, CopilotEndpointImagesEdits}}
	editOnly := VendorAccountModel{UpstreamModel: "edit-only", Endpoints: []string{CopilotEndpointImagesEdits}}
	chat := VendorAccountModel{UpstreamModel: "gpt-5.3-codex", Endpoints: []string{CopilotEndpointResponses}}
	for _, m := range []VendorAccountModel{both, editOnly} {
		if got := CopilotRowServedFlavors(m); !slices.Equal(got, []string{APIFlavorOpenAIImages}) {
			t.Errorf("CopilotRowServedFlavors(%s) = %v, want [openai_images]", m.UpstreamModel, got)
		}
	}
	if got := CopilotRowServedFlavors(chat); slices.Contains(got, APIFlavorOpenAIImages) {
		t.Errorf("CopilotRowServedFlavors(chat row) = %v, want no openai_images", got)
	}
	cases := []struct {
		m             VendorAccountModel
		image, edited bool
	}{{both, true, true}, {editOnly, false, true}, {chat, false, false}}
	for _, tc := range cases {
		if got := IsVendorImageModel(acc, tc.m, CapabilityImage); got != tc.image {
			t.Errorf("IsVendorImageModel(%s, image) = %v, want %v", tc.m.UpstreamModel, got, tc.image)
		}
		if got := IsVendorImageModel(acc, tc.m, CapabilityImageEdit); got != tc.edited {
			t.Errorf("IsVendorImageModel(%s, image_edit) = %v, want %v", tc.m.UpstreamModel, got, tc.edited)
		}
	}
	oai := VendorAccount{ID: "acc_oai", Vendor: VendorOpenAI, AuthType: VendorAuthAPIKey, Status: VendorAccountStatusActive}
	if IsVendorImageModel(oai, both, CapabilityImage) || IsVendorImageModel(oai, both, CapabilityImageEdit) {
		t.Error("a non-Copilot row became an image model by its endpoints")
	}
}

// TestVendorImagesRequestShape: only an images request carrying exactly one
// images capability opts into the vendor path; the images flavor without it,
// or with anything beside it, and an images capability on another flavor stay
// self-hosted.
func TestVendorImagesRequestShape(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	store := NewMemoryStore()
	acc := copilotTestAccount()
	acc.CreatedAt, acc.UpdatedAt = now, now
	must(t, store.CreateVendorAccount(ctx, acc))
	must(t, store.SetVendorAccountModels(ctx, acc.ID, []VendorAccountModel{
		{AccountID: acc.ID, GatewayModel: copilotImageModel, UpstreamModel: copilotImageModel, APIFlavor: APIFlavorOpenAI, Endpoints: []string{CopilotEndpointImagesGenerations, CopilotEndpointImagesEdits}},
	}))
	resolver := vendorResolver(store, now, true, vendorRoutingModeVendorFirst)
	cases := []struct {
		name   string
		flavor string
		caps   []string
	}{
		{"images without a capability", APIFlavorOpenAIImages, nil},
		{"image plus vision", APIFlavorOpenAIImages, []string{CapabilityImage, CapabilityVision}},
		{"image and image_edit", APIFlavorOpenAIImages, []string{CapabilityImage, CapabilityImageEdit}},
		{"image on chat", "openai_chat_completions", []string{CapabilityImage}},
		{"image_edit on chat", "openai_chat_completions", []string{CapabilityImageEdit}},
		{"speech on images", APIFlavorOpenAIImages, []string{CapabilitySpeech}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := inference.Request{Model: copilotImageModel, APIFlavor: tc.flavor, RequiredCapabilities: tc.caps}
			if target, err := resolver.Resolve(ctx, ownerToken(), req); err == nil || target.VendorAccountID != "" {
				t.Fatalf("Resolve = %+v, %v; want no vendor target", target, err)
			}
		})
	}
}

// copilotUsageFailingStore is a MemoryStore whose usage-snapshot read fails and
// counts its calls.
type copilotUsageFailingStore struct {
	*MemoryStore
	usageReads int
}

func (s *copilotUsageFailingStore) VendorAccountUsageByID(context.Context, string) (VendorAccountUsage, bool, error) {
	s.usageReads++
	return VendorAccountUsage{}, false, errors.New("usage store down")
}

// TestResolveReadsCopilotUsageOnlyForMatch: the exhaustion check runs for the
// Copilot account whose row matched the request only. A request for a model
// the Copilot account does not carry costs no usage read and is not failed by
// an unreadable snapshot; a request it does match still fails closed (R12).
func TestResolveReadsCopilotUsageOnlyForMatch(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	store := &copilotUsageFailingStore{MemoryStore: NewMemoryStore()}
	copilotAccountServing(t, store.MemoryStore, now, "acc_a")
	seedVendorAccount(t, store.MemoryStore, now, "acc_openai", vendorOwner, VendorOpenAI, vendorKey, "", "gpt-4o", APIFlavorOpenAI)
	resolver := vendorResolver(store, now, true, vendorRoutingModeVendorFirst)

	target, err := resolver.Resolve(ctx, ownerToken(), inference.Request{Model: "gpt-4o", APIFlavor: "openai_chat"})
	if err != nil || target.VendorAccountID != "acc_openai" {
		t.Fatalf("Resolve(gpt-4o) = %+v, %v; want account acc_openai", target, err)
	}
	if store.usageReads != 0 {
		t.Fatalf("usage reads = %d for a model the Copilot account does not carry, want 0", store.usageReads)
	}

	if _, err := resolver.Resolve(ctx, ownerToken(), inference.Request{Model: "gpt-5.3-codex", APIFlavor: "openai_chat"}); err == nil {
		t.Fatal("Resolve(gpt-5.3-codex) with an unreadable snapshot succeeded, want the store error (fail closed)")
	}
	if store.usageReads != 1 {
		t.Fatalf("usage reads = %d for the matching Copilot account, want 1", store.usageReads)
	}
}

// TestCopilotDecisionEndpointIsTheDecisionPredicate: the listing's
// decision-endpoint rule for a Copilot row is IsVendorDecisionModel, the
// predicate the resolver's decision verdicts are made of, for every endpoint mix.
func TestCopilotDecisionEndpointIsTheDecisionPredicate(t *testing.T) {
	acc := copilotTestAccount()
	for _, endpoints := range [][]string{
		nil,
		{CopilotEndpointChat},
		{CopilotEndpointDecisions},
		{CopilotEndpointSystemOne},
		{CopilotEndpointDecisions, CopilotEndpointSystemOne},
		{CopilotEndpointResponses, CopilotEndpointSystemOne},
	} {
		m := VendorAccountModel{UpstreamModel: "m", Endpoints: endpoints}
		want := IsVendorOpenAIDecisionsModel(acc, m) || IsVendorSystemOneModel(acc, m)
		if got := copilotHasDecisionEndpoint(m); got != want {
			t.Errorf("copilotHasDecisionEndpoint(%v) = %v, resolver predicates say %v", endpoints, got, want)
		}
		if got := slices.Contains(CopilotRowServedFlavors(m), APIFlavorDecisions); got != want {
			t.Errorf("CopilotRowServedFlavors(%v) decisions = %v, want %v", endpoints, got, want)
		}
	}
}
