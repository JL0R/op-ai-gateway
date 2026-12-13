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
	t.Run("the only account exhausted is no route", func(t *testing.T) {
		store := NewMemoryStore()
		copilotAccountServing(t, store, now, "acc_a")
		exhaustCopilot(t, store, now, "acc_a", &reset)
		_, err := vendorResolver(store, now, true, vendorRoutingModeVendorFirst).Resolve(ctx, ownerToken(), req)
		if !errors.Is(err, ErrNoModelRoute) {
			t.Fatalf("Resolve err = %v, want ErrNoModelRoute", err)
		}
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
// client gets the ordinary no-route answer (a 4xx, never a 500) until a reset.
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
	target, err := f.r.Resolve(ctx, groupToken(), inference.Request{Model: "gpt-5.3-codex", APIFlavor: "openai_chat"})
	if !errors.Is(err, ErrNoModelRoute) {
		t.Fatalf("Resolve = %+v, %v, want ErrNoModelRoute", target, err)
	}
}
