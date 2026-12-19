// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpconf

import (
	"context"
	"errors"
	"net/url"
	"testing"
)

func TestNormalizeDomain(t *testing.T) {
	ok := map[string]string{
		"Example.COM": "example.com", "example.com.": "example.com", "bücher.de": "xn--bcher-kva.de",
		"example.com/docs/": "example.com/docs", "example.com/a/../b": "example.com/b", "example.com/": "example.com",
	}
	for in, want := range ok {
		d, err := NormalizeDomain(in)
		if err != nil || d.String() != want {
			t.Errorf("NormalizeDomain(%q) = %q, %v; want %q", in, d.String(), err, want)
		}
	}
	bad := []string{
		"https://example.com", "example.com:8443", "*.example.com", "u@example.com", "", "exa mple.com",
		"example.com?q=1", "example.com#x", "a..b", ".", "example.com/a\\b", "[::1]",
	}
	for _, in := range bad {
		if _, err := NormalizeDomain(in); !errors.Is(err, ErrDomainInvalid) {
			t.Errorf("NormalizeDomain(%q) err = %v, want ErrDomainInvalid", in, err)
		}
	}
}

func mustFilter(t *testing.T, mode string, entries ...string) Filter {
	t.Helper()
	f := Filter{Mode: mode}
	for _, e := range entries {
		d, err := NormalizeDomain(e)
		if err != nil {
			t.Fatal(err)
		}
		f.Domains = append(f.Domains, d)
	}
	return f
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestFilterAllows(t *testing.T) {
	allow := mustFilter(t, FilterAllowlist, "example.com/docs")
	block := mustFilter(t, FilterBlocklist, "evil.com")
	rows := []struct {
		name string
		f    Filter
		url  string
		want bool
	}{
		{"other subdomain not under entry path", allow, "https://docs.example.com/x", false},
		{"path under prefix", allow, "https://example.com/docs/a", true},
		{"subdomain with prefix", allow, "https://sub.example.com/docs", true},
		{"prefix is a segment match", allow, "https://example.com/doc", false},
		{"prefix is not a string prefix", allow, "https://example.com/docsx", false},
		{"empty allowlist allows nothing", Filter{Mode: FilterAllowlist}, "https://example.com/", false},
		{"empty blocklist allows all", Filter{Mode: FilterBlocklist}, "https://example.com/", true},
		{"blocklist blocks subdomain", block, "https://a.evil.com/", false},
		{"blocklist allows others", block, "https://good.com/", true},
		{"userinfo allowlist", mustFilter(t, FilterAllowlist, "example.com"), "https://example.com@evil.com/", false},
		{"userinfo blocklist", block, "https://u:p@good.com/", false},
		{"userinfo on the allowed host", mustFilter(t, FilterAllowlist, "example.com"), "https://u@example.com/", false},
		{"case and trailing dot", mustFilter(t, FilterAllowlist, "example.com"), "https://EXAMPLE.com./x", true},
		{"dot-dot escape", allow, "https://example.com/docs/%2e%2e/admin", false},
		{"dot-dot staying inside", allow, "https://example.com/docs/a/%2e%2e/b", true},
		{"port ignored", allow, "https://example.com:8443/docs/a", true},
		{"idna unicode entry, unicode url", mustFilter(t, FilterAllowlist, "bücher.de"), "https://bücher.de/", true},
		{"idna ascii entry, unicode url", mustFilter(t, FilterAllowlist, "xn--bcher-kva.de"), "https://bücher.de/", true},
		{"unknown mode", Filter{Mode: "x"}, "https://example.com/", false},
		{"no host", mustFilter(t, FilterBlocklist, "evil.com"), "file:///etc/passwd", false},
	}
	for _, r := range rows {
		if got := r.f.Allows(mustURL(t, r.url)); got != r.want {
			t.Errorf("%s: Allows(%s) = %v, want %v", r.name, r.url, got, r.want)
		}
	}
	if allow.Allows(nil) {
		t.Error("nil URL allowed")
	}
}

func TestExtraFiltersContext(t *testing.T) {
	ctx := context.Background()
	if ExtraFilters(ctx) != nil || ExtraFilters(WithExtraFilters(ctx)) != nil {
		t.Fatal("no filters should read nil")
	}
	a := mustFilter(t, FilterAllowlist, "example.com")
	b := mustFilter(t, FilterBlocklist, "example.com/private")
	ctx = WithExtraFilters(ctx, a)
	ctx = WithExtraFilters(ctx, b)
	got := ExtraFilters(ctx)
	if len(got) != 2 || got[0].Mode != FilterAllowlist || got[1].Mode != FilterBlocklist {
		t.Fatalf("ExtraFilters = %+v, want both in order", got)
	}
	instance := mustFilter(t, FilterAllowlist, "example.com", "other.org")
	rows := map[string]bool{
		"https://example.com/pub":     true,
		"https://example.com/private": false, // the extra blocklist narrows
		"https://other.org/":          false, // the extra allowlist narrows
		"https://unknown.net/":        false, // the instance filter refuses
	}
	for raw, want := range rows {
		if AllowsAll(mustURL(t, raw), append([]Filter{instance}, got...)...) != want {
			t.Errorf("AllowsAll(%s) != %v", raw, want)
		}
	}
	if !AllowsAll(mustURL(t, "https://x.y/")) {
		t.Error("no filters must allow")
	}
}
