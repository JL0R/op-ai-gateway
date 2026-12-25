// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package codex

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway-connect/internal/gatewayapi"
	"op-ai-gateway-connect/internal/jsonobj"
	"reflect"
	"strings"
	"testing"
	"time"
)

func featuresProvider(base string) map[string]any {
	return map[string]any{"base_url": base, "experimental_bearer_token": testToken}
}

func TestFetchFeaturesReadsTheTokensFeatures(t *testing.T) {
	for _, tc := range []struct {
		image, search bool
	}{{true, true}, {true, false}, {false, true}, {false, false}} {
		g := newTestGateway(t)
		g.setFeatures(tc.image, tc.search)
		got, err := FetchFeatures(t.Context(), featuresProvider(g.url()), 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if want := (Features{ImageGeneration: tc.image, WebSearch: tc.search, Answered: true}); got != want {
			t.Errorf("got %+v, want %+v", got, want)
		}
		if want := [][2]string{{"/v1/codex/features", "Bearer " + testToken}}; !reflect.DeepEqual(g.featureRequests(), want) {
			t.Errorf("requests %v", g.featureRequests())
		}
	}
}

func TestFetchFeaturesSendsTheProvidersHeaders(t *testing.T) {
	g := newTestGateway(t)
	g.setFeatures(true, false)
	provider := featuresProvider(g.url())
	provider["http_headers"] = map[string]any{"X-Trace": "yes"}
	if _, err := FetchFeatures(t.Context(), provider, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if len(g.featHeaders) != 1 || g.featHeaders[0].Get("X-Trace") != "yes" {
		t.Errorf("headers %v", g.featHeaders)
	}
}

func TestFetchFeaturesOlderGatewayIsNotAnError(t *testing.T) {
	g := newTestGateway(t) // features unset: 404
	got, err := FetchFeatures(t.Context(), featuresProvider(g.url()), 5*time.Second)
	if err != nil || got != (Features{}) {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestFetchFeaturesFailures(t *testing.T) {
	g := newTestGateway(t)
	g.setFeaturesStatus(http.StatusInternalServerError)
	if _, err := FetchFeatures(t.Context(), featuresProvider(g.url()), 5*time.Second); err == nil ||
		!strings.Contains(err.Error(), "500") {
		t.Errorf("500: %v", err)
	}
	g.setFeaturesStatus(http.StatusUnauthorized)
	if _, err := FetchFeatures(t.Context(), featuresProvider(g.url()), 5*time.Second); !errors.Is(err, gatewayapi.ErrUnauthorized) {
		t.Errorf("401: %v", err)
	}
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("not json")) }))
	t.Cleanup(bad.Close)
	if _, err := FetchFeatures(t.Context(), featuresProvider(bad.URL+"/v1"), 5*time.Second); err == nil {
		t.Error("invalid JSON accepted")
	}
	if _, err := FetchFeatures(t.Context(), map[string]any{}, time.Second); err == nil {
		t.Error("missing base_url accepted")
	}
}

func TestActorHeaderOnlyWithImageGeneration(t *testing.T) {
	const existing = `{"base_url": "https://gateway.example/v1",
		"http_headers": {"X-Trace": "yes", "X-OpenAI-Actor-Authorization": "stale"}, "request_max_retries": 3}`
	on := gatewayProvider(mustObj(t, existing), "https://gateway.example/v1", "tok", true)
	want := mustObj(t, `{"X-Trace": "yes", "x-openai-actor-authorization": "op-ai-gateway"}`)
	if got := object(field(on, "http_headers")); !jsonobj.Equal(got, want) {
		t.Errorf("on: %s", encodeForTest(t, got))
	}
	if strings.Contains(encodeForTest(t, on), "stale") {
		t.Error("stale actor header value kept")
	}
	off := gatewayProvider(mustObj(t, existing), "https://gateway.example/v1", "tok", false)
	if got := object(field(off, "http_headers")); !jsonobj.Equal(got, mustObj(t, `{"X-Trace": "yes"}`)) {
		t.Errorf("off: %s", encodeForTest(t, got))
	}
	// Only the actor header: the empty http_headers goes too.
	only := gatewayProvider(mustObj(t, `{"http_headers": {"x-openai-actor-authorization": "op-ai-gateway"}}`),
		"https://gateway.example/v1", "tok", false)
	if _, present := only.Get("http_headers"); present {
		t.Errorf("empty http_headers kept: %s", encodeForTest(t, only))
	}
	// Not asked, nothing existing: no http_headers at all; asked: just the marker.
	bare := gatewayProvider(nil, "https://gateway.example/v1", "tok", false)
	if _, present := bare.Get("http_headers"); present {
		t.Error("http_headers created without image generation")
	}
	marker := gatewayProvider(nil, "https://gateway.example/v1", "tok", true)
	if got := object(field(marker, "http_headers")); !jsonobj.Equal(got, mustObj(t, `{"x-openai-actor-authorization": "op-ai-gateway"}`)) {
		t.Errorf("marker: %s", encodeForTest(t, got))
	}
	if strings.Contains(encodeForTest(t, field(marker, "http_headers")), "tok") {
		t.Error("token in the header")
	}
}

func TestActorHeaderIsReAddedAfterAnOriginChange(t *testing.T) {
	old := `{"base_url": "https://old.example/v1", "http_headers": {"X-Gateway-Token": "old-secret"}}`
	got := gatewayProvider(mustObj(t, old), "https://new.example/v1", "tok", true)
	want := mustObj(t, `{"x-openai-actor-authorization": "op-ai-gateway"}`)
	if h := object(field(got, "http_headers")); !jsonobj.Equal(h, want) {
		t.Errorf("origin change: %s", encodeForTest(t, h))
	}
	got = gatewayProvider(mustObj(t, old), "https://new.example/v1", "tok", false)
	if _, present := got.Get("http_headers"); present {
		t.Error("headers kept after origin change without image generation")
	}
}

// Codex's config/read reports an unset http_headers as null; that is no
// value of the user's, so the marker goes in (and nothing is left behind
// when image generation is off).
func TestWithActorHeaderTreatsANullTableAsAbsent(t *testing.T) {
	on := &jsonobj.Object{}
	on.Set("base_url", "https://gw.example/v1")
	on.Set("http_headers", nil)
	withActorHeader(on, true)
	headers := object(field(on, "http_headers"))
	if headers == nil || field(headers, actorHeader) != actorMarker || len(headers.Keys()) != 1 {
		t.Fatalf("http_headers = %v", field(on, "http_headers"))
	}

	off := &jsonobj.Object{}
	off.Set("http_headers", nil)
	withActorHeader(off, false)
	if v, present := off.Get("http_headers"); present && v != nil {
		t.Fatalf("image off wrote http_headers = %v", v)
	}
}

func TestWithStandaloneSearchSetsAndDeletes(t *testing.T) {
	p := mustObj(t, `{"base_url": "https://gw.example/v1"}`)
	withStandaloneSearch(p, true)
	if field(p, standaloneSearchKey) != true {
		t.Fatalf("flag not set: %s", encodeForTest(t, p))
	}
	withStandaloneSearch(p, false)
	if _, present := p.Get(standaloneSearchKey); present {
		t.Fatalf("flag kept: %s", encodeForTest(t, p))
	}
	withStandaloneSearch(p, false) // deleting an absent key is a no-op
	if len(p.Keys()) != 1 {
		t.Fatalf("keys %v", p.Keys())
	}
	stale := mustObj(t, `{"supports_standalone_web_search": false}`)
	withStandaloneSearch(stale, false)
	if len(stale.Keys()) != 0 {
		t.Fatalf("stale false kept: %s", encodeForTest(t, stale))
	}
}

func TestFeatureLinesReportRemovalOfAStaleFalseFlag(t *testing.T) {
	current := mustObj(t, `{"supports_standalone_web_search": false}`)
	desired := mustObj(t, `{}`)
	lines := featureLines(Features{Answered: true}, desired, current)
	want := []string{
		"Bildgenerierung in Codex: ausgeschaltet (unverändert).",
		"Websuche in Codex: ausgeschaltet (supports_standalone_web_search entfernt).",
	}
	if !reflect.DeepEqual(lines, want) {
		t.Fatalf("lines %q", lines)
	}
}
