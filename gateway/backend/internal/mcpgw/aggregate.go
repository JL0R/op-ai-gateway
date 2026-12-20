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
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Prompts, resources and completions of container servers (MCP Gateway §14.6). They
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
// resources and no refresh has reached the router yet: maybe says so, so that the capabilities of an initialize that
// ran before the first list do not rule them out for the whole session. The
// list that follows (it waits for the first lists) then tells the truth.
type remoteFeatures struct {
	prompts   []featureItem[mcp.Prompt]
	resources []featureItem[mcp.Resource]
	templates []featureItem[mcp.ResourceTemplate]
	// completions says a server offers completions (or may, if never listed).
	completions bool
	maybe       bool
	// promptsOffered and resourcesOffered: a per_user or jwt server whose
	// lists for this principal are not known yet advertised the feature.
	promptsOffered   bool
	resourcesOffered bool
}

func (f remoteFeatures) hasPrompts() bool { return len(f.prompts) > 0 || f.maybe || f.promptsOffered }

func (f remoteFeatures) hasResources() bool {
	return len(f.resources)+len(f.templates) > 0 || f.maybe || f.resourcesOffered
}

// features reads the cached prompts, resources and templates of the container
// servers among servers that p can use: the server's own lists, or p's own
// lists of a per_user or jwt server (featureKey). Before p's own lists are
// known, the capabilities the template instance advertised stand in for
// them.
func (g *Gateway) features(p Principal, servers []routing.McpServer) remoteFeatures {
	var f remoteFeatures
	if g.remote == nil {
		return f
	}
	now, ttl := g.now(), g.remote.o.ListTTL
	for _, srv := range servers {
		if cs, ok := g.remote.usable(p, srv); ok {
			g.addServerFeatures(&f, p, srv, cs, now, ttl)
		}
	}
	return f
}

// addServerFeatures adds to f what the usable container server srv offers p.
func (g *Gateway) addServerFeatures(f *remoteFeatures, p Principal, srv routing.McpServer, cs mcpconf.ContainerSettings, now time.Time, ttl time.Duration) {
	lists := g.remote.lists
	if !lists.known(srv.ID) {
		// Never listed: it may offer them until a refresh has reached the
		// router; after a failed one it offers nothing until a list works.
		if !lists.settled(srv.ID) {
			f.maybe, f.completions = true, true
		}
		return
	}
	shared := lists.lists(srv.ID, now, ttl)
	if shared.completions {
		f.completions = true
	}
	key := featureKey(p, srv, cs)
	if key == srv.ID {
		f.add(srv.Slug, shared)
		return
	}
	if !lists.known(key) {
		f.promptsOffered = f.promptsOffered || shared.offersPrompts
		f.resourcesOffered = f.resourcesOffered || shared.offersResources
		return
	}
	f.add(srv.Slug, lists.lists(key, now, ttl))
}

// add appends the prompts, resources and templates of l, tagged with slug.
func (f *remoteFeatures) add(slug string, l remoteLists) {
	for _, it := range l.prompts {
		f.prompts = append(f.prompts, featureItem[mcp.Prompt]{slug, it})
	}
	for _, it := range l.resources {
		f.resources = append(f.resources, featureItem[mcp.Resource]{slug, it})
	}
	for _, it := range l.templates {
		f.templates = append(f.templates, featureItem[mcp.ResourceTemplate]{slug, it})
	}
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
	s.addResources(g, srv, f)
}

// containerServer finds the container server slug in the request's set that
// the principal can use (a per-user server is closed to a service). The
// answer never says whether a server of that name exists.
func (s *requestScope) containerServer(g *Gateway, slug string) (routing.McpServer, mcpconf.ContainerSettings, bool) {
	if g.remote == nil || slug == "" {
		return routing.McpServer{}, mcpconf.ContainerSettings{}, false
	}
	i := slices.IndexFunc(s.servers, func(srv routing.McpServer) bool { return srv.Slug == slug })
	if i < 0 {
		return routing.McpServer{}, mcpconf.ContainerSettings{}, false
	}
	cs, ok := g.remote.usable(s.principal, s.servers[i])
	if !ok {
		return routing.McpServer{}, mcpconf.ContainerSettings{}, false
	}
	return s.servers[i], cs, true
}

// aggregateMiddleware answers prompts/get, resources/read and
// completion/complete from the container servers; the lists come from what
// register added. It runs before the SDK looks the request up, so a name or
// URI the cache does not know yet (a cold cache, a template match) still
// reaches the container, which decides.
func (g *Gateway) aggregateMiddleware(scope *requestScope) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if res, handled, err := g.routeFeature(ctx, scope, method, req); handled {
				return res, err
			}
			return next(ctx, method, req)
		}
	}
}

// routeFeature answers req when it is a prompts/get, resources/read or
// completion/complete with params; handled is false for anything else.
func (g *Gateway) routeFeature(ctx context.Context, scope *requestScope, method string, req mcp.Request) (res mcp.Result, handled bool, err error) {
	switch r := req.(type) {
	case *mcp.GetPromptRequest:
		if method == "prompts/get" && r.Params != nil {
			res, err = g.getPrompt(ctx, scope, r)
			return res, true, err
		}
	case *mcp.ReadResourceRequest:
		if method == "resources/read" && r.Params != nil {
			res, err = g.readResource(ctx, scope, r)
			return res, true, err
		}
	case *mcp.CompleteRequest:
		if method == "completion/complete" && r.Params != nil {
			res, err = g.complete(ctx, scope, r)
			return res, true, err
		}
	}
	return nil, false, nil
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
	var srv routing.McpServer
	var cs mcpconf.ContainerSettings
	var ok bool
	switch ref.Type {
	case "ref/prompt":
		var slug string
		if slug, cp.Name, ok = scope.resolvePrompt(ref.Name); ok {
			srv, cs, ok = scope.containerServer(g, slug)
		}
	case "ref/resource":
		srv, cs, cp.URI, ok = g.resolveResource(scope, ref.URI)
	}
	if !ok {
		return nil, bad
	}
	params := &mcp.CompleteParams{Argument: req.Params.Argument, Context: req.Params.Context, Ref: &cp}
	var out *mcp.CompleteResult
	err := g.featureCall(ctx, scope, "completion/complete", srv, cs, func(ctx context.Context, s *mcp.ClientSession) error {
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

// featureCall runs fn on srv's pooled session for a prompts/get,
// resources/read or completion/complete. It counts against the same
// per-server calls_per_minute limit as tools/call (over it: the internal
// error "rate_limited: retry after N s"), opens a span and writes one
// structured log line. It is not written to the persisted call log, which is
// a record of tool calls.
func (g *Gateway) featureCall(ctx context.Context, scope *requestScope, method string, srv routing.McpServer, cs mcpconf.ContainerSettings, fn func(context.Context, *mcp.ClientSession) error) error {
	if !trace.SpanContextFromContext(ctx).IsValid() && scope.ctx != nil {
		if sc := trace.SpanContextFromContext(scope.ctx); sc.IsValid() {
			ctx = trace.ContextWithSpanContext(ctx, sc)
		}
	}
	ctx, span := callTracer.Start(ctx, "mcp."+method)
	defer span.End()
	start := g.now()
	outcome, code := OutcomeOK, ""
	var err error
	if limited, ok := g.admit(entry{srv: srv}, scope.principal); !ok {
		outcome, code = OutcomeRateLimited, codeRateLimited
		err = internalRPCError(resultTextOf(limited))
	} else if err = g.remote.passthrough(ctx, scope.principal, srv, cs, fn); err != nil {
		outcome = OutcomeToolError
		var je *jsonrpc.Error
		if errors.As(err, &je) {
			code, _, _ = strings.Cut(je.Message, ":")
		}
		code = truncateUTF8(code, maxRecordedNameBytes)
	}
	span.SetAttributes(attribute.String("mcp.server_slug", srv.Slug), attribute.String("mcp.outcome", outcome))
	g.logger().InfoContext(ctx, "mcp feature call",
		"principal", scope.principal, "endpoint", scope.endpoint, "method", method,
		"server_id", srv.ID, "server_slug", srv.Slug, "outcome", outcome, "error_code", code,
		"duration_ms", g.now().Sub(start).Milliseconds())
	return err
}

// passthrough runs fn on srv's pooled session as p and maps a failure to the
// JSON-RPC error the client gets: a container error stays as it is (code,
// message), the router's unavailable reasons become an internal error
// "container_unavailable: <reason>" (the tool-error vocabulary), missing
// credentials "credentials_missing: ...", and anything else a generic
// internal error (logged). The caller has checked that p may use srv.
func (r *remote) passthrough(ctx context.Context, p Principal, srv routing.McpServer, cs mcpconf.ContainerSettings, fn func(context.Context, *mcp.ClientSession) error) error {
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
