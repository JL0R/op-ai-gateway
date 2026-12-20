// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package websearch is the built-in web search MCP server: the web_search
// tool over a SearXNG, Brave or DuckDuckGo provider, with the instance's
// domain filter applied to every result. It implements mcpgw.Builtin and does
// not import the MCP SDK.
package websearch

import (
	"context"
	"errors"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"op-ai-gateway/internal/mcpconf"
	"regexp"
	"strings"
	"time"
)

// Query is one provider search. Count is the number of hits asked for and
// Freshness is "", "day", "week", "month" or "year".
type Query struct {
	Text      string
	Count     int
	Freshness string
}

// Hit is one search result.
type Hit struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet"`
	PageAge string `json:"page_age,omitempty"`
}

// Provider is a search backend.
type Provider interface {
	Search(ctx context.Context, q Query) ([]Hit, error)
}

// The provider failures; each text is the tool error code. None carries a
// provider body.
var (
	ErrProviderUnavailable = errors.New("provider_unavailable")
	ErrProviderAuthFailed  = errors.New("provider_auth_failed")
	ErrProviderRateLimited = errors.New("provider_rate_limited")
	ErrProviderBlocked     = errors.New("provider_blocked")
)

const (
	// ProviderTimeout bounds one provider request.
	ProviderTimeout = 15 * time.Second
	// maxProviderBody caps what is read of a provider answer.
	maxProviderBody = 4 << 20
	// DefaultVersion stands in for the gateway version (the gateway carries no
	// build version yet): in the User-Agent of web_fetch,
	// and in the MCP server and client info the gateway reports.
	DefaultVersion = "dev"
)

// endpoints are the fixed production URLs of the keyed or keyless public
// providers; tests point them at a local server.
type endpoints struct {
	brave string
	// ddg is DuckDuckGo's HTML-only result page (the fallback path).
	ddg string
	// ddgMain is DuckDuckGo's regular result page (the primary path).
	ddgMain string
	// ddgScripts is the only origin a DuckDuckGo results script is fetched
	// from.
	ddgScripts string
}

var productionEndpoints = endpoints{
	brave:      "https://api.search.brave.com/res/v1/web/search",
	ddg:        "https://html.duckduckgo.com/html/",
	ddgMain:    "https://duckduckgo.com/",
	ddgScripts: "https://links.duckduckgo.com",
}

// freshnessParam maps the tool's freshness to a provider's value; "" for none.
func freshnessParam(freshness string, day, week, month, year string) string {
	switch freshness {
	case "day":
		return day
	case "week":
		return week
	case "month":
		return month
	case "year":
		return year
	}
	return ""
}

// providerClient returns a copy of c that keeps no cookies and follows a
// redirect only within the host it was sent to and never from https to http,
// so a request header (the Brave key, a SearXNG auth header) never leaves for
// another host and is never resent in clear after an https request. A nil c gets the
// default 15 s client.
func providerClient(c *http.Client) *http.Client {
	var out http.Client
	if c != nil {
		out = *c
	}
	if out.Timeout == 0 {
		out.Timeout = ProviderTimeout
	}
	out.Jar = nil
	out.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		downgrade := via[0].URL.Scheme == "https" && req.URL.Scheme != "https"
		if len(via) >= 3 || req.URL.Host != via[0].URL.Host || downgrade {
			return http.ErrUseLastResponse
		}
		return nil
	}
	return &out
}

// do sends req and returns the (capped) body of a 2xx answer. Any other status
// is mapped to a provider error; nothing of the body is kept for it.
//
// A 401 or 403 is provider_auth_failed, except where forbiddenIsOther is set (a
// SearXNG answers 403 when its JSON output is disabled): then a 403 is
// provider_unavailable.
func do(client *http.Client, req *http.Request, forbiddenIsOther bool) ([]byte, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, ErrProviderUnavailable
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
	case resp.StatusCode == http.StatusForbidden && forbiddenIsOther:
		slog.Warn("mcp web search: the provider answered 403; for SearXNG this usually means its JSON output format is disabled")
		return nil, ErrProviderUnavailable
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, ErrProviderAuthFailed
	case resp.StatusCode == http.StatusTooManyRequests:
		return nil, ErrProviderRateLimited
	default:
		return nil, ErrProviderUnavailable
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProviderBody))
	if err != nil {
		return nil, ErrProviderUnavailable
	}
	return body, nil
}

var tagPattern = regexp.MustCompile(`<[^>]*>`)

// plainText strips markup a provider put in a title or snippet and collapses
// whitespace.
func plainText(s string) string {
	s = html.UnescapeString(tagPattern.ReplaceAllString(s, ""))
	return strings.Join(strings.Fields(s), " ")
}

// newProvider builds the provider the settings name.
func newProvider(client *http.Client, set mcpconf.WebSearchSettings, ep endpoints, gate *ddgGate) (Provider, error) {
	c := providerClient(client)
	switch set.Provider {
	case mcpconf.ProviderSearxng:
		base, err := url.Parse(set.SearxngURL)
		if err != nil || base.Host == "" {
			return nil, ErrProviderUnavailable
		}
		return &searxng{client: c, base: base, authHeader: set.SearxngAuthHeader}, nil
	case mcpconf.ProviderBrave:
		return &brave{client: c, endpoint: ep.brave, key: set.BraveAPIKey}, nil
	case mcpconf.ProviderDuckDuckGo:
		origin, err := url.Parse(ep.ddgScripts)
		if err != nil || origin.Host == "" {
			return nil, ErrProviderUnavailable
		}
		return &duckDuckGo{
			client: c, mainEndpoint: ep.ddgMain, scriptOrigin: origin, htmlEndpoint: ep.ddg, gate: gate,
			scriptPattern: scriptURLPattern(origin),
			searchBudget:  ddgSearchBudget, primaryBudget: ddgPrimaryBudget,
		}, nil
	}
	return nil, ErrProviderUnavailable
}

// UserAgent is the fixed User-Agent web_fetch sends.
func UserAgent(version string) string { return "op-ai-gateway-web-fetch/" + version }

// Test runs one search against the provider of set, with the settings as given
// (opened secrets, the unsaved form values merged in). It checks reachability
// and credentials: a provider that answers with no hit passes. The error is a
// provider error.
func Test(ctx context.Context, client *http.Client, set mcpconf.WebSearchSettings) error {
	p, err := newProvider(client, set, productionEndpoints, defaultGate)
	if err != nil {
		return err
	}
	_, err = p.Search(ctx, Query{Text: "open source software", Count: 1})
	return err
}
