// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/inference"
	"testing"
	"time"
)

// mappingOverrideStore seeds two image servers, each with an active mapping of
// the model "local-image" (capability image: yes) plus a plain text mapping,
// and returns the store.
func mappingOverrideStore(t *testing.T, now time.Time) *MemoryStore {
	t.Helper()
	ctx := context.Background()
	store := seededResolverStore(t, now)
	for _, s := range []struct{ server, app, mapping string }{
		{"srv_img", "app_img", "map_img"},
		{"srv_img2", "app_img2", "map_img2"},
	} {
		must(t, store.CreateAIServer(ctx, AIServer{ID: s.server, Name: s.server, Domain: s.server + ".test", Status: ServerStatusActive, HealthStatus: HealthHealthy, CreatedAt: now, UpdatedAt: now}))
		must(t, store.CreateApplication(ctx, Application{ID: s.app, ServerID: s.server, Type: ProviderMock, Port: 8000, Scheme: "http", APIFlavors: []string{APIFlavorOpenAI, APIFlavorOpenAIImages}, Priority: 10, Weight: 50, TimeoutMS: 30000, Status: ServerStatusActive, CreatedAt: now, UpdatedAt: now}))
		must(t, store.CreateMapping(ctx, ModelMapping{ID: s.mapping, ApplicationID: s.app, GatewayModelName: "local-image", AppModelName: "sd-local", Status: ServerStatusActive, CreatedAt: now, UpdatedAt: now}))
		must(t, store.UpsertMappingCapabilities(ctx, s.mapping, []CapabilityRow{{Capability: CapabilityImage, Verdict: CapabilityYes, Source: "manual", CheckedAt: now}}))
		must(t, store.UpsertTelemetry(ctx, ServerTelemetry{ServerID: s.server, ReportedAt: now, LatencyMS: 100, ProviderHealth: "{}", Capabilities: "{}", RawSummary: "{}", UpdatedAt: now}))
	}
	return store
}

func mappingOverrideRequest(mappingID string) inference.Request {
	return inference.Request{
		Model:                OpenAISubscriptionImageModel,
		RequestedModel:       OpenAISubscriptionImageModel,
		APIFlavor:            APIFlavorOpenAIImages,
		RequiredCapabilities: []string{CapabilityImage},
		MappingOverrideID:    mappingID,
	}
}

func TestMappingOverrideResolvesTheNamedMapping(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	store := mappingOverrideStore(t, now)
	resolver := NewResolver(store, func() time.Time { return now }, nil)
	token := auth.Token{ID: "tok", UserID: "usr_dev", Active: true}

	// Both servers serve local-image; the override must pick the NAMED mapping,
	// whichever the normal scorer would prefer.
	for _, id := range []string{"map_img", "map_img2"} {
		target, err := resolver.Resolve(context.Background(), token, mappingOverrideRequest(id))
		if err != nil {
			t.Fatalf("Resolve(%s) = %v", id, err)
		}
		if target.RouteID != id || target.ProviderModel != "sd-local" {
			t.Fatalf("Resolve(%s) = route %q model %q, want the named mapping", id, target.RouteID, target.ProviderModel)
		}
		if !target.ViaCodexImageTarget {
			t.Fatalf("Resolve(%s): ViaCodexImageTarget = false, want true", id)
		}
	}
}

func TestMappingOverrideOnlyMappingTargetsCarryTheMark(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	store := mappingOverrideStore(t, now)
	resolver := NewResolver(store, func() time.Time { return now }, nil)
	target, err := resolver.Resolve(context.Background(), auth.Token{ID: "tok", UserID: "usr_dev", Active: true}, inference.Request{Model: "local-image", APIFlavor: APIFlavorOpenAIImages, RequiredCapabilities: []string{CapabilityImage}})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if target.ViaCodexImageTarget {
		t.Fatal("an ordinary resolve must not carry ViaCodexImageTarget")
	}
}

// Review Focus 4: a mapping that lapsed gives the normal no-route error, never a
// different model.
func TestMappingOverrideRefusesALapsedMapping(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	token := auth.Token{ID: "tok", UserID: "usr_dev", Active: true}
	cases := []struct {
		name  string
		setup func(t *testing.T, store *MemoryStore, resolver *Resolver)
		id    string
	}{
		{"deleted", func(t *testing.T, store *MemoryStore, _ *Resolver) {
			must(t, store.DeleteMapping(context.Background(), "map_img"))
		}, "map_img"},
		{"unknown id", func(*testing.T, *MemoryStore, *Resolver) {}, "map_nope"},
		{"inactive mapping", func(t *testing.T, store *MemoryStore, _ *Resolver) {
			m, err := store.MappingByID(context.Background(), "map_img")
			must(t, err)
			m.Status = ServerStatusDisabled
			must(t, store.UpdateMapping(context.Background(), m))
		}, "map_img"},
		{"image capability withdrawn", func(t *testing.T, store *MemoryStore, _ *Resolver) {
			must(t, store.UpsertMappingCapabilities(context.Background(), "map_img", []CapabilityRow{{Capability: CapabilityImage, Verdict: CapabilityNo, Source: "manual", CheckedAt: now}}))
		}, "map_img"},
		{"principal lost access to the server", func(_ *testing.T, _ *MemoryStore, resolver *Resolver) {
			resolver.SetProvisioningGate(fakeGate{allow: map[string]bool{"srv_img2": true}})
		}, "map_img"},
		{"locked model name", func(_ *testing.T, _ *MemoryStore, resolver *Resolver) {
			resolver.SetGroupResolver(&fakeGroups{locked: map[string]bool{"local-image": true}})
		}, "map_img"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := mappingOverrideStore(t, now)
			resolver := NewResolver(store, func() time.Time { return now }, nil)
			tc.setup(t, store, resolver)
			target, err := resolver.Resolve(context.Background(), token, mappingOverrideRequest(tc.id))
			if !errors.Is(err, ErrNoModelRoute) {
				t.Fatalf("Resolve = %+v, %v; want ErrNoModelRoute", target, err)
			}
		})
	}
}

// The mapping is the token's explicit choice: it wins over a server override.
func TestMappingOverrideWinsOverServerOverride(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	store := mappingOverrideStore(t, now)
	resolver := NewResolver(store, func() time.Time { return now }, nil)
	req := mappingOverrideRequest("map_img2")
	req.ServerOverrideID = "srv_img"
	target, err := resolver.Resolve(context.Background(), auth.Token{ID: "tok", UserID: "usr_dev", Active: true}, req)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if target.RouteID != "map_img2" {
		t.Fatalf("RouteID = %q, want map_img2 (mapping beats server override)", target.RouteID)
	}
}

// A service token's allowlist is judged against the name the mapping serves
// (the model actually served), never against gpt-image-2.
func TestMappingOverrideChecksTheServiceAllowlistAgainstTheMappingName(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	store := mappingOverrideStore(t, now)
	resolver := NewResolver(store, func() time.Time { return now }, nil)
	service := func(allowed ...string) auth.Token {
		return auth.Token{ID: "tok_svc", Kind: "service", ServiceID: "svc", Active: true, AllowedModels: allowed}
	}
	if _, err := resolver.Resolve(context.Background(), service("gpt-image-2"), mappingOverrideRequest("map_img")); !errors.Is(err, ErrNoModelRoute) {
		t.Fatalf("allowlist without the mapping's name: err = %v, want ErrNoModelRoute", err)
	}
	if _, err := resolver.Resolve(context.Background(), service("local-image"), mappingOverrideRequest("map_img")); err != nil {
		t.Fatalf("allowlist with the mapping's name (but not gpt-image-2): err = %v, want a target", err)
	}
	if _, err := resolver.Resolve(context.Background(), service(), mappingOverrideRequest("map_img")); err != nil {
		t.Fatalf("empty allowlist: err = %v, want a target", err)
	}
}
