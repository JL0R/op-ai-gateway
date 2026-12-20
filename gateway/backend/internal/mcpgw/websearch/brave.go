// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package websearch

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
)

type brave struct {
	client   *http.Client
	endpoint string
	key      string
}

func (b *brave) Search(ctx context.Context, q Query) ([]Hit, error) {
	u, err := url.Parse(b.endpoint)
	if err != nil {
		return nil, ErrProviderUnavailable
	}
	vals := url.Values{}
	vals.Set("q", q.Text)
	if q.Count > 0 {
		vals.Set("count", strconv.Itoa(min(q.Count, 20)))
	}
	if f := freshnessParam(q.Freshness, "pd", "pw", "pm", "py"); f != "" {
		vals.Set("freshness", f)
	}
	u.RawQuery = vals.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, ErrProviderUnavailable
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Subscription-Token", b.key)
	body, err := do(b.client, req, false)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Web struct {
			Results []struct {
				Title       string `json:"title"`
				URL         string `json:"url"`
				Description string `json:"description"`
				Age         string `json:"age"`
				PageAge     string `json:"page_age"`
			} `json:"results"`
		} `json:"web"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return nil, ErrProviderUnavailable
	}
	hits := make([]Hit, 0, len(doc.Web.Results))
	for _, r := range doc.Web.Results {
		if r.URL == "" {
			continue
		}
		age := r.Age
		if age == "" {
			age = r.PageAge
		}
		hits = append(hits, Hit{Title: plainText(r.Title), URL: r.URL, Snippet: plainText(r.Description), PageAge: age})
	}
	return hits, nil
}
