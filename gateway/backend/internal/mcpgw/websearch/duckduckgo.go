// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package websearch

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"golang.org/x/net/html"
)

// duckDuckGo reads the result list of DuckDuckGo's HTML endpoint. It sends a
// fixed, honest User-Agent, keeps no cookies and never tries to get past a
// challenge page.
type duckDuckGo struct {
	client    *http.Client
	endpoint  string
	userAgent string
	gate      *ddgGate
}

func (d *duckDuckGo) Search(ctx context.Context, q Query) ([]Hit, error) {
	if err := d.gate.wait(ctx); err != nil {
		return nil, err
	}
	u, err := url.Parse(d.endpoint)
	if err != nil {
		return nil, ErrProviderUnavailable
	}
	vals := url.Values{}
	vals.Set("q", q.Text)
	if df := freshnessParam(q.Freshness, "d", "w", "m", "y"); df != "" {
		vals.Set("df", df)
	}
	u.RawQuery = vals.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, ErrProviderUnavailable
	}
	req.Header.Set("User-Agent", d.userAgent)
	req.Header.Set("Accept", "text/html")
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, ErrProviderUnavailable
	}
	defer func() { _ = resp.Body.Close() }()
	// DuckDuckGo answers a bot challenge with 202, a refusal with 403 or 429.
	switch resp.StatusCode {
	case http.StatusAccepted, http.StatusForbidden, http.StatusTooManyRequests:
		d.gate.blocked()
		return nil, ErrProviderBlocked
	case http.StatusOK:
	default:
		return nil, ErrProviderUnavailable
	}
	page, err := io.ReadAll(io.LimitReader(resp.Body, maxProviderBody))
	if err != nil {
		return nil, ErrProviderUnavailable
	}
	hits, err := parseDuckDuckGo(page, u)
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
