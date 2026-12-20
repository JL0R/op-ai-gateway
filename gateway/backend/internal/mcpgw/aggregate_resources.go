// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"context"
	"fmt"
	"net/url"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/routing"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Resources of container servers on /mcp (MCP Gateway §14.6). Every URI becomes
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

// SplitResourceURI inverts PrefixResourceURI for an exactly prefixed
// resource. It reports false for a URI of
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
// middleware answers every read (a template-matched URI included). One the SDK
// cannot register is left out and logged.
func (s *requestScope) addResources(g *Gateway, srv *mcp.Server, f remoteFeatures) {
	for _, it := range f.resources {
		cp := *it.item
		cp.URI = s.resourceURIFor(it.slug, it.item.URI)
		if u, err := url.Parse(cp.URI); err != nil || u.Scheme == "" {
			g.logger().Warn("mcp: resource left out, its URI is invalid", "code", "mcp.resource_uri_invalid", "server_slug", it.slug)
			continue
		}
		srv.AddResource(&cp, unreachableRead)
	}
	for _, it := range f.templates {
		cp := *it.item
		if s.endpoint == EndpointAggregate {
			cp.URITemplate = prefixResourceTemplate(it.slug, it.item.URITemplate)
		}
		if err := addTemplate(srv, &cp); err != nil {
			g.logger().Warn("mcp: resource template left out, the SDK refuses it", "code", "mcp.resource_template_invalid", "server_slug", it.slug, "error", err)
		}
	}
}

// addTemplate registers t; a template the SDK refuses (it panics) is an error.
func addTemplate(srv *mcp.Server, t *mcp.ResourceTemplate) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()
	srv.AddResourceTemplate(t, unreachableRead)
	return nil
}

func unreachableRead(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	return nil, mcp.ResourceNotFoundError("")
}

// templatePart is a literal piece of a URI template, or an {expression}.
type templatePart struct {
	text string
	expr bool
}

func splitTemplate(tmpl string) []templatePart {
	var parts []templatePart
	for tmpl != "" {
		open := strings.IndexByte(tmpl, '{')
		if open < 0 {
			parts = append(parts, templatePart{text: tmpl})
			break
		}
		if open > 0 {
			parts = append(parts, templatePart{text: tmpl[:open]})
		}
		closeAt := strings.IndexByte(tmpl[open:], '}')
		if closeAt < 0 {
			parts = append(parts, templatePart{text: tmpl[open:]})
			break
		}
		parts = append(parts, templatePart{text: tmpl[open : open+closeAt+1], expr: true})
		tmpl = tmpl[open+closeAt+1:]
	}
	return parts
}

// matchResourceTemplate maps the tail of an aggregate URI that a client
// expanded from the rewritten form of tmpl back to the container's own URI:
// the gateway's escaping of the literals is undone, and what the client
// expanded for the expressions stays exactly as sent (the container's own
// expansion would escape it the same way). It reports false when the tail does
// not have the template's shape.
func matchResourceTemplate(tail, tmpl string) (string, bool) {
	parts := splitTemplate(tmpl)
	var out strings.Builder
	pos := 0
	for i, p := range parts {
		if !p.expr {
			esc := url.PathEscape(p.text)
			if !strings.HasPrefix(tail[pos:], esc) {
				return "", false
			}
			pos += len(esc)
			out.WriteString(p.text)
			continue
		}
		n, ok := expressionLen(tail[pos:], parts, i)
		if !ok {
			return "", false
		}
		out.WriteString(tail[pos : pos+n])
		pos += n
	}
	if pos != len(tail) {
		return "", false
	}
	return out.String(), true
}

// expressionLen is how much of rest the expression parts[i] spans: up to the
// next literal (all of rest when none follows; a literal that ends the
// template must end the URI). It reports false when that literal is missing.
func expressionLen(rest string, parts []templatePart, i int) (int, bool) {
	next := nextLiteral(parts, i+1)
	if next < 0 {
		return len(rest), true
	}
	esc := url.PathEscape(parts[next].text)
	if next == len(parts)-1 {
		if !strings.HasSuffix(rest, esc) {
			return 0, false
		}
		return len(rest) - len(esc), true
	}
	idx := strings.Index(rest, esc)
	return idx, idx >= 0
}

// nextLiteral is the index of the first literal part at or after from, or -1.
func nextLiteral(parts []templatePart, from int) int {
	for j := from; j < len(parts); j++ {
		if !parts[j].expr {
			return j
		}
	}
	return -1
}

// resolveResource maps a requested URI to the container server it belongs to
// (usable by the principal, in the request's set) and the container's own URI.
// On /mcp the tail after the slug is matched against the server's cached
// resources (exactly) and resource templates, the principal's own for a
// per_user or jwt server (their literals unescaped, the
// expanded values kept as sent); a tail the cache does not explain (a cold
// cache) is unescaped as a whole.
func (g *Gateway) resolveResource(scope *requestScope, uri string) (srv routing.McpServer, cs mcpconf.ContainerSettings, orig string, ok bool) {
	if scope.endpoint != EndpointAggregate {
		srv, cs, ok = scope.containerServer(g, scope.slug)
		return srv, cs, uri, ok
	}
	rest, found := strings.CutPrefix(uri, resourceURIScheme)
	if !found {
		return srv, cs, "", false
	}
	slug, tail, found := strings.Cut(rest, "/")
	if !found || slug == "" || tail == "" {
		return srv, cs, "", false
	}
	srv, cs, ok = scope.containerServer(g, slug)
	if !ok {
		return srv, cs, "", false
	}
	l := g.remote.lists.lists(featureKey(scope.principal, srv, cs), g.now(), g.remote.o.ListTTL)
	for _, r := range l.resources {
		if url.PathEscape(r.URI) == tail {
			return srv, cs, r.URI, true
		}
	}
	for _, t := range l.templates {
		if o, ok := matchResourceTemplate(tail, t.URITemplate); ok {
			return srv, cs, o, true
		}
	}
	if _, o, ok := SplitResourceURI(uri); ok {
		return srv, cs, o, true
	}
	return srv, cs, "", false
}

// rewriteContent maps the resource URIs inside a prompt message's content
// (embedded resources and resource links) to their exposed form.
func (s *requestScope) rewriteContent(slug string, c mcp.Content) mcp.Content {
	if s.endpoint != EndpointAggregate {
		return c
	}
	switch c := c.(type) {
	case *mcp.EmbeddedResource:
		if c.Resource == nil {
			return c
		}
		cp, rc := *c, *c.Resource
		rc.URI = PrefixResourceURI(slug, rc.URI)
		cp.Resource = &rc
		return &cp
	case *mcp.ResourceLink:
		cp := *c
		cp.URI = PrefixResourceURI(slug, cp.URI)
		return &cp
	}
	return c
}

// readResource answers resources/read from the container.
func (g *Gateway) readResource(ctx context.Context, scope *requestScope, req *mcp.ReadResourceRequest) (mcp.Result, error) {
	notFound := mcp.ResourceNotFoundError(req.Params.URI)
	srv, cs, orig, ok := g.resolveResource(scope, req.Params.URI)
	if !ok {
		return nil, notFound
	}
	var out *mcp.ReadResourceResult
	err := g.featureCall(ctx, scope, "resources/read", srv, cs, func(ctx context.Context, s *mcp.ClientSession) error {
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
		switch {
		case cp.URI == "" || cp.URI == orig:
			cp.URI = req.Params.URI
		default:
			cp.URI = scope.resourceURIFor(srv.Slug, cp.URI)
		}
		res.Contents = append(res.Contents, &cp)
	}
	return res, nil
}
