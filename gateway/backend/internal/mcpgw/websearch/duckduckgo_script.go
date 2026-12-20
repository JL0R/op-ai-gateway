// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package websearch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/net/html"
)

// The primary DuckDuckGo path, modelled on open-websearch: load the regular
// result page with browser request headers, take the preloaded results script
// (links.duckduckgo.com/d.js) it names, and read the hits from that script's
// JSONP payload, page by page.

const (
	// ddgBrowserUA is the browser User-Agent of the primary path.
	ddgBrowserUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/112.0.0.0 Safari/537.36"
	// ddgSecCHUA is the client hint that goes with ddgBrowserUA.
	ddgSecCHUA = `"Chromium";v="112", "Google Chrome";v="112", "Not:A-Brand";v="99"`
	// ddgAcceptLanguage asks for English results.
	ddgAcceptLanguage = "en-US,en;q=0.9"
	// ddgMaxScriptPages bounds the results-script requests of one search.
	ddgMaxScriptPages = 2
)

// errNoScript means the primary path found nothing usable; the HTML endpoint
// is tried next.
var errNoScript = errors.New("duckduckgo: no results script")

// ddgPayloadStart marks where the results array of the JSONP answer
// begins; the array itself is read by a JSON decoder, so a "]);" inside
// a string cannot cut it short.
var ddgPayloadStart = regexp.MustCompile(`DDG\.pageLayout\.load\('d',\s*`)

// ddgItem is one entry of the results script's payload. An entry with n set is
// the "next page" marker, not a hit.
type ddgItem struct {
	Title    string `json:"t"`
	URL      string `json:"u"`
	Abstract string `json:"a"`
	Next     string `json:"n"`
}

// searchScript runs the primary path. Any failure is reported, and the caller
// falls back to the HTML endpoint; errNoScript means the page named no
// trusted results script.
func (d *duckDuckGo) searchScript(ctx context.Context, q Query, df string) ([]Hit, error) {
	page, err := d.loadResultPage(ctx, q.Text, df)
	if err != nil {
		return nil, err
	}
	script, ok := findResultsScript(page, d.scriptOrigin, d.scriptPattern)
	if !ok {
		return nil, errNoScript
	}
	return d.readScriptPages(ctx, script, q.Count)
}

// loadResultPage fetches the regular result page with browser headers.
func (d *duckDuckGo) loadResultPage(ctx context.Context, query, df string) ([]byte, error) {
	u, err := url.Parse(d.mainEndpoint)
	if err != nil {
		return nil, ErrProviderUnavailable
	}
	vals := url.Values{}
	vals.Set("q", query)
	vals.Set("t", "h_")
	vals.Set("ia", "web")
	if df != "" {
		vals.Set("df", df)
	}
	u.RawQuery = vals.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, ErrProviderUnavailable
	}
	setBrowserHeaders(req, "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7")
	req.Header.Set("Upgrade-Insecure-Requests", "1")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Sec-Fetch-User", "?1")
	req.Header.Set("Sec-Fetch-Dest", "document")
	return d.fetchOK(req)
}

// setBrowserHeaders sets the request headers both primary-path requests share.
// Accept-Encoding is left to the transport, which then decodes gzip itself.
func setBrowserHeaders(req *http.Request, accept string) {
	req.Header.Set("User-Agent", ddgBrowserUA)
	req.Header.Set("Accept", accept)
	req.Header.Set("Accept-Language", ddgAcceptLanguage)
	req.Header.Set("Sec-Ch-Ua", ddgSecCHUA)
	req.Header.Set("Sec-Ch-Ua-Mobile", "?0")
	req.Header.Set("Sec-Ch-Ua-Platform", `"Windows"`)
	req.Header.Set("Referer", "https://duckduckgo.com/")
}

// fetchOK sends req and returns the capped body of a 200 answer; anything else
// is an error (a challenge answer is ErrProviderBlocked).
func (d *duckDuckGo) fetchOK(req *http.Request) ([]byte, error) {
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, ErrProviderUnavailable
	}
	defer func() { _ = resp.Body.Close() }()
	if err := ddgStatusError(resp.StatusCode); err != nil {
		return nil, err
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProviderBody))
	if err != nil {
		return nil, ErrProviderUnavailable
	}
	return body, nil
}

// ddgStatusError maps a DuckDuckGo status: 200 is fine, a bot challenge (202)
// or a refusal (403, 429) is ErrProviderBlocked, anything else
// ErrProviderUnavailable.
func ddgStatusError(status int) error {
	switch status {
	case http.StatusOK:
		return nil
	case http.StatusAccepted, http.StatusForbidden, http.StatusTooManyRequests:
		return ErrProviderBlocked
	}
	return ErrProviderUnavailable
}

// scriptURLPattern matches a results-script URL on origin in raw markup.
func scriptURLPattern(origin *url.URL) *regexp.Regexp {
	return regexp.MustCompile(regexp.QuoteMeta(origin.Scheme+"://"+origin.Host) + `/d\.js\?[^"'\s<>]+`)
}

// findResultsScript returns the results-script URL a result page names: a
// preload link, else the deep_preload_script element, else a URL in the raw
// markup that pattern matches. Only a URL on the trusted origin with the path
// /d.js counts, so the page can never send the gateway elsewhere.
func findResultsScript(page []byte, origin *url.URL, pattern *regexp.Regexp) (*url.URL, bool) {
	doc, err := html.Parse(bytes.NewReader(page))
	if err != nil {
		return nil, false
	}
	var preloads, deep []string
	walk(doc, func(n *html.Node) bool {
		if n.Type != html.ElementNode {
			return true
		}
		if n.Data == "link" && attr(n, "rel") == "preload" {
			preloads = append(preloads, attr(n, "href"))
		}
		if attr(n, "id") == "deep_preload_script" {
			deep = append(deep, attr(n, "src"))
		}
		return true
	})
	candidates := make([]string, 0, len(preloads)+len(deep))
	candidates = append(candidates, preloads...)
	candidates = append(candidates, deep...)
	// The parser has decoded the attributes already; a URL found in the raw
	// markup still carries its entities.
	for _, raw := range pattern.FindAllString(string(page), -1) {
		candidates = append(candidates, html.UnescapeString(raw))
	}
	for _, c := range candidates {
		if u, ok := trustedScriptURL(strings.TrimSpace(c), origin); ok {
			return u, true
		}
	}
	return nil, false
}

// trustedScriptURL accepts raw only as an absolute URL on origin (same scheme,
// host and port, no userinfo) with the path /d.js.
func trustedScriptURL(raw string, origin *url.URL) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || origin == nil {
		return nil, false
	}
	if u.Scheme != origin.Scheme || u.User != nil || u.Path != "/d.js" {
		return nil, false
	}
	if u.Hostname() != origin.Hostname() || effectivePort(u) != effectivePort(origin) {
		return nil, false
	}
	return u, true
}

// effectivePort is the URL's port, or the scheme's default.
func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

// readScriptPages reads up to ddgMaxScriptPages pages of the results script,
// moving the offset (s) on by the entries of each page (hit or not, as
// DuckDuckGo counts them), until want hits are in hand or a page brings no
// entry.
func (d *duckDuckGo) readScriptPages(ctx context.Context, script *url.URL, want int) ([]Hit, error) {
	var hits []Hit
	offset := 0
	for page := 0; page < ddgMaxScriptPages; page++ {
		got, entries, err := d.readScriptPage(ctx, script, offset)
		if err != nil {
			if len(hits) > 0 {
				break
			}
			return nil, err
		}
		if entries == 0 {
			break
		}
		hits = append(hits, got...)
		offset += entries
		if want > 0 && len(hits) >= want {
			break
		}
	}
	return hits, nil
}

// readScriptPage fetches one page of the results script at offset and
// returns its hits and its number of entries.
func (d *duckDuckGo) readScriptPage(ctx context.Context, script *url.URL, offset int) ([]Hit, int, error) {
	u := *script
	vals := u.Query()
	vals.Set("s", strconv.Itoa(offset))
	u.RawQuery = vals.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, 0, ErrProviderUnavailable
	}
	setBrowserHeaders(req, "*/*")
	req.Header.Set("Sec-Fetch-Site", "same-site")
	req.Header.Set("Sec-Fetch-Mode", "no-cors")
	req.Header.Set("Sec-Fetch-Dest", "script")
	body, err := d.fetchOK(req)
	if err != nil {
		return nil, 0, err
	}
	return parseResultsScript(body)
}

// parseResultsScript reads a results-script answer: its hits and its number of
// entries (the "next page" marker not counted). A body without the JSONP
// payload is ErrProviderUnavailable; an entry without a title or without an
// absolute http(s) URL is no hit. Markup in titles and abstracts is stripped.
func parseResultsScript(body []byte) ([]Hit, int, error) {
	loc := ddgPayloadStart.FindIndex(body)
	if loc == nil {
		return nil, 0, ErrProviderUnavailable
	}
	var items []ddgItem
	if err := json.NewDecoder(bytes.NewReader(body[loc[1]:])).Decode(&items); err != nil {
		return nil, 0, ErrProviderUnavailable
	}
	hits := make([]Hit, 0, len(items))
	entries := 0
	for _, it := range items {
		if it.Next != "" {
			continue
		}
		entries++
		if h, ok := scriptHit(it); ok {
			hits = append(hits, h)
		}
	}
	return hits, entries, nil
}

func scriptHit(it ddgItem) (Hit, bool) {
	title := plainText(it.Title)
	u, err := url.Parse(it.URL)
	if title == "" || err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return Hit{}, false
	}
	return Hit{Title: title, URL: u.String(), Snippet: plainText(it.Abstract)}, true
}
