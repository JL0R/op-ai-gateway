// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"slices"
)

// OpenAIFlavorModels keeps the model rows whose flavors carry openai: the
// names /v1/chat/completions serves. /v1/models lists from these rows (through
// the gateway's openAIModelDTOs) and AgentModels narrows them further, so the
// two lists cannot drift.
func OpenAIFlavorModels(models []ModelDTO) []ModelDTO {
	return FilterModels(models, func(m ModelDTO) bool { return slices.Contains(m.Flavors, routing.APIFlavorOpenAI) })
}

// FilterModels keeps, in order, the rows keep accepts; the result is non-nil.
func FilterModels(models []ModelDTO, keep func(ModelDTO) bool) []ModelDTO {
	out := make([]ModelDTO, 0, len(models))
	for _, m := range models {
		if keep(m) {
			out = append(out, m)
		}
	}
	return out
}

// AgentModels is the model list an agent session started under parent can
// choose from: the models parent reaches over the OpenAI flavor (what /v1/models
// lists for it), minus the subscription image model, which is no chat model.
func (s *Service) AgentModels(ctx context.Context, parent auth.Token) []ModelDTO {
	rows := OpenAIFlavorModels(s.Models(ctx, parent).Data)
	return FilterModels(rows, func(m ModelDTO) bool { return m.ID != routing.OpenAISubscriptionImageModel })
}

// requireAgentModel refuses a start that names a model parent does not reach
// (ErrAgentModelNotAllowed); an empty model is always allowed.
func (s *Service) requireAgentModel(ctx context.Context, parent auth.Token, model string) error {
	if model == "" {
		return nil
	}
	if slices.ContainsFunc(s.AgentModels(ctx, parent), func(m ModelDTO) bool { return m.ID == model }) {
		return nil
	}
	return ErrAgentModelNotAllowed
}
