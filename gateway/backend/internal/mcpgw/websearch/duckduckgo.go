// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package websearch

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"golang.org/x/net/html"
)

// duckDuckGo searches DuckDuckGo the way open-websearch does: first the
// results script of the regular result page, requested with browser headers
// (duckduckgo_script.go); when that yields nothing, the HTML-only result page by
// form POST. It keeps no cookies and never solves a challenge.
type duckDuckGo struct {
	client       *http.Client
	mainEndpoint string   // the regular result page
	scriptOrigin *url.URL // the only origin a results script is fetched from
	htmlEndpoint string   // the HTML-only result page (fallback)
	gate         *ddgGate
	// scriptPattern finds a results-script URL on scriptOrigin in raw markup.
	scriptPattern *regexp.Regexp
	// searchBudget bounds a whole search after its throttle slot, and
	// primaryBudget the primary path within it, so the fallback keeps time.
	searchBudget, primaryBudget time.Duration
}

const (
	// ddgHTMLUserAgent is the User-Agent of the HTML fallback, as
	// open-websearch sends it.
	ddgHTMLUserAgent = "Apifox/1.0.0 (https://apifox.com)"
	// ddgSearchBudget and ddgPrimaryBudget are the production budgets: a
	// search takes no longer than one provider request did before.
	ddgSearchBudget  = ProviderTimeout
	ddgPrimaryBudget = ProviderTimeout / 2
)

func (d *duckDuckGo) Search(ctx context.Context, q Query) ([]Hit, error) {
	if err := d.gate.wait(ctx); err != nil {
		return nil, err
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, d.searchBudget)
	defer cancel()
	df := freshnessParam(q.Freshness, "d", "w", "m", "y")
	hits, err := d.searchPrimary(ctx, q, df)
	if cerr := parent.Err(); cerr != nil {
		// The caller went away: no fallback, and no provider failure.
		return nil, cerr
	}
	if err != nil || len(hits) == 0 {
		var fallbackErr error
		hits, fallbackErr = d.searchHTML(ctx, q, df)
		err = ddgOutcome(err, fallbackErr)
	}
	if errors.Is(err, ErrProviderBlocked) {
		d.gate.blocked()
	}
	if err != nil {
		return nil, err
	}
	if q.Count > 0 && len(hits) > q.Count {
		hits = hits[:q.Count]
	}
	return hits, nil
}

// searchPrimary runs the primary path within its share of the budget.
func (d *duckDuckGo) searchPrimary(ctx context.Context, q Query, df string) ([]Hit, error) {
	ctx, cancel := context.WithTimeout(ctx, d.primaryBudget)
	defer cancel()
	return d.searchScript(ctx, q, df)
}

// ddgOutcome is the error of a search that needed the fallback: the
// fallback's, except that a block on the primary path stands when the
// fallback failed too, so the back-off starts.
func ddgOutcome(primary, fallback error) error {
	if fallback != nil && errors.Is(primary, ErrProviderBlocked) {
		return ErrProviderBlocked
	}
	return fallback
}

// searchHTML posts the query to the HTML-only result page, as its own search
// form does, and parses the result list.
func (d *duckDuckGo) searchHTML(ctx context.Context, q Query, df string) ([]Hit, error) {
	u, err := url.Parse(d.htmlEndpoint)
	if err != nil {
		return nil, ErrProviderUnavailable
	}
	form := url.Values{}
	form.Set("q", q.Text)
	if df != "" {
		form.Set("df", df)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return nil, ErrProviderUnavailable
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", ddgHTMLUserAgent)
	req.Header.Set("Accept", "*/*")
	page, err := d.fetchOK(req)
	if err != nil {
		return nil, err
	}
	return parseDuckDuckGo(page, u)
}

// parseDuckDuckGo extracts the hits of a result page. A challenge page is
// ErrProviderBlocked; a page without a result container is
// ErrProviderUnavailable (a layout change must stay visible, never read as "no
// results"); a container without results is an empty list.
func parseDuckDuckGo(page []byte, base *url.URL) ([]Hit, error) {
	doc, err := html.Parse(bytes.NewReader(page))
	if err != nil {
		return nil, ErrProviderUnavailable
	}
	if isChallenge(doc) {
		return nil, ErrProviderBlocked
	}
	var container *html.Node
	walk(doc, func(n *html.Node) bool {
		if container != nil {
			return false
		}
		if n.Type == html.ElementNode && (attr(n, "id") == "links" || hasClass(n, "results")) {
			container = n
			return false
		}
		return true
	})
	if container == nil {
		return nil, ErrProviderUnavailable
	}
	var hits []Hit
	walk(container, func(n *html.Node) bool {
		if n.Type != html.ElementNode || !hasClass(n, "result") || hasClass(n, "result--ad") {
			return true
		}
		if h, ok := duckHit(n, base); ok {
			hits = append(hits, h)
		}
		return false
	})
	return hits, nil
}

// isChallenge recognises DuckDuckGo's bot challenge ("anomaly") page.
func isChallenge(doc *html.Node) bool {
	found := false
	walk(doc, func(n *html.Node) bool {
		if n.Type == html.ElementNode {
			for _, c := range strings.Fields(attr(n, "class")) {
				if strings.HasPrefix(c, "anomaly-modal") {
					found = true
				}
			}
			if attr(n, "id") == "challenge-form" {
				found = true
			}
		}
		return !found
	})
	return found
}

func duckHit(n *html.Node, base *url.URL) (Hit, bool) {
	var title, snippet *html.Node
	walk(n, func(c *html.Node) bool {
		if c.Type != html.ElementNode {
			return true
		}
		if c.Data == "a" && hasClass(c, "result__a") && title == nil {
			title = c
		}
		if hasClass(c, "result__snippet") && snippet == nil {
			snippet = c
		}
		return true
	})
	if title == nil {
		return Hit{}, false
	}
	link, ok := resolveDuckLink(attr(title, "href"), base)
	if !ok {
		return Hit{}, false
	}
	h := Hit{Title: text(title), URL: link}
	if snippet != nil {
		h.Snippet = text(snippet)
	}
	return h, true
}

// resolveDuckLink unwraps DuckDuckGo's redirect (//duckduckgo.com/l/?uddg=...)
// to the target and keeps only absolute http(s) URLs.
func resolveDuckLink(href string, base *url.URL) (string, bool) {
	u, err := base.Parse(strings.TrimSpace(href))
	if err != nil {
		return "", false
	}
	if target := u.Query().Get("uddg"); target != "" && (u.Hostname() == "duckduckgo.com" || strings.HasSuffix(u.Hostname(), ".duckduckgo.com")) && strings.HasPrefix(u.Path, "/l/") {
		u, err = url.Parse(target)
		if err != nil {
			return "", false
		}
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", false
	}
	return u.String(), true
}

// walk visits n and its descendants in document order; a false from fn skips
// the node's children, and ends nothing else.
func walk(n *html.Node, fn func(*html.Node) bool) {
	if !fn(n) {
		return
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		walk(c, fn)
	}
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func hasClass(n *html.Node, class string) bool {
	for _, c := range strings.Fields(attr(n, "class")) {
		if c == class {
			return true
		}
	}
	return false
}

func text(n *html.Node) string {
	var sb strings.Builder
	walk(n, func(c *html.Node) bool {
		if c.Type == html.TextNode {
			sb.WriteString(c.Data)
		}
		return true
	})
	return strings.Join(strings.Fields(sb.String()), " ")
}
