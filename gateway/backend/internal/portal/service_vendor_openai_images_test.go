// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"op-ai-gateway/internal/routing"
	"reflect"
	"slices"
	"testing"
)

// TestOpenAISubscriptionRefreshAddsImageRow: the ChatGPT backend's model
// listing does not name gpt-image-2, so a refresh adds its image row back each
// time, under the account's prefix, beside whatever the vendor listed; it is
// not counted as discovered and survives a second refresh whose listing lacks
// it.
func TestOpenAISubscriptionRefreshAddsImageRow(t *testing.T) {
	svc, routeStore, fake := newDiscoveryTestService(t)
	fake.ok(kindOpenAISubscription, discovered("gpt-6.2-sol", "GPT-6.2 Sol"))
	acc := connectedSubscription(t, svc, routeStore, routing.VendorOpenAI, "oa/")

	_, res, err := svc.RefreshVendorAccountModels(context.Background(), ownerToken(), acc.ID)
	if err != nil || res.Status != VendorRefreshOK || res.Discovered != 1 {
		t.Fatalf("RefreshVendorAccountModels = %+v, %v; want ok with 1 discovered", res, err)
	}
	want := []routing.VendorAccountModel{
		modelRow(acc.ID, "oa/gpt-6.2-sol", "gpt-6.2-sol", routing.APIFlavorOpenAI, "GPT-6.2 Sol"),
		subscriptionImageRow(acc.ID, "oa/"),
	}
	if got := storedModels(t, routeStore, acc.ID); !reflect.DeepEqual(got, want) {
		t.Fatalf("stored rows = %+v, want %+v", got, want)
	}
	if got := storedModels(t, routeStore, acc.ID)[1].GatewayModel; got != "oa/gpt-image-2" {
		t.Fatalf("image row gateway model = %q, want oa/gpt-image-2", got)
	}

	// A later listing without it still ends with the image row.
	fake.ok(kindOpenAISubscription, discovered("gpt-5.5", "GPT-5.5"))
	if _, res, err := svc.RefreshVendorAccountModels(context.Background(), ownerToken(), acc.ID); err != nil || res.Status != VendorRefreshOK {
		t.Fatalf("second refresh = %+v, %v; want ok", res, err)
	}
	want = []routing.VendorAccountModel{
		modelRow(acc.ID, "oa/gpt-5.5", "gpt-5.5", routing.APIFlavorOpenAI, "GPT-5.5"),
		subscriptionImageRow(acc.ID, "oa/"),
	}
	if got := storedModels(t, routeStore, acc.ID); !reflect.DeepEqual(got, want) {
		t.Fatalf("stored rows after the second refresh = %+v, want %+v", got, want)
	}

	// A listing that already names it is not duplicated.
	fake.ok(kindOpenAISubscription, discovered("gpt-image-2", "Listed Image"), discovered("gpt-5.5", "GPT-5.5"))
	if _, _, err := svc.RefreshVendorAccountModels(context.Background(), ownerToken(), acc.ID); err != nil {
		t.Fatalf("third refresh: %v", err)
	}
	if got := gatewayModels(storedModels(t, routeStore, acc.ID)); !reflect.DeepEqual(got, []string{"oa/gpt-5.5", "oa/gpt-image-2"}) {
		t.Fatalf("gateway models = %v, want one gpt-image-2 row", got)
	}
}

// TestOpenAIAPIKeyRefreshAddsNoImageRow: only a subscription account is served
// gpt-image-2 by the ChatGPT backend; an api-key account's refresh adds none
// (its own listing decides), and neither does its seed.
func TestOpenAIAPIKeyRefreshAddsNoImageRow(t *testing.T) {
	svc, routeStore, fake := newDiscoveryTestService(t)
	fake.okSlugs(kindOpenAIAPIKey, "gpt-5", "o3")
	acc := apiKeyAccount(t, svc, routing.VendorOpenAI, "oa/")
	if slices.Contains(gatewayModels(storedModels(t, routeStore, acc.ID)), "oa/gpt-image-2") {
		t.Fatal("the api-key seed carries a gpt-image-2 row")
	}
	if _, res, err := svc.RefreshVendorAccountModels(context.Background(), ownerToken(), acc.ID); err != nil || res.Status != VendorRefreshOK {
		t.Fatalf("RefreshVendorAccountModels = %+v, %v; want ok", res, err)
	}
	if got := gatewayModels(storedModels(t, routeStore, acc.ID)); slices.Contains(got, "oa/gpt-image-2") {
		t.Fatalf("gateway models = %v, want no gpt-image-2 row", got)
	}
}

// TestOpenAISubscriptionImageListing: the subscription account's gpt-image-2
// row is listed under openai_images only, with image and image_edit set, and
// is a callable redirect candidate for an image generation and an edit; the
// account's chat row keeps the openai flavor and no image flag.
func TestOpenAISubscriptionImageListing(t *testing.T) {
	e := newVendorListingEnv(t)
	acc := routing.VendorAccount{
		ID: "acc_sub", OwnerUserID: grantOwner, Vendor: routing.VendorOpenAI, AuthType: routing.VendorAuthSubscription,
		Name: "sub", Status: routing.VendorAccountStatusActive, OAuthTokens: "enc:oauth-sub", CreatedAt: e.now, UpdatedAt: e.now,
	}
	if err := e.routes.CreateVendorAccount(e.ctx, acc); err != nil {
		t.Fatal(err)
	}
	rows := []routing.VendorAccountModel{
		subscriptionImageRow(acc.ID, ""),
		{AccountID: acc.ID, GatewayModel: "gpt-5.5", UpstreamModel: "gpt-5.5", APIFlavor: routing.APIFlavorOpenAI},
	}
	if err := e.routes.SetVendorAccountModels(e.ctx, acc.ID, rows); err != nil {
		t.Fatal(err)
	}
	principal := userPrincipal(grantOwner)
	if got := e.flavorsOf(principal, "gpt-image-2"); !slices.Equal(got, []string{routing.APIFlavorOpenAIImages}) {
		t.Errorf("gpt-image-2 flavors = %v, want [openai_images]", got)
	}
	if got := e.flavorsOf(principal, "gpt-5.5"); !slices.Equal(got, []string{routing.APIFlavorOpenAI}) {
		t.Errorf("gpt-5.5 flavors = %v, want [openai]", got)
	}
	if !slices.Contains(e.svc.ModelsForFlavor(e.ctx, principal, routing.APIFlavorOpenAIImages), "gpt-image-2") {
		t.Error("gpt-image-2 missing under openai_images")
	}
	if slices.Contains(e.svc.ModelsForFlavor(e.ctx, principal, routing.APIFlavorOpenAI), "gpt-image-2") {
		t.Error("gpt-image-2 listed under the openai chat flavor")
	}
	want := map[string][2]bool{"gpt-image-2": {true, true}, "gpt-5.5": {false, false}}
	for _, m := range e.svc.Models(e.ctx, principal).Data {
		flags, ok := want[m.ID]
		if !ok {
			continue
		}
		delete(want, m.ID)
		if m.Image != flags[0] || m.ImageEdit != flags[1] {
			t.Errorf("%s image/image_edit = %v/%v, want %v/%v", m.ID, m.Image, m.ImageEdit, flags[0], flags[1])
		}
	}
	if len(want) != 0 {
		t.Fatalf("Models() misses %v", want)
	}
	for _, capability := range []string{routing.CapabilityImage, routing.CapabilityImageEdit} {
		off := e.svc.ModelOfferingFor(e.ctx, principal, routing.APIFlavorOpenAIImages, []string{capability})
		if _, ok := off.Capable["gpt-image-2"]; !ok {
			t.Errorf("%s: gpt-image-2 not a redirect candidate", capability)
		}
		if _, ok := off.Callable["gpt-image-2"]; !ok {
			t.Errorf("%s: gpt-image-2 not callable", capability)
		}
		if _, ok := off.Capable["gpt-5.5"]; ok {
			t.Errorf("%s: the chat row is an image redirect candidate", capability)
		}
	}
}
