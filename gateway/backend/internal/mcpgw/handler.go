// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// requestScope is what Handler resolved for one HTTP request before the SDK
// sees it: the principal, the endpoint, the slug of a single-server endpoint,
// and the servers the request may reach.
type requestScope struct {
	ctx       context.Context
	principal Principal
	endpoint  string
	slug      string
	servers   []routing.McpServer
	wait      listWait
}

type scopeKey struct{}

// Handler serves /mcp (every effective server) and /mcp/<slug> (one server).
// It expects a principal in the request context (WithPrincipal) and answers
// 500 without one, 500 on a directory or module-switch read error, and 404
// mcp.not_found while the module is off and for an unknown, disabled or
// ungranted slug (one body for all of them). The rest is the SDK's stateless
// Streamable HTTP handler: initialize-era clients get initialize answered
// without a session id and 405 on GET and DELETE; 2026-07-28 clients get the
// stateless protocol including subscriptions/listen.
//
// The handler is built once per Gateway and shared by every request.
func (g *Gateway) Handler() http.Handler {
	g.handlerOnce.Do(func() {
		g.handler = &gatewayHandler{g: g, sdk: mcp.NewStreamableHTTPHandler(g.serverFor, &mcp.StreamableHTTPOptions{
			Stateless:                  true,
			DisableLocalhostProtection: true,
			MaxRequestBodyBytes:        g.o.MaxRequestBodyBytes,
		})}
	})
	return g.handler
}

// gatewayHandler is the Gateway's HTTP handler around the SDK's stateless
// Streamable HTTP handler.
type gatewayHandler struct {
	g   *Gateway
	sdk http.Handler
}

func (h *gatewayHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.g.serveHTTP(w, r, h.sdk)
}

func (g *Gateway) serveHTTP(w http.ResponseWriter, r *http.Request, sdk http.Handler) {
	ctx := r.Context()
	p, ok := PrincipalFrom(ctx)
	if !ok {
		g.logger().ErrorContext(ctx, "mcp: request reached the handler without a principal")
		writeInternalError(w)
		return
	}
	endpoint, slug, ok := parseMCPPath(r.URL.Path)
	if !ok {
		writeNotFound(w)
		return
	}
	enabled, err := g.o.Directory.McpModuleEnabled(ctx)
	if err != nil {
		g.logger().ErrorContext(ctx, "mcp: reading the module switch failed", "error", err)
		writeInternalError(w)
		return
	}
	if !enabled {
		writeNotFound(w)
		return
	}
	servers, err := g.effectiveServers(ctx, p)
	if err != nil {
		g.logger().ErrorContext(ctx, "mcp: resolving the effective server set failed", "error", err, "principal", p)
		writeInternalError(w)
		return
	}
	if endpoint == EndpointServer {
		i := slices.IndexFunc(servers, func(s routing.McpServer) bool { return s.Slug == slug })
		if i < 0 {
			writeNotFound(w)
			return
		}
		servers = servers[i : i+1]
	}
	scope := &requestScope{ctx: ctx, principal: p, endpoint: endpoint, slug: slug, servers: servers, wait: peekListWait(r, endpoint, slug)}
	sdk.ServeHTTP(w, r.WithContext(context.WithValue(ctx, scopeKey{}, scope)))
}

// maxPeekBytes bounds how much of a request body peekListWait reads; a larger
// body is passed on untouched and waits for nothing.
const maxPeekBytes = 64 << 10

// peekListWait reads the JSON-RPC method of a POST (and the tool name of a
// tools/call) without consuming the body, to decide which first lists of
// container servers the request waits for: all for tools/list, the called
// server for tools/call, prompts/get, resources/read and completion/complete
// (prompts/list, resources/list and resources/templates/list wait like
// tools/list), none for anything else (initialize, ping,
// notifications, other calls). The prompt and resource methods also want the
// principal's own lists of per_user and jwt servers (listWait.features). A
// batch waits for the union of its members.
func peekListWait(r *http.Request, endpoint, slug string) listWait {
	if r.Method != http.MethodPost || r.Body == nil || r.Body == http.NoBody {
		return listWait{}
	}
	head, err := io.ReadAll(io.LimitReader(r.Body, maxPeekBytes+1))
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(head), r.Body), r.Body}
	if err != nil || len(head) > maxPeekBytes {
		return listWait{}
	}
	var w listWait
	for _, m := range peekMessages(head) {
		w.add(m, endpoint, slug)
	}
	return w
}

// peekMessage is the part of a JSON-RPC message that peekListWait reads.
type peekMessage struct {
	Method string `json:"method"`
	Params struct {
		Name string `json:"name"`
		URI  string `json:"uri"`
		Ref  struct {
			Name string `json:"name"`
			URI  string `json:"uri"`
		} `json:"ref"`
	} `json:"params"`
}

// peekMessages decodes a single message or a batch; a body that does not
// decode yields none.
func peekMessages(head []byte) []peekMessage {
	trimmed := bytes.TrimSpace(head)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		var msgs []peekMessage
		_ = json.Unmarshal(trimmed, &msgs)
		return msgs
	}
	var m peekMessage
	if json.Unmarshal(trimmed, &m) != nil {
		return nil
	}
	return []peekMessage{m}
}

// add widens w by what the message m waits for (see peekListWait).
func (w *listWait) add(m peekMessage, endpoint, slug string) {
	switch m.Method {
	case "tools/list":
		w.all = true
	case "prompts/list", "resources/list", "resources/templates/list":
		w.all, w.features = true, true
	case "prompts/get":
		w.slug, w.features = peekSlug(endpoint, slug, m.Params.Name, ""), true
	case "resources/read":
		w.slug, w.features = peekSlug(endpoint, slug, "", m.Params.URI), true
	case "completion/complete":
		w.slug, w.features = peekSlug(endpoint, slug, m.Params.Ref.Name, m.Params.Ref.URI), true
	case "tools/call":
		if endpoint == EndpointServer {
			w.slug = slug
		} else if s, _, ok := SplitName(m.Params.Name); ok {
			w.slug = s
		}
	}
}

// peekSlug is the server a prompt name (aggregate: <slug>_<prompt>) or a
// resource URI (aggregate: mcp+gw://<slug>/...) points at; the endpoint's own
// server on a single-server endpoint.
func peekSlug(endpoint, slug, promptName, uri string) string {
	if endpoint == EndpointServer {
		return slug
	}
	if promptName != "" {
		s, _, _ := SplitName(promptName)
		return s
	}
	s, _, _ := SplitResourceURI(uri)
	return s
}

// parseMCPPath maps /mcp to the aggregate endpoint and /mcp/<slug> to a single
// server.
func parseMCPPath(path string) (endpoint, slug string, ok bool) {
	rest, found := strings.CutPrefix(path, "/mcp")
	switch {
	case !found:
		return "", "", false
	case rest == "" || rest == "/":
		return EndpointAggregate, "", true
	}
	slug = strings.TrimSuffix(strings.TrimPrefix(rest, "/"), "/")
	if !strings.HasPrefix(rest, "/") || slug == "" || strings.Contains(slug, "/") {
		return "", "", false
	}
	return EndpointServer, slug, true
}

func writeNotFound(w http.ResponseWriter) {
	writeError(w, http.StatusNotFound, "mcp.not_found", "MCP server not found")
}

func writeInternalError(w http.ResponseWriter) {
	writeError(w, http.StatusInternalServerError, "mcp.internal_error", "internal error")
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": message}})
}

// serverFor builds the request's own *mcp.Server (the SDK calls it once per
// HTTP request in stateless mode). It registers only the request's effective
// tools plus the container servers' prompts, resources and templates, so the
// SDK's unknown-tool error covers every name outside the set. It advertises
// tools with listChanged, and prompts, resources and completions only where a
// container server offers them (aggregate.go).
func (g *Gateway) serverFor(r *http.Request) *mcp.Server {
	scope, ok := r.Context().Value(scopeKey{}).(*requestScope)
	if !ok {
		return nil
	}
	entries := g.catalog(r.Context(), scope.principal, scope.servers, scope.endpoint == EndpointAggregate, scope.wait)
	features := g.features(scope.principal, scope.servers)
	srv := mcp.NewServer(&mcp.Implementation{Name: ServerName, Version: g.o.Version}, &mcp.ServerOptions{
		Capabilities: features.capabilities(),
	})
	scope.register(g, srv, features)
	byName := make(map[string]entry, len(entries))
	for _, e := range entries {
		byName[e.name] = e
		t := &mcp.Tool{
			Name:        e.name,
			Title:       e.tool.Title,
			Description: e.tool.Description,
			InputSchema: e.schema,
		}
		t.Annotations = toolAnnotations(e.tool)
		srv.AddTool(t, g.toolHandler(scope, e))
	}
	srv.AddReceivingMiddleware(g.callMiddleware(scope, byName), g.listenMiddleware(scope), g.aggregateMiddleware(scope))
	return srv
}

type callStateKey struct{}

// callState carries the call in flight from the middleware to the tool
// handler, which fills in the outcome and the names of the binary blocks it
// answered with (Content.Name, which has no wire form), for keepFiles.
type callState struct {
	call  *toolCall
	names map[mcp.Content]string
}

// toolAnnotations are t's MCP annotations: none for a tool that is neither
// ReadOnly nor sets Hints, readOnlyHint for a ReadOnly one, and with Hints the
// destructive and idempotent hints as well.
func toolAnnotations(t Tool) *mcp.ToolAnnotations {
	if !t.ReadOnly && t.Hints == nil {
		return nil
	}
	a := &mcp.ToolAnnotations{ReadOnlyHint: t.ReadOnly}
	if h := t.Hints; h != nil {
		destructive := h.Destructive
		a.DestructiveHint, a.IdempotentHint = &destructive, h.Idempotent
	}
	return a
}

// toolHandler runs e's built-in for a tools/call the middleware admitted.
func (g *Gateway) toolHandler(scope *requestScope, e entry) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		state, _ := ctx.Value(callStateKey{}).(*callState)
		c := &toolCall{}
		if state != nil {
			c = state.call
		}
		res := g.run(ctx, scope.principal, e, req.Params.Arguments, c)
		out, names := sdkResult(res)
		if state != nil {
			state.names = names
		}
		return out, nil
	}
}

// callMiddleware wraps tools/call: it names the call from the body (never the
// mirrored Mcp-Method/Mcp-Name headers), applies the rate limit, opens the
// span, and writes the log line and the call record. A name outside the
// request's tools passes to the SDK for its unknown-tool error and is recorded
// as refused/unknown_tool with no server id, within the per-principal
// unknown-tool limit (admitUnknown); over it the call gets the rate_limited
// tool error and no record.
func (g *Gateway) callMiddleware(scope *requestScope, byName map[string]entry) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			callReq, ok := req.(*mcp.CallToolRequest)
			if method != "tools/call" || !ok || callReq.Params == nil {
				return next(ctx, method, req)
			}
			c, e, known := scope.newToolCall(callReq, byName)
			if !known {
				return g.unknownCall(ctx, scope, c, next, method, req)
			}
			ctx = g.beginCall(ctx, scope.ctx, c)
			defer g.finishCall(ctx, c)
			if limited, ok := g.admit(e, scope.principal); !ok {
				c.outcome, c.errorCode = OutcomeRateLimited, codeRateLimited
				return toSDKResult(limited), nil
			}
			if code := g.approve(ctx, scope.ctx, scope.principal, e, callReq.Params.Arguments); code != "" {
				c.outcome, c.errorCode = OutcomeRefused, code
				return toSDKResult(ToolError(code, approvalDetail[code])), nil
			}
			// At SDK v1.9.1 nothing between this middleware and the tool
			// handler can fail for a registered tool (raw AddTool tools get no
			// argument validation, and header mismatches are refused before
			// dispatch), so the handler always classifies the call; finishCall
			// still guards an unclassified one.
			state := &callState{call: c}
			res, err := next(context.WithValue(ctx, callStateKey{}, state), method, req)
			if err == nil {
				g.keepFiles(ctx, scope.principal, res, state.names)
			}
			return res, err
		}
	}
}

// newToolCall names the call from the body: the entry's server and tool when
// the name is one of the request's tools (known), otherwise the slug and tool
// the name points at.
func (s *requestScope) newToolCall(req *mcp.CallToolRequest, byName map[string]entry) (c *toolCall, e entry, known bool) {
	name := req.Params.Name
	c = &toolCall{principal: s.principal, endpoint: s.endpoint}
	if info := req.ClientInfo(); info != nil {
		c.clientName, c.clientVersion = info.Name, info.Version
	}
	e, known = byName[name]
	if known {
		c.serverID, c.slug, c.tool = e.srv.ID, e.srv.Slug, e.tool.Name
		return c, e, true
	}
	c.slug, c.tool = s.unknownToolName(name)
	return c, e, false
}

// unknownToolName splits a name outside the request's tools into the slug and
// tool it points at: the endpoint's own server on a single-server endpoint, no
// slug for an aggregate name without a prefix.
func (s *requestScope) unknownToolName(name string) (slug, tool string) {
	if s.endpoint != EndpointAggregate {
		return s.slug, name
	}
	if sl, t, ok := SplitName(name); ok {
		return sl, t
	}
	return "", name
}

// unknownCall passes a call to a name outside the request's tools to the SDK
// for its unknown-tool error and records it as refused/unknown_tool, within
// the per-principal unknown-tool limit; over it the call gets the
// rate_limited tool error and no record.
func (g *Gateway) unknownCall(ctx context.Context, scope *requestScope, c *toolCall, next mcp.MethodHandler, method string, req mcp.Request) (mcp.Result, error) {
	if limited, ok := g.admitUnknown(scope.principal); !ok {
		return toSDKResult(limited), nil
	}
	ctx = g.beginCall(ctx, scope.ctx, c)
	defer g.finishCall(ctx, c)
	c.outcome, c.errorCode = OutcomeRefused, codeUnknownTool
	return next(ctx, method, req)
}

// toSDKResult is the wire form of a Result. Structured is never serialised.
func toSDKResult(r Result) *mcp.CallToolResult {
	out, _ := sdkResult(r)
	return out
}

// sdkResult is toSDKResult plus the Name of every binary block that has one,
// keyed by the wire block it became: Name has no wire form, and keepFiles,
// which sees only the wire result, names the kept file by it.
func sdkResult(r Result) (*mcp.CallToolResult, map[mcp.Content]string) {
	out := &mcp.CallToolResult{IsError: r.IsError, Content: make([]mcp.Content, 0, len(r.Content))}
	var names map[mcp.Content]string
	named := func(block mcp.Content, name string) mcp.Content {
		if name != "" {
			if names == nil {
				names = map[mcp.Content]string{}
			}
			names[block] = name
		}
		return block
	}
	for _, c := range r.Content {
		switch c.Type {
		case "image":
			out.Content = append(out.Content, named(&mcp.ImageContent{Data: c.Data, MIMEType: c.MimeType}, c.Name))
		case "audio":
			out.Content = append(out.Content, named(&mcp.AudioContent{Data: c.Data, MIMEType: c.MimeType}, c.Name))
		case "resource_link":
			out.Content = append(out.Content, &mcp.ResourceLink{URI: c.URI, Name: c.Text, MIMEType: c.MimeType})
		case "resource":
			// A resource carries Text or Data. The SDK marshals only the blob
			// when both are set, so a built-in that sets both gets its Data as
			// the resource and its Text as a text block right after it.
			if len(c.Data) == 0 {
				out.Content = append(out.Content, &mcp.EmbeddedResource{Resource: &mcp.ResourceContents{
					URI: c.URI, MIMEType: c.MimeType, Text: c.Text,
				}})
				continue
			}
			out.Content = append(out.Content, named(&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{
				URI: c.URI, MIMEType: c.MimeType, Blob: c.Data,
			}}, c.Name))
			if c.Text != "" {
				out.Content = append(out.Content, &mcp.TextContent{Text: c.Text})
			}
		default:
			out.Content = append(out.Content, &mcp.TextContent{Text: c.Text})
		}
	}
	return out, names
}
