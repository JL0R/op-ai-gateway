// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"context"
	"net/url"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Resources of container servers on /mcp (spec §16.5). Every URI becomes
// mcp+gw://<slug>/<url-escaped original URI>; resources/read maps it back.
// The single-server endpoints leave URIs unchanged. Resource subscriptions are
// not offered.

// resourceURIScheme is the scheme of the aggregate endpoint's resource URIs.
const resourceURIScheme = "mcp+gw://"

// PrefixResourceURI is the aggregate endpoint's URI of the resource uri on
// the server slug: "mcp+gw://<slug>/<url.PathEscape(uri)>".
func PrefixResourceURI(slug, uri string) string {
	return resourceURIScheme + slug + "/" + url.PathEscape(uri)
}

// SplitResourceURI inverts PrefixResourceURI. It reports false for a URI of
// another scheme, without a slug or without an original URI, or whose escaping
// is broken.
func SplitResourceURI(u string) (slug, uri string, ok bool) {
	rest, found := strings.CutPrefix(u, resourceURIScheme)
	if !found {
		return "", "", false
	}
	slug, escaped, found := strings.Cut(rest, "/")
	if !found || slug == "" || escaped == "" {
		return "", "", false
	}
	uri, err := url.PathUnescape(escaped)
	if err != nil || uri == "" {
		return "", "", false
	}
	return slug, uri, true
}

// prefixResourceTemplate is PrefixResourceURI for a URI template: the
// literal parts are escaped and the {expressions} stay, so a client expanding
// the template produces a URI SplitResourceURI maps back to the container's
// own expansion.
func prefixResourceTemplate(slug, tmpl string) string {
	var b strings.Builder
	b.WriteString(resourceURIScheme + slug + "/")
	for tmpl != "" {
		open := strings.IndexByte(tmpl, '{')
		if open < 0 {
			b.WriteString(url.PathEscape(tmpl))
			break
		}
		b.WriteString(url.PathEscape(tmpl[:open]))
		closeAt := strings.IndexByte(tmpl[open:], '}')
		if closeAt < 0 {
			b.WriteString(url.PathEscape(tmpl[open:]))
			break
		}
		b.WriteString(tmpl[open : open+closeAt+1])
		tmpl = tmpl[open+closeAt+1:]
	}
	return b.String()
}

// resourceURIFor is the URI a client sees for the container's uri.
func (s *requestScope) resourceURIFor(slug, uri string) string {
	if s.endpoint != EndpointAggregate {
		return uri
	}
	return PrefixResourceURI(slug, uri)
}

// addResources registers the container resources and templates of f with srv
// under their exposed URIs. The handlers are never reached: the resources/read
// middleware answers every read (a template-matched URI included).
func (s *requestScope) addResources(srv *mcp.Server, f remoteFeatures) {
	for _, it := range f.resources {
		cp := *it.item
		cp.URI = s.resourceURIFor(it.slug, it.item.URI)
		if u, err := url.Parse(cp.URI); err != nil || u.Scheme == "" {
			continue
		}
		srv.AddResource(&cp, unreachableRead)
	}
	for _, it := range f.templates {
		cp := *it.item
		if s.endpoint == EndpointAggregate {
			cp.URITemplate = prefixResourceTemplate(it.slug, it.item.URITemplate)
		}
		addTemplate(srv, &cp)
	}
}

// addTemplate registers t; a template the SDK refuses (it panics) is left out.
func addTemplate(srv *mcp.Server, t *mcp.ResourceTemplate) {
	defer func() { _ = recover() }()
	srv.AddResourceTemplate(t, unreachableRead)
}

func unreachableRead(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	return nil, mcp.ResourceNotFoundError("")
}

// resolveResource maps a requested URI to the container server it belongs to
// and the container's own URI.
func (s *requestScope) resolveResource(uri string) (slug, orig string, ok bool) {
	if s.endpoint != EndpointAggregate {
		return s.slug, uri, true
	}
	return SplitResourceURI(uri)
}

// readResource answers resources/read from the container.
func (g *Gateway) readResource(ctx context.Context, scope *requestScope, req *mcp.ReadResourceRequest) (mcp.Result, error) {
	notFound := mcp.ResourceNotFoundError(req.Params.URI)
	slug, orig, ok := scope.resolveResource(req.Params.URI)
	if !ok {
		return nil, notFound
	}
	srv, ok := scope.containerServer(g, slug)
	if !ok {
		return nil, notFound
	}
	var out *mcp.ReadResourceResult
	err := g.remote.passthrough(ctx, scope.principal, srv, func(ctx context.Context, s *mcp.ClientSession) error {
		var err error
		out, err = s.ReadResource(ctx, &mcp.ReadResourceParams{URI: orig})
		return err
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		return nil, notFound
	}
	res := &mcp.ReadResourceResult{Meta: out.Meta, Contents: make([]*mcp.ResourceContents, 0, len(out.Contents))}
	for _, c := range out.Contents {
		if c == nil {
			continue
		}
		cp := *c
		if cp.URI == "" {
			cp.URI = orig
		}
		cp.URI = scope.resourceURIFor(srv.Slug, cp.URI)
		res.Contents = append(res.Contents, &cp)
	}
	return res, nil
}
