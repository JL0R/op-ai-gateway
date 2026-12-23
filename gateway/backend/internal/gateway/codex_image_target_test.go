// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestApplyCodexImageTarget(t *testing.T) {
	req := func(model string) inference.Request {
		return inference.Request{Model: model, RequestedModel: model, APIFlavor: apiFlavorImages}
	}
	t.Run("auto and unset leave the request alone", func(t *testing.T) {
		for _, target := range []string{"", "auto"} {
			got, err := applyCodexImageTarget(auth.Token{CodexImageTarget: target}, req("gpt-image-2"))
			if err != nil || !reflect.DeepEqual(got, req("gpt-image-2")) {
				t.Fatalf("target %q: got %+v, %v; want the request unchanged", target, got, err)
			}
		}
	})
	t.Run("off refuses the bare name as no-route", func(t *testing.T) {
		_, err := applyCodexImageTarget(auth.Token{CodexImageTarget: "off"}, req("gpt-image-2"))
		if !errors.Is(err, routing.ErrNoModelRoute) {
			t.Fatalf("err = %v, want ErrNoModelRoute", err)
		}
	})
	t.Run("mapping sets the override id", func(t *testing.T) {
		got, err := applyCodexImageTarget(auth.Token{CodexImageTarget: "mapping:map_1"}, req("gpt-image-2"))
		if err != nil || got.MappingOverrideID != "map_1" || got.RequestedModel != "gpt-image-2" {
			t.Fatalf("got %+v, %v; want MappingOverrideID map_1", got, err)
		}
	})
	t.Run("other names are never affected", func(t *testing.T) {
		for _, model := range []string{"oa/gpt-image-2", "gpt-image-1", "sd-turbo", "GPT-IMAGE-2", ""} {
			for _, target := range []string{"off", "mapping:map_1"} {
				got, err := applyCodexImageTarget(auth.Token{CodexImageTarget: target}, req(model))
				if err != nil || !reflect.DeepEqual(got, req(model)) {
					t.Fatalf("model %q target %q: got %+v, %v; want unchanged", model, target, got, err)
				}
			}
		}
	})
}

// codexImageLocalUpstream starts a stub image server, adds an image-capable
// mapping "local-image" (id map_local_img) on it to the e2e's routes, wires a
// vLLM provider to reach it next to the subscription clients, and returns the
// number of requests it has answered.
func codexImageLocalUpstream(t *testing.T, e *copilotDispatchE2E) *atomic.Int32 {
	t.Helper()
	var hits atomic.Int32
	seedCodexImageLocalUpstream(t, e, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"created":1,"output_format":"png","data":[{"b64_json":"AA=="}]}`))
	}))
	return &hits
}

// seedCodexImageLocalUpstream is codexImageLocalUpstream with the stub's handler
// supplied by the caller, for tests that look at what the stub was sent.
func seedCodexImageLocalUpstream(t *testing.T, e *copilotDispatchE2E, handler http.Handler) {
	t.Helper()
	routes := e.routes
	up := httptest.NewServer(handler)
	t.Cleanup(up.Close)
	u, err := url.Parse(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	stubURL, err := url.Parse(e.up.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	stubClient := &http.Client{Transport: dialRecordingTransport{stub: stubURL}}
	e.srv.Provider = provider.NewMultiplexer(map[string]provider.Client{
		routing.ProviderVendorOpenAISubscription: provider.NewOpenAIResponsesClient(stubClient),
		routing.ProviderVendorOpenAI:             provider.NewOpenAICompatibleClient(stubClient),
		routing.ProviderVLLM:                     provider.NewOpenAICompatibleClient(http.DefaultClient),
	}, provider.NewMock())
	ctx := context.Background()
	now := time.Now().UTC()
	for _, err := range []error{
		routes.CreateAIServer(ctx, routing.AIServer{ID: "srv_local_img", Name: "Local Img", Domain: u.Hostname(), Provider: routing.ProviderVLLM, Endpoint: up.URL, Status: routing.ServerStatusActive, HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now}),
		routes.CreateApplication(ctx, routing.Application{ID: "app_local_img", ServerID: "srv_local_img", Type: routing.ProviderVLLM, Port: port, Scheme: u.Scheme, APIFlavors: []string{routing.APIFlavorOpenAI, routing.APIFlavorOpenAIImages}, Priority: 10, Weight: 50, TimeoutMS: 30000, Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}),
		routes.CreateMapping(ctx, routing.ModelMapping{ID: "map_local_img", ApplicationID: "app_local_img", GatewayModelName: "local-image", AppModelName: "local-image", Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}),
		routes.UpsertMappingCapabilities(ctx, "map_local_img", []routing.CapabilityRow{{Capability: routing.CapabilityImage, Verdict: routing.CapabilityYes, Source: "manual", CheckedAt: now}}),
		routes.UpsertTelemetry(ctx, routing.ServerTelemetry{ServerID: "srv_local_img", ReportedAt: now, LatencyMS: 100, ProviderHealth: `{}`, Capabilities: `{}`, RawSummary: `{}`, UpdatedAt: now}),
	} {
		if err != nil {
			t.Fatalf("seed local image mapping: %v", err)
		}
	}
}

// setOwnerToken rewrites the e2e owner token through edit.
func setOwnerToken(t *testing.T, e *copilotDispatchE2E, edit func(*auth.Token)) {
	t.Helper()
	store := e.srv.Tokens.(*auth.TokenStore)
	tok, ok := store.LookupBearer("Bearer " + vaOwnerSecret)
	if !ok {
		t.Fatal("owner token not found")
	}
	edit(&tok)
	store.UpdateToken(tok)
}

const codexImageBody = `{"model":"gpt-image-2","prompt":"a cat","n":1}`

func TestCodexImageTargetAutoKeepsTheSubscriptionRow(t *testing.T) {
	e := newOpenAISubscriptionImagesE2E(t)
	e.up.setReply(openAIImagesReply)
	local := codexImageLocalUpstream(t, e)
	setOwnerToken(t, e, func(tok *auth.Token) { tok.CodexImageTarget = "auto" })
	if rec := e.post(t, "/v1/images/generations", codexImageBody, nil); rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %.200s", rec.Code, rec.Body.String())
	}
	if got := len(e.up.requests()); got != 1 || local.Load() != 0 {
		t.Fatalf("subscription calls = %d, local calls = %d; want 1 and 0", got, local.Load())
	}
}

func TestCodexImageTargetOffRefusesEvenWithASubscriptionRow(t *testing.T) {
	e := newOpenAISubscriptionImagesE2E(t)
	e.up.setReply(openAIImagesReply)
	setOwnerToken(t, e, func(tok *auth.Token) { tok.CodexImageTarget = "off" })
	rec := e.post(t, "/v1/images/generations", codexImageBody, nil)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "routing.no_model_route") {
		t.Fatalf("status = %d body = %.200s, want 404 routing.no_model_route", rec.Code, rec.Body.String())
	}
	if got := len(e.up.requests()); got != 0 {
		t.Fatalf("upstream calls = %d, want 0", got)
	}
}

func TestCodexImageTargetMappingReachesTheLocalModel(t *testing.T) {
	e := newOpenAISubscriptionImagesE2E(t)
	e.up.setReply(openAIImagesReply)
	local := codexImageLocalUpstream(t, e)
	// A catch-all ModelOverride must not divert the explicit mapping choice.
	setOwnerToken(t, e, func(tok *auth.Token) {
		tok.CodexImageTarget = "mapping:map_local_img"
		tok.ModelOverride = "some-other-model"
	})
	rec := e.post(t, "/v1/images/generations", codexImageBody, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %.200s, want 200", rec.Code, rec.Body.String())
	}
	if local.Load() != 1 || len(e.up.requests()) != 0 {
		t.Fatalf("local calls = %d, subscription calls = %d; want 1 and 0", local.Load(), len(e.up.requests()))
	}
}

func TestCodexImageTargetLapsedMappingIsNoRoute(t *testing.T) {
	e := newOpenAISubscriptionImagesE2E(t)
	e.up.setReply(openAIImagesReply)
	local := codexImageLocalUpstream(t, e)
	setOwnerToken(t, e, func(tok *auth.Token) { tok.CodexImageTarget = "mapping:map_local_img" })
	if err := e.routes.DeleteMapping(context.Background(), "map_local_img"); err != nil {
		t.Fatal(err)
	}
	rec := e.post(t, "/v1/images/generations", codexImageBody, nil)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "routing.no_model_route") {
		t.Fatalf("status = %d body = %.200s, want 404 routing.no_model_route", rec.Code, rec.Body.String())
	}
	if local.Load() != 0 || len(e.up.requests()) != 0 {
		t.Fatalf("a lapsed mapping reached an upstream (local %d, subscription %d); it must never fall back to another model", local.Load(), len(e.up.requests()))
	}
}

// A service token's allowlist is judged against the mapping's name (the model
// actually served), not against gpt-image-2.
func TestCodexImageTargetServiceAllowlistJudgesTheMappingName(t *testing.T) {
	cases := []struct {
		name    string
		allowed []string
		want    int
	}{
		{"lacks the mapping name", []string{"gpt-image-2"}, http.StatusForbidden},
		{"has the mapping name only", []string{"local-image"}, http.StatusOK},
		{"empty allowlist", nil, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newOpenAISubscriptionImagesE2E(t)
			local := codexImageLocalUpstream(t, e)
			setOwnerToken(t, e, func(tok *auth.Token) {
				tok.Kind = "service"
				tok.ServiceID = "svc_img"
				tok.AllowedModels = tc.allowed
				tok.CodexImageTarget = "mapping:map_local_img"
			})
			rec := e.post(t, "/v1/images/generations", codexImageBody, nil)
			if rec.Code != tc.want {
				t.Fatalf("status = %d body = %.200s, want %d", rec.Code, rec.Body.String(), tc.want)
			}
			if wantHits := int32(0); tc.want == http.StatusOK {
				wantHits = 1
				if local.Load() != wantHits {
					t.Fatalf("local calls = %d, want 1", local.Load())
				}
			} else if local.Load() != 0 {
				t.Fatalf("a refused request reached the local upstream")
			}
		})
	}
}
