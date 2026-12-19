// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpconf

import (
	"context"
	"net/url"
	"path"
	"strings"

	"golang.org/x/net/idna"
)

// Filter modes of the web search server.
const (
	FilterAllowlist = "allowlist"
	FilterBlocklist = "blocklist"
)

// Domain is one filter entry: a host (which also matches its subdomains) and an
// optional path prefix, both normalised.
type Domain struct {
	Host       string
	PathPrefix string
}

// String is the canonical text form, host plus path prefix.
func (d Domain) String() string { return d.Host + d.PathPrefix }

// NormalizeDomain parses a filter entry. The host is lower-cased, converted to
// its IDNA (A-label) form and stripped of a trailing dot; the optional path
// prefix is cleaned with path.Clean. A scheme, port, wildcard, userinfo, query,
// fragment, whitespace or backslash is ErrDomainInvalid.
func NormalizeDomain(raw string) (Domain, error) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, ":*@?#\\%") || strings.IndexFunc(s, isSpaceOrControl) >= 0 {
		return Domain{}, ErrDomainInvalid
	}
	host, rest, hasPath := strings.Cut(s, "/")
	host = strings.TrimSuffix(host, ".")
	ascii, ok := hostToASCII(host)
	if !ok {
		return Domain{}, ErrDomainInvalid
	}
	d := Domain{Host: ascii}
	if hasPath {
		if p := path.Clean("/" + rest); p != "/" {
			d.PathPrefix = p
		}
	}
	return d, nil
}

func isSpaceOrControl(r rune) bool { return r <= ' ' || r == 0x7f }

// hostToASCII lower-cases host and converts it to the IDNA A-label form. It
// accepts only letters, digits, hyphens and dots (so an IP literal in IPv4 form
// passes, an IPv6 literal does not) and refuses empty labels.
func hostToASCII(host string) (string, bool) {
	if host == "" {
		return "", false
	}
	ascii, err := idna.Lookup.ToASCII(strings.ToLower(host))
	if err != nil || ascii == "" {
		return "", false
	}
	for _, label := range strings.Split(ascii, ".") {
		if label == "" {
			return "", false
		}
	}
	for _, r := range ascii {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' && r != '.' {
			return "", false
		}
	}
	return ascii, true
}

// Filter is the domain filter of one server instance (or one client request).
type Filter struct {
	Mode    string
	Domains []Domain
}

// Allows reports whether the filter lets u through. The URL side is normalised
// first so a spelling trick cannot step around an entry: a URL with userinfo is
// refused in both modes, the host is case-folded, stripped of a trailing dot and
// converted to IDNA form, the port is ignored, and the decoded path is cleaned
// (so %2e%2e is resolved) before a path prefix is compared. An unknown mode
// allows nothing; an empty allowlist allows nothing, an empty blocklist
// everything.
func (f Filter) Allows(u *url.URL) bool {
	if u == nil || u.User != nil {
		return false
	}
	host, ok := hostToASCII(strings.TrimSuffix(u.Hostname(), "."))
	if !ok {
		return false
	}
	p := path.Clean("/" + u.Path)
	matched := false
	for _, d := range f.Domains {
		if d.matches(host, p) {
			matched = true
			break
		}
	}
	switch f.Mode {
	case FilterAllowlist:
		return matched
	case FilterBlocklist:
		return !matched
	default:
		return false
	}
}

func (d Domain) matches(host, cleanPath string) bool {
	if host != d.Host && !strings.HasSuffix(host, "."+d.Host) {
		return false
	}
	return d.PathPrefix == "" || cleanPath == d.PathPrefix || strings.HasPrefix(cleanPath, d.PathPrefix+"/")
}

// AllowsAll reports whether every filter lets u through; no filter allows it.
func AllowsAll(u *url.URL, fs ...Filter) bool {
	for _, f := range fs {
		if !f.Allows(u) {
			return false
		}
	}
	return true
}

type extraFiltersKey struct{}

// WithExtraFilters returns a context that carries fs in addition to any filter
// already there: the client's domain narrowing (hosted search) can only add
// restrictions, never lift one. No filter returns ctx unchanged.
func WithExtraFilters(ctx context.Context, fs ...Filter) context.Context {
	if len(fs) == 0 {
		return ctx
	}
	all := append(append([]Filter(nil), ExtraFilters(ctx)...), fs...)
	return context.WithValue(ctx, extraFiltersKey{}, all)
}

// ExtraFilters returns the filters WithExtraFilters stored; nil when there are none.
func ExtraFilters(ctx context.Context) []Filter {
	fs, _ := ctx.Value(extraFiltersKey{}).([]Filter)
	return fs
}
