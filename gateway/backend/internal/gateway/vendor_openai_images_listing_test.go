// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"testing"
	"time"
)

// TestOpenAISubscriptionImageModelsListing: an OpenAI subscription account's
// gpt-image-2 row is flagged image and image_edit in /api/portal/models, and it
// is an openai_images-only row: neither the chat listing gateway-connect reads
// (/v1/models, /openai/v1/models) nor the widened ?flavors=all one (chat
// flavors only) carries it, and the account's chat row stays a plain chat row.
func TestOpenAISubscriptionImageModelsListing(t *testing.T) {
	srv, routes, _ := newVendorAccountSettingsTestServer(t, true)
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	ctx := context.Background()
	if err := routes.CreateVendorAccount(ctx, routing.VendorAccount{
		ID: "va_oai_sub", OwnerUserID: "usr_va_a", Vendor: routing.VendorOpenAI, AuthType: routing.VendorAuthSubscription,
		Name: "ChatGPT", Status: routing.VendorAccountStatusActive, OAuthTokens: "enc:oauth", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("CreateVendorAccount: %v", err)
	}
	if err := routes.SetVendorAccountModels(ctx, "va_oai_sub", []routing.VendorAccountModel{
		{AccountID: "va_oai_sub", GatewayModel: "gpt-5.5", UpstreamModel: "gpt-5.5", APIFlavor: routing.APIFlavorOpenAI},
		{
			AccountID: "va_oai_sub", GatewayModel: "gpt-image-2", UpstreamModel: "gpt-image-2", APIFlavor: routing.APIFlavorOpenAI,
			Endpoints: []string{routing.CopilotEndpointImagesGenerations, routing.CopilotEndpointImagesEdits},
		},
	}); err != nil {
		t.Fatalf("SetVendorAccountModels: %v", err)
	}
	enableVendorAccountsFlag(t, srv)

	rec := vaDo(t, srv, http.MethodGet, "/api/portal/models", vaOwnerSecret, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/portal/models status = %d body = %s", rec.Code, rec.Body.String())
	}
	var listing portal.ModelsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &listing); err != nil {
		t.Fatalf("decode: %v", err)
	}
	want := map[string]bool{"gpt-image-2": true, "gpt-5.5": false}
	for _, m := range listing.Data {
		image, ok := want[m.ID]
		if !ok {
			continue
		}
		delete(want, m.ID)
		if m.Image != image || m.ImageEdit != image {
			t.Errorf("%s image/image_edit = %v/%v, want %v/%v", m.ID, m.Image, m.ImageEdit, image, image)
		}
		if image && (len(m.Flavors) != 1 || m.Flavors[0] != routing.APIFlavorOpenAIImages) {
			t.Errorf("%s flavors = %v, want [openai_images]", m.ID, m.Flavors)
		}
	}
	if len(want) != 0 {
		t.Fatalf("/api/portal/models misses %v", want)
	}

	for _, path := range []string{"/v1/models", "/openai/v1/models", "/v1/models?flavors=all"} {
		byID := openAIModelEntryByID(t, openAIModelEntries(t, srv, vaOwnerSecret, path))
		if _, ok := byID["gpt-image-2"]; ok {
			t.Errorf("%s lists the image-only row", path)
		}
		if _, ok := byID["gpt-5.5"]; !ok {
			t.Errorf("%s lacks the chat row", path)
		}
	}
}
