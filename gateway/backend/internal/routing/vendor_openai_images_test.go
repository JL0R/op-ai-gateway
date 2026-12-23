package routing

import (
	"context"
	"errors"
	"op-ai-gateway/internal/inference"
	"slices"
	"testing"
	"time"
)

func openAISubImageRow() VendorAccountModel {
	return VendorAccountModel{
		AccountID: "acc_sub", GatewayModel: OpenAISubscriptionImageModel, UpstreamModel: OpenAISubscriptionImageModel,
		APIFlavor: APIFlavorOpenAI, Endpoints: []string{CopilotEndpointImagesGenerations, CopilotEndpointImagesEdits},
	}
}

func openAISubAccount() VendorAccount {
	return VendorAccount{ID: "acc_sub", OwnerUserID: vendorOwner, Vendor: VendorOpenAI, AuthType: VendorAuthSubscription, Status: VendorAccountStatusActive}
}

// TestOpenAISubscriptionImageTarget: an image row of an OpenAI subscription
// account builds the ChatGPT-backend target on the openai_images flavor only.
func TestOpenAISubscriptionImageTarget(t *testing.T) {
	for _, capability := range []string{CapabilityImage, CapabilityImageEdit} {
		tg, ok := openAISubscriptionImageTarget(openAISubAccount(), openAISubImageRow(), OpenAISubscriptionImageModel, APIFlavorOpenAIImages, capability)
		if !ok {
			t.Fatalf("%s: ok = false, want the subscription image target", capability)
		}
		if tg.Provider != ProviderVendorOpenAISubscription || tg.Endpoint != "https://chatgpt.com/backend-api/codex" || !tg.Subscription {
			t.Errorf("%s: Provider/Endpoint/Subscription = %q/%q/%v", capability, tg.Provider, tg.Endpoint, tg.Subscription)
		}
		if !slices.Equal(tg.APIFlavors, []string{APIFlavorOpenAIImages}) || tg.ResponsesMode != "" {
			t.Errorf("%s: APIFlavors/ResponsesMode = %v/%q", capability, tg.APIFlavors, tg.ResponsesMode)
		}
		if tg.ProviderModel != OpenAISubscriptionImageModel || tg.ExtraHeaders["originator"] != "codex_cli_rs" {
			t.Errorf("%s: ProviderModel/originator = %q/%q", capability, tg.ProviderModel, tg.ExtraHeaders["originator"])
		}
	}
	genOnly := openAISubImageRow()
	genOnly.Endpoints = []string{CopilotEndpointImagesGenerations}
	if _, ok := openAISubscriptionImageTarget(openAISubAccount(), genOnly, OpenAISubscriptionImageModel, APIFlavorOpenAIImages, CapabilityImageEdit); ok {
		t.Error("a generations-only row built an edit target")
	}
}

func TestOpenAIAPIKeyAccountServesNoImages(t *testing.T) {
	acc := openAISubAccount()
	acc.AuthType = VendorAuthAPIKey
	for _, capability := range []string{CapabilityImage, CapabilityImageEdit} {
		if IsVendorImageModel(acc, openAISubImageRow(), capability) {
			t.Errorf("api-key OpenAI account serves %s", capability)
		}
		if _, ok := openAISubscriptionImageTarget(acc, openAISubImageRow(), OpenAISubscriptionImageModel, APIFlavorOpenAIImages, capability); ok {
			t.Errorf("api-key OpenAI account built an image target for %s", capability)
		}
	}
}

func TestResolveImagesOnOpenAISubscription(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	store := NewMemoryStore()
	seedDecisionVendorAccount(t, store, now, "acc_sub", VendorOpenAI, VendorAuthSubscription, "")
	must(t, store.SetVendorAccountModels(ctx, "acc_sub", []VendorAccountModel{openAISubImageRow()}))
	resolver := vendorResolver(store, now, true, vendorRoutingModeVendorFirst)
	for _, capability := range []string{CapabilityImage, CapabilityImageEdit} {
		tg, err := resolver.Resolve(ctx, ownerToken(), imageRequest(OpenAISubscriptionImageModel, capability))
		if err != nil {
			t.Fatalf("Resolve(%s) = %v", capability, err)
		}
		if tg.VendorAccountID != "acc_sub" || tg.Provider != ProviderVendorOpenAISubscription || !slices.Equal(tg.APIFlavors, []string{APIFlavorOpenAIImages}) {
			t.Errorf("Resolve(%s) = %+v, want the subscription image target", capability, tg)
		}
	}
}

// TestOpenAISubscriptionImageRowIsNotChatRoutable: the image row is an images
// model only; a Responses or chat request naming it has no route, while the
// images flavor still routes.
func TestOpenAISubscriptionImageRowIsNotChatRoutable(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	store := NewMemoryStore()
	seedDecisionVendorAccount(t, store, now, "acc_sub", VendorOpenAI, VendorAuthSubscription, "")
	must(t, store.SetVendorAccountModels(ctx, "acc_sub", []VendorAccountModel{openAISubImageRow()}))
	resolver := vendorResolver(store, now, true, vendorRoutingModeVendorFirst)
	for _, flavor := range []string{inference.APIFlavorOpenAIResponses, APIFlavorOpenAI} {
		tg, err := resolver.Resolve(ctx, ownerToken(), inference.Request{Model: OpenAISubscriptionImageModel, APIFlavor: flavor})
		if !errors.Is(err, ErrNoModelRoute) {
			t.Errorf("Resolve(%s) = %+v, %v; want ErrNoModelRoute", flavor, tg, err)
		}
	}
	if _, err := resolver.Resolve(ctx, ownerToken(), imageRequest(OpenAISubscriptionImageModel, CapabilityImage)); err != nil {
		t.Errorf("images flavor Resolve = %v, want a route", err)
	}
}
