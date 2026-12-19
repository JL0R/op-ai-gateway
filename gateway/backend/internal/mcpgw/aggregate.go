// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"context"
	"errors"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Prompts, resources and completions of container servers (spec §16.5). They
// are read from the same list cache as the tools (remote_cache.go), so a
// request never lists a container for itself; get, read and complete go to the
// container through the same pooled sessions and per-request authentication as
// a tool call. Built-in servers offer none of them.

// featureItem is a cached item with the slug of the server it came from.
type featureItem[T any] struct {
	slug string
	item *T
}

// remoteFeatures is what the container servers of one request offer.
//
// A usable container server that was never listed may still offer prompts or
// resources: maybe says so, so that the capabilities of an initialize that
// ran before the first list do not rule them out for the whole session. The
// list that follows (it waits for the first lists) then tells the truth.
type remoteFeatures struct {
	prompts   []featureItem[mcp.Prompt]
	resources []featureItem[mcp.Resource]
	templates []featureItem[mcp.ResourceTemplate]
	// completions says a server offers completions (or may, if never listed).
	completions bool
	maybe       bool
}

func (f remoteFeatures) hasPrompts() bool   { return len(f.prompts) > 0 || f.maybe }
func (f remoteFeatures) hasResources() bool { return len(f.resources)+len(f.templates) > 0 || f.maybe }

// features reads the cached prompts, resources and templates of the container
// servers among servers that p can use.
func (g *Gateway) features(p Principal, servers []routing.McpServer) remoteFeatures {
	var f remoteFeatures
	if g.remote == nil {
		return f
	}
	for _, srv := range servers {
		if _, ok := g.remote.usable(p, srv); !ok {
			continue
		}
		if !g.remote.lists.known(srv.ID) {
			f.maybe, f.completions = true, true
			continue
		}
		l := g.remote.lists.lists(srv.ID, g.now(), g.remote.o.ListTTL)
		for _, it := range l.prompts {
			f.prompts = append(f.prompts, featureItem[mcp.Prompt]{srv.Slug, it})
		}
		for _, it := range l.resources {
			f.resources = append(f.resources, featureItem[mcp.Resource]{srv.Slug, it})
		}
		for _, it := range l.templates {
			f.templates = append(f.templates, featureItem[mcp.ResourceTemplate]{srv.Slug, it})
		}
		if l.completions {
			f.completions = true
		}
	}
	return f
}

// capabilities is the server's capabilities: tools with listChanged, and
// prompts, resources (never subscribe) and completions only where a container
// server offers them.
func (f remoteFeatures) capabilities() *mcp.ServerCapabilities {
	caps := &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{ListChanged: true}}
	if f.hasPrompts() {
		caps.Prompts = &mcp.PromptCapabilities{}
	}
	if f.hasResources() {
		caps.Resources = &mcp.ResourceCapabilities{}
	}
	if f.completions && (f.hasPrompts() || f.hasResources()) {
		caps.Completions = &mcp.CompletionCapabilities{}
	}
	return caps
}

// register adds the prompts, resources and templates to srv, each list in
// order of slug and then name or URI.
func (s *requestScope) register(g *Gateway, srv *mcp.Server, f remoteFeatures) {
	slices.SortStableFunc(f.prompts, func(a, b featureItem[mcp.Prompt]) int {
		return strings.Compare(a.slug+"\x00"+a.item.Name, b.slug+"\x00"+b.item.Name)
	})
	slices.SortStableFunc(f.resources, func(a, b featureItem[mcp.Resource]) int {
		return strings.Compare(a.slug+"\x00"+a.item.URI, b.slug+"\x00"+b.item.URI)
	})
	slices.SortStableFunc(f.templates, func(a, b featureItem[mcp.ResourceTemplate]) int {
		return strings.Compare(a.slug+"\x00"+a.item.URITemplate, b.slug+"\x00"+b.item.URITemplate)
	})
	s.addPrompts(g, srv, f)
	s.addResources(srv, f)
}

// containerServer finds the container server slug in the request's set that
// the principal can use (a per-user server is closed to a service). The
// answer never says whether a server of that name exists.
func (s *requestScope) containerServer(g *Gateway, slug string) (routing.McpServer, bool) {
	if g.remote == nil || slug == "" {
		return routing.McpServer{}, false
	}
	i := slices.IndexFunc(s.servers, func(srv routing.McpServer) bool { return srv.Slug == slug })
	if i < 0 {
		return routing.McpServer{}, false
	}
	if _, ok := g.remote.usable(s.principal, s.servers[i]); !ok {
		return routing.McpServer{}, false
	}
	return s.servers[i], true
}

// aggregateMiddleware answers prompts/get, resources/read and
// completion/complete from the container servers; the lists come from what
// register added. It runs before the SDK looks the request up, so a name or
// URI the cache does not know yet (a cold cache, a template match) still
// reaches the container, which decides.
func (g *Gateway) aggregateMiddleware(scope *requestScope) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			switch r := req.(type) {
			case *mcp.GetPromptRequest:
				if method == "prompts/get" && r.Params != nil {
					return g.getPrompt(ctx, scope, r)
				}
			case *mcp.ReadResourceRequest:
				if method == "resources/read" && r.Params != nil {
					return g.readResource(ctx, scope, r)
				}
			case *mcp.CompleteRequest:
				if method == "completion/complete" && r.Params != nil {
					return g.complete(ctx, scope, r)
				}
			}
			return next(ctx, method, req)
		}
	}
}

// complete routes completion/complete by the prefixed prompt or resource
// reference.
func (g *Gateway) complete(ctx context.Context, scope *requestScope, req *mcp.CompleteRequest) (mcp.Result, error) {
	bad := &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "unknown completion reference"}
	ref := req.Params.Ref
	if ref == nil {
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "missing required 'ref' field"}
	}
	cp := *ref
	var slug string
	var ok bool
	switch ref.Type {
	case "ref/prompt":
		slug, cp.Name, ok = scope.resolvePrompt(ref.Name)
	case "ref/resource":
		slug, cp.URI, ok = scope.resolveResource(ref.URI)
	}
	if !ok {
		return nil, bad
	}
	srv, ok := scope.containerServer(g, slug)
	if !ok {
		return nil, bad
	}
	params := &mcp.CompleteParams{Argument: req.Params.Argument, Context: req.Params.Context, Ref: &cp}
	var out *mcp.CompleteResult
	err := g.remote.passthrough(ctx, scope.principal, srv, func(ctx context.Context, s *mcp.ClientSession) error {
		var err error
		out, err = s.Complete(ctx, params)
		return err
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		return nil, bad
	}
	return out, nil
}

// usable reports whether srv is a container server whose settings parse and
// that p may use.
func (r *remote) usable(p Principal, srv routing.McpServer) (mcpconf.ContainerSettings, bool) {
	if srv.Kind != mcpconf.KindContainer {
		return mcpconf.ContainerSettings{}, false
	}
	cs, err := containerSettings(srv)
	if err != nil || !usableBy(p, cs) {
		return mcpconf.ContainerSettings{}, false
	}
	return cs, true
}

// passthrough runs fn on srv's pooled session as p and maps a failure to the
// JSON-RPC error the client gets: a container error stays as it is (code,
// message), the router's unavailable reasons become an internal error
// "container_unavailable: <reason>" (the tool-error vocabulary), missing
// credentials "credentials_missing: ...", and anything else a generic
// internal error (logged).
func (r *remote) passthrough(ctx context.Context, p Principal, srv routing.McpServer, fn func(context.Context, *mcp.ClientSession) error) error {
	cs, ok := r.usable(p, srv)
	if !ok {
		return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "unknown server"}
	}
	inst, refusal, err := r.instance(ctx, p, srv, cs)
	if err != nil {
		r.g.logger().WarnContext(ctx, "mcp: preparing a container request failed", "server_id", srv.ID, "error", err)
		return internalRPCError(codeUpstreamError)
	}
	if refusal != nil {
		return internalRPCError(resultTextOf(*refusal))
	}
	err = r.withSession(ctx, srv, cs, inst, fn)
	if err == nil {
		return nil
	}
	// The router's and the transport's failures first: the SDK wraps a
	// refused request in a JSON-RPC error of its own (code -32005), which is
	// not the container's answer.
	res, ferr := r.failure(ctx, srv, err)
	if ferr == nil && res.IsError {
		return internalRPCError(resultTextOf(res))
	}
	var je *jsonrpc.Error
	if errors.As(err, &je) && je.Code != codeTransportRejected {
		return je
	}
	r.g.logger().WarnContext(ctx, "mcp: a container request failed upstream", "server_id", srv.ID, "error", err)
	return internalRPCError(codeUpstreamError)
}

// codeTransportRejected is the SDK's JSON-RPC code for a request its
// transport refused.
const codeTransportRejected = -32005

func internalRPCError(message string) error {
	return &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: message}
}
