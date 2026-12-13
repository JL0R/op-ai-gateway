// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package provider

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/routing"
	"sync"
	"testing"

	"github.com/coder/websocket"
)

func TestMultiplexerDispatchesByTargetProvider(t *testing.T) {
	vllm := &recordingClient{response: Response{Text: "vllm response"}}
	ollama := &recordingClient{response: Response{Text: "ollama response"}}
	mux := NewMultiplexer(map[string]Client{
		routing.ProviderVLLM:   vllm,
		routing.ProviderOllama: ollama,
	}, nil)

	resp, err := mux.Complete(context.Background(), routing.Target{Provider: routing.ProviderVLLM, ProviderModel: "qwen-vllm"}, inference.Request{Model: "qwen-coder"})
	if err != nil {
		t.Fatalf("Complete returned %v", err)
	}
	if resp.Text != "vllm response" {
		t.Fatalf("Text = %q", resp.Text)
	}
	if vllm.calls != 1 {
		t.Fatalf("vllm calls = %d, want 1", vllm.calls)
	}
	if ollama.calls != 0 {
		t.Fatalf("ollama calls = %d, want 0", ollama.calls)
	}
	if vllm.target.ProviderModel != "qwen-vllm" {
		t.Fatalf("target = %#v", vllm.target)
	}
}

// TestMultiplexerRoutesLiteLLMToSharedOpenAIClient mirrors how providerClients
// registers ONE shared OpenAI-compatible client instance under both vllm and
// litellm: a litellm-provider request must reach that same shared instance.
func TestMultiplexerRoutesLiteLLMToSharedOpenAIClient(t *testing.T) {
	shared := &recordingClient{response: Response{Text: "shared response"}}
	ollama := &recordingClient{response: Response{Text: "ollama response"}}
	mux := NewMultiplexer(map[string]Client{
		routing.ProviderVLLM:    shared,
		routing.ProviderLiteLLM: shared, // same instance, exactly as providerClients wires it
		routing.ProviderOllama:  ollama,
	}, nil)

	resp, err := mux.Complete(context.Background(), routing.Target{Provider: routing.ProviderLiteLLM, ProviderModel: "gpt-4o"}, inference.Request{Model: "gpt-4o"})
	if err != nil {
		t.Fatalf("Complete(litellm) returned %v", err)
	}
	if resp.Text != "shared response" {
		t.Fatalf("Text = %q, want shared response", resp.Text)
	}
	if shared.calls != 1 {
		t.Fatalf("shared client calls = %d, want 1", shared.calls)
	}
	if ollama.calls != 0 {
		t.Fatalf("ollama calls = %d, want 0", ollama.calls)
	}
}

func TestMultiplexerReturnsUnavailableForUnknownProvider(t *testing.T) {
	mux := NewMultiplexer(map[string]Client{
		routing.ProviderMock: NewMock(),
	}, nil)

	_, err := mux.Complete(context.Background(), routing.Target{Provider: routing.ProviderLlamaCPP}, inference.Request{Model: "qwen-coder"})

	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Complete error = %v, want ErrUnavailable", err)
	}
}

func TestMultiplexerDispatchesListModelsByTargetProvider(t *testing.T) {
	vllm := &recordingListerClient{models: []string{"vllm-model"}}
	ollama := &recordingListerClient{models: []string{"ollama-model"}}
	mux := NewMultiplexer(map[string]Client{
		routing.ProviderVLLM:   vllm,
		routing.ProviderOllama: ollama,
	}, nil)

	models, err := mux.ListModels(context.Background(), routing.Target{Provider: routing.ProviderVLLM})
	if err != nil {
		t.Fatalf("ListModels returned %v", err)
	}
	if len(models) != 1 || models[0] != "vllm-model" {
		t.Fatalf("models = %#v, want [vllm-model]", models)
	}
	if vllm.calls != 1 {
		t.Fatalf("vllm calls = %d, want 1", vllm.calls)
	}
	if ollama.calls != 0 {
		t.Fatalf("ollama calls = %d, want 0", ollama.calls)
	}
}

func TestMultiplexerListModelsReturnsUnavailableForUnknownProvider(t *testing.T) {
	mux := NewMultiplexer(map[string]Client{
		routing.ProviderMock: NewMock(),
	}, nil)

	_, err := mux.ListModels(context.Background(), routing.Target{Provider: routing.ProviderLlamaCPP})

	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("ListModels error = %v, want ErrUnavailable", err)
	}
}

func TestMultiplexerDispatchesProbeByTargetProvider(t *testing.T) {
	vllm := &recordingProberClient{}
	ollama := &recordingProberClient{}
	mux := NewMultiplexer(map[string]Client{
		routing.ProviderVLLM:   vllm,
		routing.ProviderOllama: ollama,
	}, nil)

	if err := mux.Probe(context.Background(), routing.Target{Provider: routing.ProviderVLLM, Endpoint: "http://vllm:8000"}, "/v1/health"); err != nil {
		t.Fatalf("Probe returned %v", err)
	}
	if vllm.calls != 1 {
		t.Fatalf("vllm calls = %d, want 1", vllm.calls)
	}
	if ollama.calls != 0 {
		t.Fatalf("ollama calls = %d, want 0", ollama.calls)
	}
	if vllm.path != "/v1/health" {
		t.Fatalf("vllm path = %q, want /v1/health", vllm.path)
	}
}

func TestMultiplexerProbeFallsBackToFallbackProber(t *testing.T) {
	fallback := &recordingProberClient{}
	mux := NewMultiplexer(map[string]Client{routing.ProviderMock: NewMock()}, fallback)

	if err := mux.Probe(context.Background(), routing.Target{Provider: routing.ProviderLlamaCPP, Endpoint: "http://x:8000"}, "/v1/health"); err != nil {
		t.Fatalf("Probe returned %v", err)
	}
	if fallback.calls != 1 {
		t.Fatalf("fallback calls = %d, want 1", fallback.calls)
	}
}

func TestMultiplexerProbeReturnsUnavailableWithoutProber(t *testing.T) {
	mux := NewMultiplexer(map[string]Client{routing.ProviderMock: NewMock()}, nil)

	err := mux.Probe(context.Background(), routing.Target{Provider: routing.ProviderLlamaCPP}, "/v1/health")
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Probe error = %v, want ErrUnavailable", err)
	}
}

// TestMultiplexerDispatchesSdcppCapabilitiesToOpenAICompatibleClient mirrors
// providerClients: a stable_diffusion_cpp target must reach the ONE shared
// OpenAI-compatible client's ProbeSdcppCapabilities -- which is what makes the
// probe ride the outbound app transport -- while a provider whose client lacks
// the capability answers ErrUnavailable and sends nothing.
func TestMultiplexerDispatchesSdcppCapabilitiesToOpenAICompatibleClient(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		_, _ = w.Write([]byte(`{"supported_modes":["img_gen"],"model":{"stem":"flux1-dev"}}`))
	}))
	defer srv.Close()
	shared := NewOpenAICompatibleClient(srv.Client())
	mux := NewMultiplexer(map[string]Client{
		routing.ProviderVLLM:               shared,
		routing.ProviderStableDiffusionCpp: shared, // same instance, exactly as providerClients wires it
		routing.ProviderOllama:             &recordingClient{},
	}, nil)

	got, err := mux.ProbeSdcppCapabilities(context.Background(), routing.Target{Provider: routing.ProviderStableDiffusionCpp, Endpoint: srv.URL})
	if err != nil {
		t.Fatalf("ProbeSdcppCapabilities(stable_diffusion_cpp) returned %v", err)
	}
	if got.Image != routing.CapabilityYes || got.ModelStem != "flux1-dev" {
		t.Fatalf("got %+v, want {Image:yes ModelStem:flux1-dev}", got)
	}
	if len(paths) != 1 || paths[0] != "/sdcpp/v1/capabilities" {
		t.Fatalf("upstream paths = %v, want exactly [/sdcpp/v1/capabilities]", paths)
	}

	got, err = mux.ProbeSdcppCapabilities(context.Background(), routing.Target{Provider: routing.ProviderOllama, Endpoint: srv.URL})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("ProbeSdcppCapabilities(ollama) error = %v, want ErrUnavailable -- a client without the capability has no verdict", err)
	}
	if got != (SdcppVerdicts{}) {
		t.Fatalf("ProbeSdcppCapabilities(ollama) = %+v, want the zero value", got)
	}
	if len(paths) != 1 {
		t.Fatalf("upstream paths = %v, want no request for a client without the capability", paths)
	}
}

// TestMultiplexerDispatchesRuntimeEnsureToOpenAICompatibleClient mirrors
// providerClients: a server_agent target must reach the ONE shared
// OpenAI-compatible client's EnsureRuntimeModel, so the ensure POST rides the
// outbound app transport. A provider whose client lacks the capability, with
// no fallback that has it, answers ErrUnavailable and sends nothing; a
// fallback that has it is used.
func TestMultiplexerDispatchesRuntimeEnsureToOpenAICompatibleClient(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.Method+" "+r.URL.Path)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"status":"running"}`))
	}))
	defer srv.Close()
	seen := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), paths...)
	}
	shared := NewOpenAICompatibleClient(srv.Client())
	mux := NewMultiplexer(map[string]Client{
		routing.ProviderVLLM:        shared,
		routing.ProviderServerAgent: shared, // same instance, exactly as providerClients wires it
		routing.ProviderOllama:      &recordingClient{},
	}, nil)

	if err := mux.EnsureRuntimeModel(context.Background(), routing.Target{Provider: routing.ProviderServerAgent, Endpoint: srv.URL, ProviderModel: "flux"}); err != nil {
		t.Fatalf("EnsureRuntimeModel(server_agent) returned %v", err)
	}
	if got := seen(); len(got) != 1 || got[0] != "POST /ensure/flux" {
		t.Fatalf("upstream requests = %v, want exactly [POST /ensure/flux]", got)
	}

	err := mux.EnsureRuntimeModel(context.Background(), routing.Target{Provider: routing.ProviderOllama, Endpoint: srv.URL, ProviderModel: "flux"})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("EnsureRuntimeModel(ollama) error = %v, want ErrUnavailable -- a client without the capability cannot start a child", err)
	}
	if want := `provider.unavailable: runtime ensure not supported for provider "ollama"`; err.Error() != want {
		t.Fatalf("EnsureRuntimeModel(ollama) error text = %q, want %q", err.Error(), want)
	}
	if got := seen(); len(got) != 1 {
		t.Fatalf("upstream requests = %v, want no request for a client without the capability", got)
	}

	withFallback := NewMultiplexer(map[string]Client{routing.ProviderOllama: &recordingClient{}}, shared)
	if err := withFallback.EnsureRuntimeModel(context.Background(), routing.Target{Provider: routing.ProviderOllama, Endpoint: srv.URL, ProviderModel: "flux"}); err != nil {
		t.Fatalf("EnsureRuntimeModel(ollama, fallback with the capability) returned %v", err)
	}
	if got := seen(); len(got) != 2 || got[1] != "POST /ensure/flux" {
		t.Fatalf("upstream requests = %v, want the fallback's POST /ensure/flux as the second", got)
	}
}

func TestMultiplexerCompleteStreamRoutesToStreamingClient(t *testing.T) {
	mux := NewMultiplexer(map[string]Client{routing.ProviderMock: NewMock()}, nil)
	got := ""
	err := mux.CompleteStream(context.Background(), routing.Target{Provider: routing.ProviderMock},
		inference.Request{Model: "m", Messages: []inference.Message{{Role: inference.RoleUser, Content: []inference.ContentPart{{Type: inference.ContentText, Text: "hi"}}}}},
		func(ev inference.StreamEvent) error { got += ev.Text; return nil })
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if got == "" {
		t.Fatalf("expected streamed text")
	}
}

func TestMultiplexerCompleteStreamUnsupportedProvider(t *testing.T) {
	mux := NewMultiplexer(map[string]Client{"x": nonStreamingClient{}}, nil)
	err := mux.CompleteStream(context.Background(), routing.Target{Provider: "x"},
		inference.Request{Model: "m", Messages: []inference.Message{{Role: inference.RoleUser, Content: []inference.ContentPart{{Type: inference.ContentText, Text: "hi"}}}}},
		func(inference.StreamEvent) error { return nil })
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
}

type recordingClient struct {
	response Response
	calls    int
	target   routing.Target
}

func (c *recordingClient) Complete(ctx context.Context, target routing.Target, req inference.Request) (Response, error) {
	c.calls++
	c.target = target
	return c.response, nil
}

type recordingListerClient struct {
	models []string
	calls  int
	target routing.Target
}

func (c *recordingListerClient) Complete(ctx context.Context, target routing.Target, req inference.Request) (Response, error) {
	return Response{}, ErrUnavailable
}

func (c *recordingListerClient) ListModels(ctx context.Context, target routing.Target) ([]string, error) {
	c.calls++
	c.target = target
	return c.models, nil
}

type recordingProberClient struct {
	calls  int
	target routing.Target
	path   string
	err    error
}

func (c *recordingProberClient) Complete(context.Context, routing.Target, inference.Request) (Response, error) {
	return Response{}, ErrUnavailable
}

func (c *recordingProberClient) Probe(_ context.Context, target routing.Target, path string) error {
	c.calls++
	c.target = target
	c.path = path
	return c.err
}

type nonStreamingClient struct{}

func (nonStreamingClient) Complete(context.Context, routing.Target, inference.Request) (Response, error) {
	return Response{}, nil
}

// endpointRecordingClient records the Endpoint of the target each dispatch
// method was handed.
type endpointRecordingClient struct {
	endpoints []string
}

func (c *endpointRecordingClient) Complete(_ context.Context, target routing.Target, _ inference.Request) (Response, error) {
	c.endpoints = append(c.endpoints, target.Endpoint)
	return Response{}, nil
}

func (c *endpointRecordingClient) CompleteStream(_ context.Context, target routing.Target, _ inference.Request, _ StreamEmit) error {
	c.endpoints = append(c.endpoints, target.Endpoint)
	return nil
}

func (c *endpointRecordingClient) ProxyNative(_ context.Context, target routing.Target, _ string, _ []byte, _ string) (*ProxyResponse, error) {
	c.endpoints = append(c.endpoints, target.Endpoint)
	return &ProxyResponse{StatusCode: http.StatusOK}, nil
}

func (c *endpointRecordingClient) ProxyNativeDuplex(_ context.Context, target routing.Target, _ string, _ io.Reader, _ string) (*ProxyResponse, error) {
	c.endpoints = append(c.endpoints, target.Endpoint)
	return &ProxyResponse{StatusCode: http.StatusOK}, nil
}

func (c *endpointRecordingClient) DialWebSocket(_ context.Context, target routing.Target, _, _ string, _ http.Header) (*websocket.Conn, *http.Response, error) {
	c.endpoints = append(c.endpoints, target.Endpoint)
	return nil, nil, nil
}

// dispatchAll drives every target-taking dispatch method of mux once and
// returns the errors in call order.
func dispatchAll(ctx context.Context, mux *Multiplexer, target routing.Target) []error {
	_, errComplete := mux.Complete(ctx, target, inference.Request{})
	errStream := mux.CompleteStream(ctx, target, inference.Request{}, func(inference.StreamEvent) error { return nil })
	_, errProxy := mux.ProxyNative(ctx, target, "/p", nil, "")
	_, errDuplex := mux.ProxyNativeDuplex(ctx, target, "/p", nil, "")
	_, _, errDial := mux.DialWebSocket(ctx, target, "/p", "", nil)
	return []error{errComplete, errStream, errProxy, errDuplex, errDial}
}

// TestMultiplexerEndpointOverride: a GitHub Copilot target (no endpoint of its
// own) is dispatched to the endpoint override its ctx carries, on every dispatch
// method; without an override it is refused before its client is called. Every
// other target keeps its own endpoint, an override on its ctx notwithstanding.
func TestMultiplexerEndpointOverride(t *testing.T) {
	const host = "https://api.business.githubcopilot.com"
	rec := &endpointRecordingClient{}
	mux := NewMultiplexer(map[string]Client{routing.ProviderVendorOpenAI: rec}, nil)
	copilot := routing.Target{Provider: routing.ProviderVendorOpenAI, Vendor: routing.VendorGitHubCopilot, Subscription: true}
	ctx := WithUpstreamAuthEndpoint(WithUpstreamAuthHeaders(context.Background(), "", "tid=fake-bearer", nil), host)

	for i, err := range dispatchAll(ctx, mux, copilot) {
		if err != nil {
			t.Fatalf("dispatch %d with an override: %v", i, err)
		}
	}
	if len(rec.endpoints) != 5 {
		t.Fatalf("client calls = %d, want 5", len(rec.endpoints))
	}
	for i, got := range rec.endpoints {
		if got != host {
			t.Fatalf("dispatch %d endpoint = %q, want the override %q", i, got, host)
		}
	}
	if copilot.Endpoint != "" {
		t.Fatal("the caller's target was written to")
	}

	// No override: refused as unavailable, the client never sees the target.
	rec.endpoints = nil
	noHost := WithUpstreamAuthHeaders(context.Background(), "", "", map[string]string{"Editor-Version": "vscode/1"})
	for i, err := range dispatchAll(noHost, mux, copilot) {
		if !errors.Is(err, ErrUpstreamCredentialUnavailable) || !errors.Is(err, ErrUnavailable) {
			t.Fatalf("dispatch %d without an override = %v, want ErrUpstreamCredentialUnavailable", i, err)
		}
	}
	if len(rec.endpoints) != 0 {
		t.Fatalf("a Copilot target without a host reached its client %d time(s)", len(rec.endpoints))
	}

	// Any other target keeps its own endpoint, with or without an override.
	plain := routing.Target{Provider: routing.ProviderVendorOpenAI, Vendor: routing.VendorOpenAI, Endpoint: "https://api.openai.com"}
	for _, c := range []context.Context{context.Background(), ctx} {
		rec.endpoints = nil
		for i, err := range dispatchAll(c, mux, plain) {
			if err != nil {
				t.Fatalf("dispatch %d of a plain target: %v", i, err)
			}
		}
		for i, got := range rec.endpoints {
			if got != plain.Endpoint {
				t.Fatalf("dispatch %d endpoint = %q, want the target's own %q", i, got, plain.Endpoint)
			}
		}
	}
}
