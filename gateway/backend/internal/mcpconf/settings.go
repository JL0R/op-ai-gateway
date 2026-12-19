// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpconf

import (
	"bytes"
	"encoding/json"
	"net/url"
	"strings"
)

// Providers of the web search server.
const (
	ProviderSearxng    = "searxng"
	ProviderBrave      = "brave"
	ProviderDuckDuckGo = "duckduckgo"
)

// Defaults and ranges of the settings.
const (
	DefaultMaxResults     = 8
	MinMaxResults         = 1
	MaxMaxResults         = 20
	DefaultFetchMaxBytes  = 5 << 20
	MinFetchMaxBytes      = 64 << 10
	MaxFetchMaxBytes      = 20 << 20
	DefaultCallsPerMinute = 30
	MinCallsPerMinute     = 1
	MaxCallsPerMinute     = 600
	MaxDomains            = 200
	maxImageModels        = 100
	maxSecretLen          = 4096
)

// WebSearchSettings are the settings of a builtin_web_search instance. The two
// secret fields hold sealed (enc:) values once stored.
type WebSearchSettings struct {
	Provider          string   `json:"provider"`
	SearxngURL        string   `json:"searxng_url"`
	SearxngAuthHeader string   `json:"searxng_auth_header,omitempty"`
	BraveAPIKey       string   `json:"brave_api_key,omitempty"`
	FilterMode        string   `json:"filter_mode"`
	Domains           []string `json:"domains"`
	MaxResults        int      `json:"max_results"`
	FetchMaxBytes     int64    `json:"fetch_max_bytes"`
	CallsPerMinute    int      `json:"calls_per_minute"`
	Approval          string   `json:"approval"`
}

// Filter is the instance's domain filter. The domains are normalised by
// ParseSettings, so an entry that fails to parse is skipped here.
func (s WebSearchSettings) Filter() Filter {
	f := Filter{Mode: s.FilterMode, Domains: make([]Domain, 0, len(s.Domains))}
	for _, raw := range s.Domains {
		if d, err := NormalizeDomain(raw); err == nil {
			f.Domains = append(f.Domains, d)
		}
	}
	return f
}

// ImagesSettings are the settings of a builtin_images instance.
type ImagesSettings struct {
	Models         []string `json:"models"`
	DefaultModel   string   `json:"default_model"`
	CallsPerMinute int      `json:"calls_per_minute"`
	Approval       string   `json:"approval"`
}

// ContainerSettings are the settings every container server has; the transport,
// identity and credential settings of container servers are added with them.
type ContainerSettings struct {
	CallsPerMinute int    `json:"calls_per_minute"`
	Approval       string `json:"approval"`
}

// ParseSettings decodes raw for kind, applies the defaults and validates the
// ranges. It returns a WebSearchSettings, ImagesSettings or ContainerSettings
// value with normalised domains, so marshalling the result gives the canonical
// stored form. Keys it does not know (such as the *_set flags of a masked
// document) are ignored. An empty raw is an empty object. Any failure is
// ErrSettingsInvalid, or ErrDomainInvalid for a bad filter entry; the error
// never carries a value.
func ParseSettings(kind string, raw json.RawMessage) (any, error) {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		raw = json.RawMessage("{}")
	}
	switch kind {
	case KindWebSearch:
		var s WebSearchSettings
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, ErrSettingsInvalid
		}
		return normalizeWebSearch(s)
	case KindImages:
		var s ImagesSettings
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, ErrSettingsInvalid
		}
		return normalizeImages(s)
	case KindContainer:
		var s ContainerSettings
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, ErrSettingsInvalid
		}
		var err error
		if s.CallsPerMinute, err = rangeOrDefault(s.CallsPerMinute, DefaultCallsPerMinute, MinCallsPerMinute, MaxCallsPerMinute); err != nil {
			return nil, err
		}
		if s.Approval, err = approvalOrDefault(s.Approval, ApprovalRequired); err != nil {
			return nil, err
		}
		return s, nil
	default:
		return nil, ErrSettingsInvalid
	}
}

// ApprovalOf is the approval setting of a stored settings document, the default
// of the kind when the document does not parse or does not set it.
func ApprovalOf(kind string, stored json.RawMessage) string {
	var probe struct {
		Approval string `json:"approval"`
	}
	if json.Unmarshal(stored, &probe) == nil && (probe.Approval == ApprovalAuto || probe.Approval == ApprovalRequired) {
		return probe.Approval
	}
	return defaultApproval(kind)
}

func defaultApproval(kind string) string {
	if kind == KindContainer {
		return ApprovalRequired
	}
	return ApprovalAuto
}

func approvalOrDefault(v, def string) (string, error) {
	switch v {
	case "":
		return def, nil
	case ApprovalAuto, ApprovalRequired:
		return v, nil
	default:
		return "", ErrSettingsInvalid
	}
}

// rangeOrDefault maps zero to def and checks lo..hi.
func rangeOrDefault[T ~int | ~int64](v, def, lo, hi T) (T, error) {
	if v == 0 {
		return def, nil
	}
	if v < lo || v > hi {
		return 0, ErrSettingsInvalid
	}
	return v, nil
}

func normalizeWebSearch(s WebSearchSettings) (WebSearchSettings, error) {
	var err error
	s.Provider = strings.TrimSpace(s.Provider)
	switch s.Provider {
	case ProviderSearxng, ProviderBrave, ProviderDuckDuckGo:
	default:
		return WebSearchSettings{}, ErrSettingsInvalid
	}
	s.SearxngURL = strings.TrimSpace(s.SearxngURL)
	if s.Provider == ProviderSearxng || s.SearxngURL != "" {
		if !validHTTPURL(s.SearxngURL) {
			return WebSearchSettings{}, ErrSettingsInvalid
		}
	}
	if s.FilterMode == "" {
		s.FilterMode = FilterAllowlist // fail closed: nothing is reachable until domains are listed
	}
	if s.FilterMode != FilterAllowlist && s.FilterMode != FilterBlocklist {
		return WebSearchSettings{}, ErrSettingsInvalid
	}
	if len(s.Domains) > MaxDomains {
		return WebSearchSettings{}, ErrSettingsInvalid
	}
	domains := make([]string, 0, len(s.Domains))
	seen := make(map[string]bool, len(s.Domains))
	for _, raw := range s.Domains {
		d, derr := NormalizeDomain(raw)
		if derr != nil {
			return WebSearchSettings{}, derr
		}
		if !seen[d.String()] {
			seen[d.String()] = true
			domains = append(domains, d.String())
		}
	}
	s.Domains = domains
	if s.MaxResults, err = rangeOrDefault(s.MaxResults, DefaultMaxResults, MinMaxResults, MaxMaxResults); err != nil {
		return WebSearchSettings{}, err
	}
	if s.FetchMaxBytes, err = rangeOrDefault(s.FetchMaxBytes, int64(DefaultFetchMaxBytes), int64(MinFetchMaxBytes), int64(MaxFetchMaxBytes)); err != nil {
		return WebSearchSettings{}, err
	}
	if s.CallsPerMinute, err = rangeOrDefault(s.CallsPerMinute, DefaultCallsPerMinute, MinCallsPerMinute, MaxCallsPerMinute); err != nil {
		return WebSearchSettings{}, err
	}
	if s.Approval, err = approvalOrDefault(s.Approval, ApprovalAuto); err != nil {
		return WebSearchSettings{}, err
	}
	return s, nil
}

func normalizeImages(s ImagesSettings) (ImagesSettings, error) {
	var err error
	models := make([]string, 0, len(s.Models))
	seen := make(map[string]bool, len(s.Models))
	for _, m := range s.Models {
		m = strings.TrimSpace(m)
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		models = append(models, m)
	}
	if len(models) > maxImageModels {
		return ImagesSettings{}, ErrSettingsInvalid
	}
	s.Models = models
	s.DefaultModel = strings.TrimSpace(s.DefaultModel)
	if s.DefaultModel != "" && len(models) > 0 && !seen[s.DefaultModel] {
		return ImagesSettings{}, ErrSettingsInvalid
	}
	if s.CallsPerMinute, err = rangeOrDefault(s.CallsPerMinute, DefaultCallsPerMinute, MinCallsPerMinute, MaxCallsPerMinute); err != nil {
		return ImagesSettings{}, err
	}
	if s.Approval, err = approvalOrDefault(s.Approval, ApprovalAuto); err != nil {
		return ImagesSettings{}, err
	}
	return s, nil
}

// validHTTPURL is an absolute http(s) URL with a host and no userinfo (a
// credential belongs in the auth header setting, not in the URL).
func validHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return false
	}
	return u.Scheme == "http" || u.Scheme == "https"
}
