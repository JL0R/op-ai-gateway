// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"testing"
)

func TestApplicationNativeAPI(t *testing.T) {
	cases := []struct {
		name      string
		responses routing.EndpointMode
		messages  routing.EndpointMode
		want      string
	}{
		{"messages passthrough", routing.EndpointModeTranslate, routing.EndpointModePassthrough, WireMessages},
		{"responses passthrough only", routing.EndpointModePassthrough, routing.EndpointModeTranslate, WireResponses},
		{"both passthrough", routing.EndpointModePassthrough, routing.EndpointModePassthrough, WireMessages},
		{"translate", routing.EndpointModeTranslate, routing.EndpointModeTranslate, WireChatCompletions},
		{"disabled", routing.EndpointModeDisabled, routing.EndpointModeDisabled, WireChatCompletions},
		{"auto", routing.EndpointModeAuto, routing.EndpointModeAuto, WireChatCompletions},
		{"unset", "", "", WireChatCompletions},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := applicationNativeAPI(routing.Application{ResponsesMode: tc.responses, MessagesMode: tc.messages})
			if got != tc.want {
				t.Fatalf("applicationNativeAPI = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestVendorNativeAPI(t *testing.T) {
	copilot := routing.VendorAccount{Vendor: routing.VendorGitHubCopilot, AuthType: routing.VendorAuthSubscription}
	cases := []struct {
		name string
		acc  routing.VendorAccount
		m    routing.VendorAccountModel
		want string
	}{
		{"anthropic api key", routing.VendorAccount{Vendor: routing.VendorAnthropic, AuthType: routing.VendorAuthAPIKey}, routing.VendorAccountModel{}, WireMessages},
		{"anthropic subscription", routing.VendorAccount{Vendor: routing.VendorAnthropic, AuthType: routing.VendorAuthSubscription}, routing.VendorAccountModel{}, WireMessages},
		{"openai api key", routing.VendorAccount{Vendor: routing.VendorOpenAI, AuthType: routing.VendorAuthAPIKey}, routing.VendorAccountModel{}, WireResponses},
		{"openai subscription", routing.VendorAccount{Vendor: routing.VendorOpenAI, AuthType: routing.VendorAuthSubscription}, routing.VendorAccountModel{}, WireResponses},
		{"gemini", routing.VendorAccount{Vendor: routing.VendorGoogleNative, AuthType: routing.VendorAuthAPIKey}, routing.VendorAccountModel{}, WireChatCompletions},
		{"openai-compatible", routing.VendorAccount{Vendor: routing.VendorOpenRouter, AuthType: routing.VendorAuthAPIKey}, routing.VendorAccountModel{}, WireChatCompletions},
		{"copilot messages before chat", copilot, routing.VendorAccountModel{Endpoints: []string{routing.CopilotEndpointChat, routing.CopilotEndpointMessages}}, WireMessages},
		{"copilot responses", copilot, routing.VendorAccountModel{Endpoints: []string{routing.CopilotEndpointResponses}}, WireResponses},
		{"copilot chat only", copilot, routing.VendorAccountModel{Endpoints: []string{routing.CopilotEndpointChat}}, WireChatCompletions},
		{"copilot no chat endpoint", copilot, routing.VendorAccountModel{Endpoints: []string{routing.CopilotEndpointImagesGenerations}}, ""},
		{"unknown vendor", routing.VendorAccount{Vendor: "nope"}, routing.VendorAccountModel{}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := vendorNativeAPI(tc.acc, tc.m); got != tc.want {
				t.Fatalf("vendorNativeAPI = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFoldNativeAPI(t *testing.T) {
	cases := []struct {
		name  string
		wires []string
		want  string
	}{
		{"agree", []string{WireMessages, WireMessages}, WireMessages},
		{"disagree", []string{WireMessages, WireChatCompletions}, ""},
		{"empty", []string{}, ""},
		{"nil", nil, ""},
		{"one unknown", []string{WireMessages, ""}, ""},
		{"all unknown", []string{"", ""}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := foldNativeAPI(tc.wires); got != tc.want {
				t.Fatalf("foldNativeAPI(%v) = %q, want %q", tc.wires, got, tc.want)
			}
		})
	}
}

// offerWireModel seeds a local model on its own server and application with
// the given endpoint modes, serving both chat dialects.
func offerWireModel(t *testing.T, rs *routing.MemoryStore, id, gateway string, responses, messages routing.EndpointMode) {
	t.Helper()
	ctx := context.Background()
	srvID, appID := "srv_"+id, "app_"+id
	if err := rs.CreateAIServer(ctx, routing.AIServer{ID: srvID, Name: srvID, Domain: srvID + ".test", Status: routing.ServerStatusActive, HealthStatus: routing.HealthHealthy, CreatedAt: offeringTime, UpdatedAt: offeringTime}); err != nil {
		t.Fatalf("CreateAIServer %s: %v", srvID, err)
	}
	if err := rs.CreateApplication(ctx, routing.Application{ID: appID, ServerID: srvID, Type: routing.ProviderVLLM, Port: 8000, Scheme: "https", APIFlavors: []string{routing.APIFlavorOpenAI, routing.APIFlavorAnthropic}, ResponsesMode: responses, MessagesMode: messages, Status: routing.ServerStatusActive, CreatedAt: offeringTime, UpdatedAt: offeringTime}); err != nil {
		t.Fatalf("CreateApplication %s: %v", appID, err)
	}
	if err := rs.CreateMapping(ctx, routing.ModelMapping{ID: appID + "_map", ApplicationID: appID, GatewayModelName: gateway, AppModelName: gateway + "-up", Status: routing.ServerStatusActive, CreatedAt: offeringTime, UpdatedAt: offeringTime}); err != nil {
		t.Fatalf("CreateMapping %s: %v", gateway, err)
	}
}

// TestModelsNativeAPIForGroupsAndAliases: the native wire is a per-name fold
// over every backend the name can reach. A group carries one only when all of
// its members agree, an alias (manual or generated) carries its target's, and
// a name a local model shares with a vendor model whose wire differs gets none.
func TestModelsNativeAPIForGroupsAndAliases(t *testing.T) {
	t.Run("local models, groups and aliases", func(t *testing.T) {
		ctx := context.Background()
		rs := routing.NewMemoryStore()
		offerWireModel(t, rs, "msg_a", "msg-a", routing.EndpointModeTranslate, routing.EndpointModePassthrough)
		offerWireModel(t, rs, "msg_b", "msg-b", routing.EndpointModeTranslate, routing.EndpointModePassthrough)
		offerWireModel(t, rs, "resp", "resp-c", routing.EndpointModePassthrough, routing.EndpointModeTranslate)
		offerWireModel(t, rs, "chat", "chat-d", routing.EndpointModeTranslate, routing.EndpointModeTranslate)
		offerGroup(t, rs, "grp_same", "same-wire", "msg-a", "msg-b")
		offerGroup(t, rs, "grp_mixed", "mixed-wire", "msg-a", "chat-d")

		token := auth.Token{UserID: "usr_wire", ClaudeModelAliases: true, ModelOverrideRules: store.AuthModelOverrideRules(map[string]store.ModelOverrideRule{
			"alias-msg":   {To: "msg-a", Offer: true},
			"alias-resp":  {To: "resp-c", Offer: true},
			"alias-mixed": {To: "mixed-wire", Offer: true},
		})}
		resp := offerSvc(rs, nil).Models(ctx, token)
		byID := modelsByID(resp)

		want := map[string]string{
			"msg-a":       WireMessages,
			"msg-b":       WireMessages,
			"resp-c":      WireResponses,
			"chat-d":      WireChatCompletions,
			"same-wire":   WireMessages,
			"mixed-wire":  "",
			"alias-msg":   WireMessages,
			"alias-resp":  WireResponses,
			"alias-mixed": "",
		}
		for id, wire := range want {
			row, ok := byID[id]
			if !ok {
				t.Errorf("%s missing from Models()", id)
				continue
			}
			if row.NativeAPI != wire {
				t.Errorf("%s native_api = %q, want %q", id, row.NativeAPI, wire)
			}
		}

		generated := claudeAliasRows(resp)
		for target, wire := range map[string]string{"msg-a": WireMessages, "chat-d": WireChatCompletions, "mixed-wire": ""} {
			row, ok := generated[target]
			if !ok {
				t.Errorf("no generated Claude alias row for %s", target)
				continue
			}
			if row.NativeAPI != wire {
				t.Errorf("generated alias of %s native_api = %q, want %q", target, row.NativeAPI, wire)
			}
		}
	})

	t.Run("name shared by a local model and a vendor model", func(t *testing.T) {
		e := newVendorListingEnv(t)
		acc := routing.VendorAccount{
			ID: "acc_wire_anth", OwnerUserID: grantOwner, Vendor: routing.VendorAnthropic, AuthType: routing.VendorAuthAPIKey,
			Name: "anth", Status: routing.VendorAccountStatusActive, APIKey: "enc:key", CreatedAt: e.now, UpdatedAt: e.now,
		}
		if err := e.routes.CreateVendorAccount(e.ctx, acc); err != nil {
			t.Fatal(err)
		}
		if err := e.routes.SetVendorAccountModels(e.ctx, acc.ID, []routing.VendorAccountModel{
			{AccountID: acc.ID, GatewayModel: "shared-wire", UpstreamModel: "shared-wire", APIFlavor: routing.APIFlavorAnthropic},
			{AccountID: acc.ID, GatewayModel: "anth-only", UpstreamModel: "anth-only", APIFlavor: routing.APIFlavorAnthropic},
		}); err != nil {
			t.Fatal(err)
		}
		offerWireModel(t, e.routes, "shared_local", "shared-wire", routing.EndpointModeTranslate, routing.EndpointModeTranslate)

		principal := userPrincipal(grantOwner)
		principal.ModelOverrideRules = store.AuthModelOverrideRules(map[string]store.ModelOverrideRule{
			"alias-shared": {To: "shared-wire", Offer: true},
		})
		byID := modelsByID(e.svc.Models(e.ctx, principal))
		for id, wire := range map[string]string{"shared-wire": "", "anth-only": WireMessages, "alias-shared": ""} {
			row, ok := byID[id]
			if !ok {
				t.Errorf("%s missing from Models()", id)
				continue
			}
			if row.NativeAPI != wire {
				t.Errorf("%s native_api = %q, want %q", id, row.NativeAPI, wire)
			}
		}
	})
}
