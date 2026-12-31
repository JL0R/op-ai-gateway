// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"slices"
	"testing"
)

// agentModelsWorld offers an openai model, an anthropic-only model and the
// openai-flavored subscription image model.
func agentModelsWorld(t *testing.T) *Service {
	t.Helper()
	rs := routing.NewMemoryStore()
	on, off := routing.EndpointModeTranslate, routing.EndpointModeDisabled
	offerServedShapes(t, rs, "agentmodels", []servedShape{
		{name: "chat-openai", appType: routing.ProviderVLLM, appFlavors: []string{flavorOpenAI}, appMessages: off, served: []string{flavorOpenAI}},
		{name: "claude-only", appType: routing.ProviderVLLM, appFlavors: []string{flavorAnthropic}, appMessages: on, served: []string{flavorAnthropic}},
		{name: routing.OpenAISubscriptionImageModel, appType: routing.ProviderVLLM, appFlavors: []string{flavorOpenAI}, appMessages: off, served: []string{flavorOpenAI}},
	})
	return offerSvc(rs, nil)
}

func TestAgentModelsIsOpenAIFlavorWithoutImageModel(t *testing.T) {
	svc := agentModelsWorld(t)
	got := svc.AgentModels(context.Background(), auth.Token{UserID: "usr_1"})
	var ids []string
	for _, m := range got {
		ids = append(ids, m.ID)
	}
	if !slices.Equal(ids, []string{"chat-openai"}) {
		t.Fatalf("AgentModels = %v, want only chat-openai", ids)
	}
	// The full list still carries the other rows, so the narrowing is what removed them.
	all := modelsByID(svc.Models(context.Background(), auth.Token{UserID: "usr_1"}))
	for _, name := range []string{"claude-only", routing.OpenAISubscriptionImageModel} {
		if _, ok := all[name]; !ok {
			t.Fatalf("Models lacks %s: the world does not exercise the narrowing", name)
		}
	}
}

func TestRequireAgentModelRejectsUnreachableModel(t *testing.T) {
	svc := agentModelsWorld(t)
	ctx := context.Background()
	parent := auth.Token{UserID: "usr_1"}
	for _, model := range []string{"claude-only", routing.OpenAISubscriptionImageModel, "no-such-model"} {
		if err := svc.requireAgentModel(ctx, parent, model); !errors.Is(err, ErrAgentModelNotAllowed) {
			t.Errorf("model %q: err = %v, want ErrAgentModelNotAllowed", model, err)
		}
	}
	for _, model := range []string{"chat-openai", ""} {
		if err := svc.requireAgentModel(ctx, parent, model); err != nil {
			t.Errorf("model %q: err = %v, want nil", model, err)
		}
	}
}
