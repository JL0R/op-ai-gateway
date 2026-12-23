// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"sync/atomic"
	"testing"
)

// getCodexFeatures asks the endpoint as the e2e owner token and decodes the answer.
func getCodexFeatures(t *testing.T, e *copilotDispatchE2E) codexFeatures {
	t.Helper()
	rec := e.get(t, "/v1/codex/features")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %.300s, want 200", rec.Code, rec.Body.String())
	}
	var got codexFeatures
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("body not JSON: %v (%s)", err, rec.Body.String())
	}
	return got
}

func (e *copilotDispatchE2E) get(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+vaOwnerSecret)
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	return rec
}

func TestCodexFeaturesSubscriptionTokenGetsBoth(t *testing.T) {
	e := newOpenAISubscriptionImagesE2E(t)
	if got := getCodexFeatures(t, e); !got.ImageGeneration || !got.WebSearch {
		t.Fatalf("features = %+v, want both true", got)
	}
}

func TestCodexFeaturesNoImageRoute(t *testing.T) {
	e := newOpenAISubscriptionImagesE2E(t)
	if err := e.routes.SetVendorAccountModels(context.Background(), openAIImagesAccountID, nil); err != nil {
		t.Fatal(err)
	}
	if got := getCodexFeatures(t, e); got.ImageGeneration || !got.WebSearch {
		t.Fatalf("features = %+v, want image false, search true", got)
	}
}

func TestCodexFeaturesImageTargetOffIsFalse(t *testing.T) {
	e := newOpenAISubscriptionImagesE2E(t)
	setOwnerToken(t, e, func(tok *auth.Token) { tok.CodexImageTarget = "off" })
	if got := getCodexFeatures(t, e); got.ImageGeneration {
		t.Fatalf("features = %+v, want image false", got)
	}
}

func TestCodexFeaturesSearchOffIsFalse(t *testing.T) {
	e := newOpenAISubscriptionImagesE2E(t)
	setOwnerToken(t, e, func(tok *auth.Token) { tok.CodexSearchMode = "off" })
	if got := getCodexFeatures(t, e); got.WebSearch || !got.ImageGeneration {
		t.Fatalf("features = %+v, want search false, image true", got)
	}
}

func TestCodexFeaturesLocalMappingTargetIsTrue(t *testing.T) {
	e := newOpenAISubscriptionImagesE2E(t)
	// No subscription row: only the mapping can serve the image.
	if err := e.routes.SetVendorAccountModels(context.Background(), openAIImagesAccountID, nil); err != nil {
		t.Fatal(err)
	}
	codexImageLocalUpstream(t, e)
	setOwnerToken(t, e, func(tok *auth.Token) { tok.CodexImageTarget = "mapping:map_local_img" })
	if got := getCodexFeatures(t, e); !got.ImageGeneration {
		t.Fatalf("features = %+v, want image true", got)
	}
}

func TestCodexFeaturesLapsedMappingIsFalse(t *testing.T) {
	e := newOpenAISubscriptionImagesE2E(t)
	codexImageLocalUpstream(t, e)
	setOwnerToken(t, e, func(tok *auth.Token) { tok.CodexImageTarget = "mapping:map_local_img" })
	if err := e.routes.DeleteMapping(context.Background(), "map_local_img"); err != nil {
		t.Fatal(err)
	}
	if got := getCodexFeatures(t, e); got.ImageGeneration {
		t.Fatalf("features = %+v, want image false (a lapsed mapping never falls back)", got)
	}
}

// A service token's allowlist is judged against the mapping's name, as the
// images endpoint judges it.
func TestCodexFeaturesServiceAllowlistJudgesTheMappingName(t *testing.T) {
	for _, tc := range []struct {
		name    string
		allowed []string
		want    bool
	}{
		{"lacks the mapping name", []string{"gpt-image-2"}, false},
		{"has the mapping name", []string{"local-image"}, true},
		{"empty allowlist", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newOpenAISubscriptionImagesE2E(t)
			codexImageLocalUpstream(t, e)
			setOwnerToken(t, e, func(tok *auth.Token) {
				tok.Kind = "service"
				tok.ServiceID = "svc_img"
				tok.AllowedModels = tc.allowed
				tok.CodexImageTarget = "mapping:map_local_img"
			})
			if got := getCodexFeatures(t, e); got.ImageGeneration != tc.want {
				t.Fatalf("image_generation = %v, want %v", got.ImageGeneration, tc.want)
			}
		})
	}
}

func TestCodexFeaturesLockedMappingTargetIsFalse(t *testing.T) {
	e := newOpenAISubscriptionImagesE2E(t)
	codexImageLocalUpstream(t, e)
	setOwnerToken(t, e, func(tok *auth.Token) { tok.CodexImageTarget = "mapping:map_local_img" })
	if got := getCodexFeatures(t, e); !got.ImageGeneration {
		t.Fatalf("before locking: features = %+v, want image true", got)
	}
	now := e.srv.Limiter.now()
	if err := e.routes.UpsertModelSetting(context.Background(), routing.ModelSetting{GatewayModelName: "local-image", Visibility: "locked", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.Groups.RefreshGroups(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := getCodexFeatures(t, e); got.ImageGeneration {
		t.Fatalf("features = %+v, want image false for a locked target", got)
	}
}

// The question is a decision only: no last-used-model write, and no admission or
// rate slot is spent (a one-request rate limit still admits the real request).
func TestCodexFeaturesSpendNothing(t *testing.T) {
	e := newOpenAISubscriptionImagesE2E(t)
	e.up.setReply(openAIImagesReply)
	var writes atomic.Int32
	e.srv.LastUsedModelWriter = func(context.Context, string, string) error {
		writes.Add(1)
		return nil
	}
	if err := e.routes.SetPrincipalLimits(context.Background(), routing.PrincipalTypeUser, "usr_va_a", routing.LimitConfig{RateRequests: 1, RateWindowSeconds: 3600}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if got := getCodexFeatures(t, e); !got.ImageGeneration {
			t.Fatalf("features = %+v, want image true", got)
		}
	}
	if n := writes.Load(); n != 0 {
		t.Fatalf("LastUsedModel writes = %d, want 0", n)
	}
	if rec := e.post(t, "/v1/images/generations", codexImageBody, nil); rec.Code != http.StatusOK {
		t.Fatalf("real image request status = %d body = %.200s: the features calls spent the rate slot", rec.Code, rec.Body.String())
	}
	if got := len(e.up.requests()); got != 1 {
		t.Fatalf("upstream calls = %d, want only the real request's 1 (the features calls reach no upstream)", got)
	}
}

func TestCodexFeaturesAuthMethodAndScope(t *testing.T) {
	e := newOpenAISubscriptionImagesE2E(t)
	req := httptest.NewRequest(http.MethodGet, "/v1/codex/features", nil)
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no token: status = %d, want 401", rec.Code)
	}
	post := e.post(t, "/v1/codex/features", `{}`, nil)
	if post.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: status = %d, want 405", post.Code)
	}
	setOwnerToken(t, e, func(tok *auth.Token) { tok.Scopes = []string{"admin"} })
	if rec := e.get(t, "/v1/codex/features"); rec.Code != http.StatusForbidden {
		t.Fatalf("wrong scope: status = %d, want 403", rec.Code)
	}
}
