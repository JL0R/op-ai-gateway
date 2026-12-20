// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package websearch

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/routing"
	"strings"
	"unicode/utf8"
)

// MaxQueryChars is the longest web_search query in characters; hosted search
// tells a too-long query apart from other invalid arguments with it.
const MaxQueryChars = 400

const (
	maxAsked       = 20
	maxSiteDomains = 10
	snippetChars   = 300
	codeInvalidArg = "invalid_arguments"
)

func validFreshness(f string) bool {
	switch f {
	case "", "day", "week", "month", "year":
		return true
	}
	return false
}

func (s *Server) callSearch(ctx context.Context, srv routing.McpServer, raw json.RawMessage) (mcpgw.Result, error) {
	var a struct {
		Query     string `json:"query"`
		Count     *int   `json:"count"`
		Freshness string `json:"freshness"`
	}
	if len(raw) > 0 && json.Unmarshal(raw, &a) != nil {
		return mcpgw.ToolError(codeInvalidArg, "the arguments are malformed"), nil
	}
	if n := utf8.RuneCountInString(a.Query); n < 1 || n > MaxQueryChars {
		return mcpgw.ToolError(codeInvalidArg, "query must be 1 to 400 characters"), nil
	}
	if !validFreshness(a.Freshness) {
		return mcpgw.ToolError(codeInvalidArg, "freshness must be day, week, month or year"), nil
	}
	count := 0
	if a.Count != nil {
		if *a.Count < 1 {
			return mcpgw.ToolError(codeInvalidArg, "count must be at least 1"), nil
		}
		count = *a.Count
	}
	hits, err := s.Search(ctx, srv, a.Query, count, a.Freshness, mcpconf.ExtraFilters(ctx)...)
	if code, ok := providerCode(err); ok {
		slog.WarnContext(ctx, "mcp web search: provider failed", "server", srv.Slug, "code", code)
		return mcpgw.ToolError(code, ""), nil
	}
	if err != nil {
		return mcpgw.Result{}, err
	}
	res := mcpgw.Result{Content: []mcpgw.Content{{Type: "text", Text: FormatHits(hits)}}, Structured: hits}
	return res, nil
}

// Search runs a search for srv: the provider is asked for up to twice count
// hits (at most 20), the query is narrowed with site: operators in allowlist
// mode, and the hits are always filtered by the instance's filter and by every
// extra filter. At most count hits come back; a count of zero or beyond the
// instance's max_results means max_results. freshness is "", "day", "week",
// "month" or "year". The error is a provider error (ErrProvider*) or a
// settings, secret or context error.
func (s *Server) Search(ctx context.Context, srv routing.McpServer, query string, count int, freshness string, extra ...mcpconf.Filter) ([]Hit, error) {
	set, err := s.settingsOf(srv)
	if err != nil {
		return nil, err
	}
	if count < 1 || count > set.MaxResults {
		count = set.MaxResults
	}
	filter := set.Filter()
	filters := append([]mcpconf.Filter{filter}, extra...)
	if filter.Mode == mcpconf.FilterAllowlist && len(filter.Domains) == 0 {
		return []Hit{}, nil // an empty allowlist reaches nothing
	}
	p, err := newProvider(s.opts.ProviderClient, set, s.ep, s.opts.Version, s.gate)
	if err != nil {
		return nil, err
	}
	q := Query{Text: query, Count: min(count*2, maxAsked), Freshness: freshness}
	if filter.Mode == mcpconf.FilterAllowlist && len(filter.Domains) <= maxSiteDomains {
		q.Text = narrow(query, filter.Domains)
	}
	raw, err := p.Search(ctx, q)
	if err != nil {
		return nil, err
	}
	return allowedHits(raw, count, filters), nil
}

// allowedHits is the first count hits of raw whose URL is http(s) and passes
// every filter.
func allowedHits(raw []Hit, count int, filters []mcpconf.Filter) []Hit {
	hits := make([]Hit, 0, min(len(raw), count))
	for _, h := range raw {
		if !hitAllowed(h, filters) {
			continue
		}
		hits = append(hits, h)
		if len(hits) == count {
			break
		}
	}
	return hits
}

func hitAllowed(h Hit, filters []mcpconf.Filter) bool {
	u, err := url.Parse(h.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	return mcpconf.AllowsAll(u, filters...)
}

// narrow appends " (site:a OR site:b)" to the query text.
// Only the host goes into the operator (a provider may not take a path in
// site:); the post-filter enforces the path prefix. Hosts are listed once.
func narrow(query string, domains []mcpconf.Domain) string {
	var parts []string
	seen := map[string]bool{}
	for _, d := range domains {
		if !seen[d.Host] {
			seen[d.Host] = true
			parts = append(parts, "site:"+d.Host)
		}
	}
	return query + " (" + strings.Join(parts, " OR ") + ")"
}

// FormatHits is the text of a search result: a numbered list of title, URL and
// snippet (cut to 300 characters).
func FormatHits(hits []Hit) string {
	if len(hits) == 0 {
		return "No results."
	}
	var sb strings.Builder
	for i, h := range hits {
		if i > 0 {
			sb.WriteByte('\n')
		}
		fmt.Fprintf(&sb, "%d. %s\n   %s", i+1, oneLine(h.Title), h.URL)
		if sn := oneLine(h.Snippet); sn != "" {
			sb.WriteString("\n   " + truncateRunes(sn, snippetChars))
		}
	}
	return sb.String()
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}
