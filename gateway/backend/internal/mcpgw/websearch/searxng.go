// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package websearch

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
)

type searxng struct {
	client     *http.Client
	base       *url.URL
	authHeader string
}

func (s *searxng) Search(ctx context.Context, q Query) ([]Hit, error) {
	u := *s.base
	u.Path = strings.TrimRight(u.Path, "/") + "/search"
	u.RawPath = ""
	vals := url.Values{}
	vals.Set("q", q.Text)
	vals.Set("format", "json")
	if tr := freshnessParam(q.Freshness, "day", "week", "month", "year"); tr != "" {
		vals.Set("time_range", tr)
	}
	u.RawQuery = vals.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, ErrProviderUnavailable
	}
	req.Header.Set("Accept", "application/json")
	if s.authHeader != "" {
		req.Header.Set("Authorization", s.authHeader)
	}
	body, err := do(s.client, req, true)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Results []struct {
			Title         string `json:"title"`
			URL           string `json:"url"`
			Content       string `json:"content"`
			PublishedDate string `json:"publishedDate"`
		} `json:"results"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return nil, ErrProviderUnavailable
	}
	hits := make([]Hit, 0, len(doc.Results))
	for _, r := range doc.Results {
		if r.URL == "" {
			continue
		}
		hits = append(hits, Hit{Title: plainText(r.Title), URL: r.URL, Snippet: plainText(r.Content), PageAge: r.PublishedDate})
		if q.Count > 0 && len(hits) >= q.Count {
			break
		}
	}
	return hits, nil
}
