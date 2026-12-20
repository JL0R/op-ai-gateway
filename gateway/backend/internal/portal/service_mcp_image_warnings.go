package portal

import (
	"context"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/routing"
)

// Warning codes of a saved builtin_images server. A warning never blocks the
// save: the listing can change after it, and an id may be served by a model
// the saving admin cannot see.
const (
	// McpWarnImageModelUnknown: the id is not in the gateway's model listing.
	McpWarnImageModelUnknown = "mcp.image_model_unknown"
	// McpWarnImageModelNotImage: the id is listed but cannot generate images.
	McpWarnImageModelNotImage = "mcp.image_model_not_image"
	// McpWarnDefaultModelNoEdit: the default model generates images but cannot edit them.
	McpWarnDefaultModelNoEdit = "mcp.default_model_no_edit"
)

// McpServerWarning is one non-blocking finding about a saved server.
type McpServerWarning struct {
	Code  string `json:"code"`
	Model string `json:"model"`
}

// imageModelWarnings checks the models and the default model of set against
// the listing: the models in their stored order, then the default. Each id is
// checked once; an empty listing (also a failed read) yields nil.
func imageModelWarnings(set mcpconf.ImagesSettings, models []ModelDTO) []McpServerWarning {
	if len(models) == 0 {
		return nil
	}
	byID := make(map[string]ModelDTO, len(models))
	for _, m := range models {
		byID[m.ID] = m
	}
	var out []McpServerWarning
	seen := make(map[string]bool, len(set.Models)+1)
	check := func(id string) {
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		m, ok := byID[id]
		switch {
		case !ok:
			out = append(out, McpServerWarning{Code: McpWarnImageModelUnknown, Model: id})
		case !m.Image:
			out = append(out, McpServerWarning{Code: McpWarnImageModelNotImage, Model: id})
		}
	}
	for _, id := range set.Models {
		check(id)
	}
	check(set.DefaultModel)
	if m, ok := byID[set.DefaultModel]; ok && m.Image && !m.ImageEdit {
		out = append(out, McpServerWarning{Code: McpWarnDefaultModelNoEdit, Model: set.DefaultModel})
	}
	return out
}

// withImageWarnings adds the model warnings to the DTO of a just-saved
// builtin_images server. Other kinds pass through unchanged.
func (s *Service) withImageWarnings(ctx context.Context, principal auth.Token, srv routing.McpServer, dto McpServerDTO) McpServerDTO {
	if srv.Kind != mcpconf.KindImages {
		return dto
	}
	parsed, err := mcpconf.ParseSettings(srv.Kind, srv.Settings)
	if err != nil {
		return dto
	}
	set, ok := parsed.(mcpconf.ImagesSettings)
	if !ok {
		return dto
	}
	dto.Warnings = imageModelWarnings(set, s.ManageModels(ctx, principal).Data)
	return dto
}
