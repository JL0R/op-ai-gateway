// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"net/url"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/websearch"
	"slices"
	"strconv"
	"strings"
)

const (
	// codexSearchMaxQueries and codexSearchMaxFetches bound one request's work: at
	// most five searches (the hosted loop's cap, hostedMaxSearches) and three page
	// fetches. Opens and finds share the fetch budget, both being a web_fetch.
	codexSearchMaxQueries = hostedMaxSearches
	codexSearchMaxFetches = 3
	// codexSearchMaxFindLines is how many matching lines one find returns.
	codexSearchMaxFindLines = 20
	// codexSearchFindLength is the page length find asks web_fetch for: the
	// tool's maximum max_length (50000 characters), because find reads a page
	// only to scan it, and its output stays bounded by the line limit.
	codexSearchFindLength = 50000
	// fetchTruncationMarker starts the note web_fetch appends to a page it cut.
	fetchTruncationMarker = "\n\n[content truncated"
)

// recencyFreshness maps Codex's recency (a number of days) onto web_search's
// freshness: the smallest period that covers it, or "" for no limit (unset,
// zero or negative, and anything past a year).
func recencyFreshness(days *int) string {
	if days == nil || *days <= 0 {
		return ""
	}
	switch d := *days; {
	case d <= 1:
		return "day"
	case d <= 7:
		return "week"
	case d <= 31:
		return "month"
	case d <= 366:
		return "year"
	}
	return ""
}

// runCodexGatewaySearch answers Codex's web.run with the token's hosted web
// search instance (the builtin_web_search server the hosted search loop uses,
// ADR-168): search_query goes to its web_search, open and find to its
// web_fetch. It never fails the request: no instance, a module that is off, a
// tool error or an unsupported command each become a line of the output text,
// which Codex shows its model.
//
// Pages are fetched only through the instance's web_fetch tool, never by the
// gateway itself, so the tool's guards apply to every open: only http and https
// URLs of at most 2048 characters without credentials, public addresses only
// (loopback, private and link-local destinations are refused, redirects
// included, at most five of them), the instance's domain filter, HTML, text,
// Markdown and JSON only, a download size limit and a 20 s timeout. Its text is
// bounded too: web_fetch returns 10000 characters by default (the hosted loop's
// open_page takes the same default) and says how to continue past that.
//
// A request runs at most codexSearchMaxQueries searches and
// codexSearchMaxFetches page fetches; the output names what was skipped. Every
// call is recorded under endpoint codex_alpha_search like the hosted loop's.
func (s *Server) runCodexGatewaySearch(ctx context.Context, token auth.Token, req codexSearchRequest) codexSearchResponse {
	resp := codexSearchResponse{Results: []codexSearchResult{}}
	server, _, ok := s.hostedSearchServer(ctx, token)
	if !ok {
		resp.Output = codexSearchNotSetUpText
		return resp
	}
	run := codexGatewayRun{s: s, ctx: ctx, p: mcpgw.Principal{Token: token}, serverID: server.ID}
	var out []string
	for i, q := range req.Commands.SearchQuery {
		if i == codexSearchMaxQueries {
			out = append(out, "Only the first "+strconv.Itoa(codexSearchMaxQueries)+" searches of this request were run.")
			break
		}
		block, results := run.search(q)
		out = append(out, block)
		resp.Results = append(resp.Results, results...)
	}
	fetches := 0
	skipped := false
	for _, o := range req.Commands.Open {
		if fetches == codexSearchMaxFetches {
			skipped = true
			break
		}
		fetches++
		out = append(out, run.open(o))
	}
	for _, f := range req.Commands.Find {
		if fetches == codexSearchMaxFetches {
			skipped = true
			break
		}
		fetches++
		out = append(out, run.find(f))
	}
	if skipped {
		out = append(out, "Only the first "+strconv.Itoa(codexSearchMaxFetches)+" page fetches of this request were run.")
	}
	for _, name := range sortedCommandNames(req.Commands.Other) {
		out = append(out, name+" is not supported by this gateway's web search.")
	}
	resp.Output = strings.Join(out, "\n\n")
	if resp.Output == "" {
		resp.Output = "The web search request contained no command."
	}
	return resp
}

// codexGatewayRun is one request's calls on the instance.
type codexGatewayRun struct {
	s        *Server
	ctx      context.Context
	p        mcpgw.Principal
	serverID string
}

// call runs tool on the instance, recorded under codex_alpha_search, with
// extra narrowing the instance's filter. text is the tool's text; failure is
// non-empty when the call did not succeed (the tool's code and detail, or
// upstream_error when the call could not be made).
func (r codexGatewayRun) call(tool string, args any, extra ...mcpconf.Filter) (res mcpgw.Result, text, failure string) {
	raw, err := json.Marshal(args)
	if err != nil {
		return res, "", "invalid_argument"
	}
	res, err = r.s.mcp.CallServerTool(mcpconf.WithExtraFilters(r.ctx, extra...), r.p, mcpgw.EndpointCodexSearch, r.serverID, tool, raw)
	if err != nil {
		return res, "", "upstream_error"
	}
	var texts []string
	for _, c := range res.Content {
		if c.Type == "text" && c.Text != "" {
			texts = append(texts, c.Text)
		}
	}
	text = strings.Join(texts, "\n")
	if res.IsError {
		failure = text
		if failure == "" {
			failure = res.ErrorCode
		}
	}
	return res, text, failure
}

func (r codexGatewayRun) search(q codexSearchQuery) (string, []codexSearchResult) {
	head := "Search: " + q.Q
	var extra []mcpconf.Filter
	if len(q.Domains) > 0 {
		extra = append(extra, mcpconf.Filter{Mode: mcpconf.FilterAllowlist, Domains: hostedDomains(q.Domains)})
	}
	args := map[string]string{"query": q.Q}
	if f := recencyFreshness(q.Recency); f != "" {
		args["freshness"] = f
	}
	res, _, failure := r.call("web_search", args, extra...)
	if failure != "" {
		return head + "\nSearch failed: " + failure, nil
	}
	hits, _ := res.Structured.([]websearch.Hit)
	if len(hits) == 0 {
		return head + "\nNo results.", nil
	}
	lines := []string{head}
	results := make([]codexSearchResult, 0, len(hits))
	for i, h := range hits {
		lines = append(lines, strconv.Itoa(i+1)+". "+h.Title+" ("+h.URL+")")
		if h.Snippet != "" {
			lines = append(lines, "   "+h.Snippet)
		}
		domain := ""
		if u, err := url.Parse(h.URL); err == nil {
			domain = u.Hostname()
		}
		results = append(results, codexSearchResult{Type: "text_result", Domain: domain, RefID: h.URL, Title: h.Title, URL: h.URL, Snippet: h.Snippet})
	}
	return strings.Join(lines, "\n"), results
}

// open fetches the page ref_id names. Ref ids on this path are the result URLs
// themselves, so a ref_id that is no URL is the tool's invalid_url error.
func (r codexGatewayRun) open(o codexSearchOpen) string {
	head := "Page: " + o.RefID
	_, text, failure := r.call("web_fetch", map[string]string{"url": o.RefID})
	if failure != "" {
		return head + "\nOpening the page failed: " + failure
	}
	return head + "\n" + text
}

// find lists the lines of the page that contain the pattern, case-insensitively.
func (r codexGatewayRun) find(f codexSearchFind) string {
	head := "Find: " + f.Pattern + " in " + f.RefID
	_, text, failure := r.call("web_fetch", map[string]any{"url": f.RefID, "max_length": codexSearchFindLength})
	if failure != "" {
		return head + "\nOpening the page failed: " + failure
	}
	// A page the tool cut is searched only as far as it goes, and the answer
	// says so; the tool's continuation note is not a page line.
	note := ""
	if i := strings.Index(text, fetchTruncationMarker); i >= 0 {
		text = text[:i]
		note = "\nOnly the first " + strconv.Itoa(codexSearchFindLength) + " characters of the page were searched."
	}
	// web_fetch states the URL and title above the page; they are not page lines.
	if _, body, ok := strings.Cut(text, "\n\n"); ok {
		text = body
	}
	needle := strings.ToLower(f.Pattern)
	var lines []string
	for _, line := range strings.Split(text, "\n") {
		if needle != "" && strings.Contains(strings.ToLower(line), needle) {
			lines = append(lines, line)
			if len(lines) == codexSearchMaxFindLines {
				break
			}
		}
	}
	if len(lines) == 0 {
		return head + "\nNo matches." + note
	}
	return head + "\n" + strings.Join(lines, "\n") + note
}

func sortedCommandNames(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
