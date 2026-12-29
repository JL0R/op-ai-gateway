// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package websearch

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/filesrc"
	"op-ai-gateway/internal/routing"
)

// Options configure a Server. ProviderClient is the plain client the provider
// requests go through (15 s timeout; the provider URL is operator-set and so
// exempt from the public-address rule). Open opens a stored secret (nil keeps
// values as they are). Version goes into the User-Agent of web_fetch.
type Options struct {
	ProviderClient *http.Client
	Open           func(string) (string, error)
	Version        string
	// Fetch configures the address guard of web_fetch.
	Fetch FetchOptions
	// Saver writes a fetched file to the save_to path of web_fetch, under the
	// instance's save_to policy (mcpconf.SaveToOf). nil, as on a gateway
	// without file areas, refuses every save_to as files.module_disabled.
	Saver filesrc.Saver
}

// Server is the built-in web search server; it implements mcpgw.Builtin.
type Server struct {
	opts Options
	ep   endpoints
	gate *ddgGate
}

var _ mcpgw.Builtin = (*Server)(nil)

// New builds the server. A nil ProviderClient gets a client with a 15 s timeout.
func New(o Options) *Server {
	if o.ProviderClient == nil {
		o.ProviderClient = &http.Client{Timeout: ProviderTimeout}
	}
	if o.Version == "" {
		o.Version = DefaultVersion
	}
	return &Server{opts: o, ep: productionEndpoints, gate: defaultGate}
}

const toolWebSearch = "web_search"

// webSearchSchema, like webFetchSchema and the image tools' schemas, leaves
// additionalProperties unset: unknown fields are ignored, because hosted
// search and the portal chat pass a model's arguments on as they are.
const webSearchSchema = `{
  "type": "object",
  "properties": {
    "query": {"type": "string", "minLength": 1, "maxLength": 400, "description": "The search query."},
    "count": {"type": "integer", "minimum": 1, "description": "How many results to return; capped at the server's maximum."},
    "freshness": {"type": "string", "enum": ["day", "week", "month", "year"], "description": "Only results from this period."}
  },
  "required": ["query"]
}`

// Tools lists web_search and web_fetch.
func (s *Server) Tools(_ context.Context, _ mcpgw.Principal, _ routing.McpServer) ([]mcpgw.Tool, error) {
	return []mcpgw.Tool{{
		Name:        toolWebSearch,
		Title:       "Web search",
		Description: "Search the web and return a numbered list of results with title, URL and a short snippet.",
		InputSchema: json.RawMessage(webSearchSchema),
		ReadOnly:    true,
	}, {
		Name:        toolWebFetch,
		Title:       "Web fetch",
		Description: webFetchDescription,
		InputSchema: json.RawMessage(webFetchSchema),
		// Not read-only: save_to writes into the file area, and a plain /mcp
		// caller gets no approval from the gateway, so the hint is all its
		// client goes by. A save never overwrites (not destructive), and a
		// repeated one writes again or is refused (not idempotent).
		Hints: &mcpgw.ToolHints{Destructive: false, Idempotent: false},
	}}, nil
}

// Call runs a tool. A provider failure is a tool error carrying only its code;
// any other failure (a secret that cannot be opened, a cancelled call) is
// returned as an upstream failure.
func (s *Server) Call(ctx context.Context, p mcpgw.Principal, srv routing.McpServer, tool string, args json.RawMessage) (mcpgw.Result, error) {
	switch tool {
	case toolWebSearch:
		return s.callSearch(ctx, srv, args)
	case toolWebFetch:
		return s.callFetch(ctx, p, srv, args)
	}
	return mcpgw.ToolError("unknown_tool", ""), nil
}

// settingsOf opens the secrets of srv and parses its settings.
func (s *Server) settingsOf(srv routing.McpServer) (mcpconf.WebSearchSettings, error) {
	raw := srv.Settings
	if s.opts.Open != nil {
		var err error
		if raw, err = mcpconf.OpenSecrets(srv.Kind, raw, s.opts.Open); err != nil {
			return mcpconf.WebSearchSettings{}, err
		}
	}
	v, err := mcpconf.ParseSettings(mcpconf.KindWebSearch, raw)
	if err != nil {
		return mcpconf.WebSearchSettings{}, err
	}
	set, ok := v.(mcpconf.WebSearchSettings)
	if !ok {
		return mcpconf.WebSearchSettings{}, mcpconf.ErrSettingsInvalid
	}
	return set, nil
}

// providerCode is the tool error code of a provider failure.
func providerCode(err error) (string, bool) {
	for _, e := range []error{ErrProviderUnavailable, ErrProviderAuthFailed, ErrProviderRateLimited, ErrProviderBlocked} {
		if errors.Is(err, e) {
			return e.Error(), true
		}
	}
	return "", false
}

// ErrorCode is the provider error code of err, "provider_unavailable" for any
// error that is not one of the provider errors.
func ErrorCode(err error) string {
	if code, ok := providerCode(err); ok {
		return code
	}
	return ErrProviderUnavailable.Error()
}
