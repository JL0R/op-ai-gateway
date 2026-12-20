// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Prompts of container servers (MCP Gateway §14.6): on /mcp a prompt is named
// <slug>_<prompt> (PrefixName), on /mcp/<slug> it keeps its own name.

// promptNameFor is the name a client sees for the container's prompt name,
// false when it cannot be exposed (a prefixed name over the limit or outside
// the name set).
func (s *requestScope) promptNameFor(slug, name string) (string, bool) {
	if s.endpoint != EndpointAggregate {
		return name, name != ""
	}
	return PrefixName(slug, name)
}

// addPrompts registers the container prompts of f with srv under their
// exposed names. The handler is never reached: the prompts/get middleware
// answers every get.
func (s *requestScope) addPrompts(g *Gateway, srv *mcp.Server, f remoteFeatures) {
	for _, it := range f.prompts {
		name, ok := s.promptNameFor(it.slug, it.item.Name)
		if !ok {
			g.logger().Warn("mcp: prompt left out, its name is too long or invalid", "code", "mcp.prompt_name_invalid", "server_slug", it.slug)
			continue
		}
		cp := *it.item
		cp.Name = name
		srv.AddPrompt(&cp, func(context.Context, *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "internal error"}
		})
	}
}

// resolvePrompt maps a requested prompt name to its container server and the
// container's own name.
func (s *requestScope) resolvePrompt(name string) (slug, orig string, ok bool) {
	if s.endpoint != EndpointAggregate {
		return s.slug, name, name != ""
	}
	return SplitName(name)
}

// getPrompt answers prompts/get from the container, with the bare name. The
// resource URIs inside the messages are mapped to their exposed form.
func (g *Gateway) getPrompt(ctx context.Context, scope *requestScope, req *mcp.GetPromptRequest) (mcp.Result, error) {
	unknown := &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: fmt.Sprintf("unknown prompt %q", truncateUTF8(req.Params.Name, maxRecordedNameBytes))}
	slug, orig, ok := scope.resolvePrompt(req.Params.Name)
	if !ok {
		return nil, unknown
	}
	srv, cs, ok := scope.containerServer(g, slug)
	if !ok {
		return nil, unknown
	}
	var out *mcp.GetPromptResult
	err := g.featureCall(ctx, scope, "prompts/get", srv, cs, func(ctx context.Context, s *mcp.ClientSession) error {
		var err error
		out, err = s.GetPrompt(ctx, &mcp.GetPromptParams{Name: orig, Arguments: req.Params.Arguments})
		return err
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		return nil, unknown
	}
	res := &mcp.GetPromptResult{Meta: out.Meta, Description: out.Description, Messages: make([]*mcp.PromptMessage, 0, len(out.Messages))}
	for _, m := range out.Messages {
		if m == nil {
			continue
		}
		cp := *m
		cp.Content = scope.rewriteContent(srv.Slug, m.Content)
		res.Messages = append(res.Messages, &cp)
	}
	return res, nil
}
