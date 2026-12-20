// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var bothEras = []string{protoOld, protoModern}

// seenLog records what the container saw.
type seenLog struct {
	mu   sync.Mutex
	list []string
}

func (s *seenLog) add(v string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.list = append(s.list, v)
}

func (s *seenLog) all() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.list)
}

// offerFeatures gives the container behind e two prompts, a resource with a
// space in its URI and a resource template; the handlers record the bare
// names and URIs they get.
func offerFeatures(e *remoteEnv) *seenLog {
	seen := &seenLog{}
	for _, name := range []string{"zeta", "alpha"} {
		e.router.server.AddPrompt(&mcp.Prompt{Name: name, Description: "the " + name + " prompt"},
			func(_ context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
				seen.add("prompt:" + req.Params.Name + ":" + req.Params.Arguments["who"])
				return &mcp.GetPromptResult{Messages: []*mcp.PromptMessage{{Role: "user", Content: &mcp.TextContent{Text: "hi " + req.Params.Name}}}}, nil
			})
	}
	read := func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		seen.add("read:" + req.Params.URI)
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: req.Params.URI, MIMEType: "text/plain", Text: "body of " + req.Params.URI}}}, nil
	}
	e.router.server.AddResource(&mcp.Resource{URI: "file:///a b", Name: "a b", MIMEType: "text/plain"}, read)
	e.router.server.AddResourceTemplate(&mcp.ResourceTemplate{URITemplate: "file:///dir/{name}", Name: "dir"}, read)
	return seen
}

func TestPromptsAggregated(t *testing.T) {
	for _, version := range bothEras {
		t.Run(version, func(t *testing.T) {
			e := newRemoteEnv(t, `{}`, nil, "echo")
			seen := offerFeatures(e)
			cs := e.connect(t, "tokA", "/mcp", version, nil, nil)
			res, err := cs.ListPrompts(context.Background(), nil)
			if err != nil {
				t.Fatalf("prompts/list: %v", err)
			}
			var names []string
			for _, p := range res.Prompts {
				names = append(names, p.Name)
			}
			if !slices.Equal(names, []string{"files_alpha", "files_zeta"}) {
				t.Fatalf("prompts = %v", names)
			}
			got, err := cs.GetPrompt(context.Background(), &mcp.GetPromptParams{Name: "files_alpha", Arguments: map[string]string{"who": "me"}})
			if err != nil {
				t.Fatalf("prompts/get: %v", err)
			}
			if tc, ok := got.Messages[0].Content.(*mcp.TextContent); !ok || tc.Text != "hi alpha" {
				t.Fatalf("prompt result = %+v", got.Messages[0].Content)
			}
			if !slices.Contains(seen.all(), "prompt:alpha:me") {
				t.Fatalf("container saw %v, want the bare name", seen.all())
			}
			if _, err := cs.GetPrompt(context.Background(), &mcp.GetPromptParams{Name: "nope_alpha"}); !isRPCCode(err, jsonrpc.CodeInvalidParams) {
				t.Fatalf("unknown server prefix: %v", err)
			}
			if _, err := cs.GetPrompt(context.Background(), &mcp.GetPromptParams{Name: "alpha"}); !isRPCCode(err, jsonrpc.CodeInvalidParams) {
				t.Fatalf("unprefixed name on /mcp: %v", err)
			}

			single := e.connect(t, "tokA", "/mcp/files", version, nil, nil)
			res, err = single.ListPrompts(context.Background(), nil)
			if err != nil {
				t.Fatalf("single prompts/list: %v", err)
			}
			names = nil
			for _, p := range res.Prompts {
				names = append(names, p.Name)
			}
			if !slices.Equal(names, []string{"alpha", "zeta"}) {
				t.Fatalf("single-server prompts = %v", names)
			}
			if _, err := single.GetPrompt(context.Background(), &mcp.GetPromptParams{Name: "zeta"}); err != nil {
				t.Fatalf("single prompts/get: %v", err)
			}
		})
	}
}

func isRPCCode(err error, code int64) bool {
	var je *jsonrpc.Error
	return errors.As(err, &je) && je.Code == code
}

// isResourceNotFound reports the SDK's resource-not-found error.
func isResourceNotFound(err error) bool {
	var je *jsonrpc.Error
	return errors.As(err, &je) && je.Message == "Resource not found"
}

func TestResourcesURIRewrite(t *testing.T) {
	const orig = "file:///a b"
	const prefixed = "mcp+gw://files/file:%2F%2F%2Fa%20b"
	if got := PrefixResourceURI("files", orig); got != prefixed {
		t.Fatalf("PrefixResourceURI = %q, want %q", got, prefixed)
	}
	if slug, uri, ok := SplitResourceURI(prefixed); !ok || slug != "files" || uri != orig {
		t.Fatalf("SplitResourceURI = %q %q %v", slug, uri, ok)
	}
	for _, bad := range []string{"file:///a", "mcp+gw://", "mcp+gw://files", "mcp+gw:///x", "mcp+gw://files/", "mcp+gw://files/%zz"} {
		if _, _, ok := SplitResourceURI(bad); ok {
			t.Errorf("SplitResourceURI(%q) ok", bad)
		}
	}
	for _, version := range bothEras {
		t.Run(version, func(t *testing.T) {
			e := newRemoteEnv(t, `{}`, nil, "echo")
			seen := offerFeatures(e)
			ctx := context.Background()
			cs := e.connect(t, "tokA", "/mcp", version, nil, nil)
			list, err := cs.ListResources(ctx, nil)
			if err != nil {
				t.Fatalf("resources/list: %v", err)
			}
			if len(list.Resources) != 1 || list.Resources[0].URI != prefixed {
				t.Fatalf("resources = %+v", list.Resources)
			}
			tmpls, err := cs.ListResourceTemplates(ctx, nil)
			if err != nil {
				t.Fatalf("resources/templates/list: %v", err)
			}
			wantTmpl := "mcp+gw://files/file:%2F%2F%2Fdir%2F{name}"
			if len(tmpls.ResourceTemplates) != 1 || tmpls.ResourceTemplates[0].URITemplate != wantTmpl {
				t.Fatalf("templates = %+v", tmpls.ResourceTemplates)
			}
			read, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: prefixed})
			if err != nil {
				t.Fatalf("resources/read: %v", err)
			}
			if len(read.Contents) != 1 || read.Contents[0].URI != prefixed || read.Contents[0].Text != "body of "+orig {
				t.Fatalf("read = %+v", read.Contents[0])
			}
			// A URI expanded from the template reaches the container as its own
			// expansion: the values keep the client's escaping (a space, a
			// slash, a percent sign and non-ASCII text all stay escaped).
			values := []string{"x%20y", "a%2Fb", "100%25", "%C3%A4%C3%B6", "plain"}
			var want []string
			want = append(want, "read:file:///a b")
			for _, v := range values {
				expanded := "mcp+gw://files/file:%2F%2F%2Fdir%2F" + v
				read, err = cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: expanded})
				if err != nil {
					t.Fatalf("template read %s: %v", v, err)
				}
				if read.Contents[0].URI != expanded {
					t.Fatalf("template read URI = %q, want %q", read.Contents[0].URI, expanded)
				}
				want = append(want, "read:file:///dir/"+v)
			}
			if got := seen.all(); !slices.Equal(got, want) {
				t.Fatalf("container saw %v, want %v", got, want)
			}
			for _, bad := range []string{orig, "mcp+gw://other/" + orig} {
				if _, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: bad}); !isResourceNotFound(err) {
					t.Fatalf("read %q: %v, want resource not found", bad, err)
				}
			}

			single := e.connect(t, "tokA", "/mcp/files", version, nil, nil)
			list, err = single.ListResources(ctx, nil)
			if err != nil || len(list.Resources) != 1 || list.Resources[0].URI != orig {
				t.Fatalf("single-server resources = %+v, %v", list, err)
			}
			tmpls, err = single.ListResourceTemplates(ctx, nil)
			if err != nil || len(tmpls.ResourceTemplates) != 1 || tmpls.ResourceTemplates[0].URITemplate != "file:///dir/{name}" {
				t.Fatalf("single-server templates = %+v, %v", tmpls, err)
			}
			read, err = single.ReadResource(ctx, &mcp.ReadResourceParams{URI: orig})
			if err != nil || read.Contents[0].URI != orig {
				t.Fatalf("single-server read = %+v, %v", read, err)
			}
		})
	}
}

func TestCompletionRoutesByPrefixedRef(t *testing.T) {
	for _, version := range bothEras {
		t.Run(version, func(t *testing.T) {
			e := newRemoteEnv(t, `{}`, nil, "echo")
			offerFeatures(e)
			seen := &seenLog{}
			e.router.mu.Lock()
			e.router.onComplete = func(p *mcp.CompleteParams) []string {
				seen.add(p.Ref.Type + ":" + p.Ref.Name + p.Ref.URI + ":" + p.Argument.Value)
				return []string{"v1"}
			}
			e.router.mu.Unlock()
			ctx := context.Background()
			cs := e.connect(t, "tokA", "/mcp", version, nil, nil)
			if _, err := cs.ListPrompts(ctx, nil); err != nil { // the first list
				t.Fatal(err)
			}
			res, err := cs.Complete(ctx, &mcp.CompleteParams{
				Ref:      &mcp.CompleteReference{Type: "ref/prompt", Name: "files_alpha"},
				Argument: mcp.CompleteParamsArgument{Name: "who", Value: "a"},
			})
			if err != nil || !slices.Equal(res.Completion.Values, []string{"v1"}) {
				t.Fatalf("prompt completion = %+v, %v", res, err)
			}
			_, err = cs.Complete(ctx, &mcp.CompleteParams{
				Ref:      &mcp.CompleteReference{Type: "ref/resource", URI: "mcp+gw://files/file:%2F%2F%2Fdir%2F{name}"},
				Argument: mcp.CompleteParamsArgument{Name: "name", Value: "b"},
			})
			if err != nil {
				t.Fatalf("resource completion: %v", err)
			}
			if got := seen.all(); !slices.Equal(got, []string{"ref/prompt:alpha:a", "ref/resource:file:///dir/{name}:b"}) {
				t.Fatalf("container saw %v", got)
			}
			_, err = cs.Complete(ctx, &mcp.CompleteParams{
				Ref:      &mcp.CompleteReference{Type: "ref/prompt", Name: "nope_alpha"},
				Argument: mcp.CompleteParamsArgument{Name: "who", Value: "a"},
			})
			if !isRPCCode(err, jsonrpc.CodeInvalidParams) {
				t.Fatalf("unknown reference: %v", err)
			}
		})
	}
}

func TestNoSubscribeCapability(t *testing.T) {
	e := newRemoteEnv(t, `{}`, nil, "echo")
	offerFeatures(e)
	for _, version := range bothEras {
		cs := e.connect(t, "tokA", "/mcp", version, nil, nil)
		_, _ = cs.ListResources(context.Background(), nil)
		cs = e.connect(t, "tokA", "/mcp", version, nil, nil)
		caps := cs.InitializeResult().Capabilities
		if caps.Resources == nil || caps.Resources.Subscribe {
			t.Fatalf("%s: resources capability = %+v, want present without subscribe", version, caps.Resources)
		}
		if version == protoOld {
			if err := cs.Subscribe(context.Background(), &mcp.SubscribeParams{URI: "mcp+gw://files/x"}); err == nil {
				t.Fatalf("%s: subscribe succeeded", version)
			}
		}
	}
}

func TestCapabilitiesAdvertiseOnlyWhenPresent(t *testing.T) {
	for _, version := range bothEras {
		t.Run(version, func(t *testing.T) {
			// Built-ins only.
			e := newTestEnv(t, nil)
			e.dir.set("tokA", server("srv_1", "one"))
			caps := e.connect(t, "tokA", "/mcp", version, nil, nil).InitializeResult().Capabilities
			if caps.Tools == nil || caps.Prompts != nil || caps.Resources != nil || caps.Completions != nil {
				t.Fatalf("built-ins only: capabilities = %+v", caps)
			}

			// A container server with prompts and resources, once listed.
			r := newRemoteEnv(t, `{}`, nil, "echo")
			offerFeatures(r)
			warm := r.connect(t, "tokA", "/mcp", version, nil, nil)
			_, _ = warm.ListPrompts(context.Background(), nil)
			caps = r.connect(t, "tokA", "/mcp", version, nil, nil).InitializeResult().Capabilities
			if caps.Prompts == nil || caps.Resources == nil || caps.Completions == nil {
				t.Fatalf("with features: capabilities = %+v", caps)
			}

			// A container server that offers tools only, once listed.
			plain := newRemoteEnv(t, `{}`, nil, "echo")
			plain.router.server.RemovePrompts()
			warm = plain.connect(t, "tokA", "/mcp", version, nil, nil)
			if got := listNames(t, warm); !slices.Equal(got, []string{"files_echo"}) {
				t.Fatalf("tools = %v", got)
			}
			caps = plain.connect(t, "tokA", "/mcp", version, nil, nil).InitializeResult().Capabilities
			if caps.Prompts != nil || caps.Resources != nil {
				t.Fatalf("tools only: capabilities = %+v", caps)
			}
		})
	}
}

// TestNeverListedServerMayOfferFeatures: an initialize that runs before a
// server's first list cannot know what it offers, so it advertises prompts and
// resources; the list that follows is empty for a tools-only server and the
// next connection no longer advertises them.
func TestNeverListedServerMayOfferFeatures(t *testing.T) {
	e := newRemoteEnv(t, `{}`, nil, "echo")
	cs := e.connect(t, "tokA", "/mcp", protoOld, nil, nil)
	caps := cs.InitializeResult().Capabilities
	if caps.Prompts == nil || caps.Resources == nil {
		t.Fatalf("never listed: capabilities = %+v, want prompts and resources", caps)
	}
	res, err := cs.ListPrompts(context.Background(), nil)
	if err != nil || len(res.Prompts) != 0 {
		t.Fatalf("prompts = %+v, %v", res, err)
	}
	caps = e.connect(t, "tokA", "/mcp", protoOld, nil, nil).InitializeResult().Capabilities
	if caps.Prompts != nil || caps.Resources != nil {
		t.Fatalf("after the list: capabilities = %+v", caps)
	}
}

// TestFeaturesComeFromTheCache: a fresh cache answers prompts, resources and
// templates lists without asking the container again, and a get or read is
// never preceded by a list.
func TestFeaturesComeFromTheCache(t *testing.T) {
	e := newRemoteEnv(t, `{}`, nil, "echo")
	offerFeatures(e)
	cs := e.connect(t, "tokA", "/mcp", protoOld, nil, nil)
	ctx := context.Background()
	_, _ = cs.ListPrompts(ctx, nil)
	lists := func() int {
		return e.router.count("prompts/list") + e.router.count("resources/list") + e.router.count("resources/templates/list") + e.router.count("tools/list")
	}
	first := lists()
	for i := 0; i < 3; i++ {
		_, _ = cs.ListPrompts(ctx, nil)
		_, _ = cs.ListResources(ctx, nil)
		_, _ = cs.ListResourceTemplates(ctx, nil)
		_, _ = cs.GetPrompt(ctx, &mcp.GetPromptParams{Name: "files_alpha"})
		_, _ = cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: PrefixResourceURI("files", "file:///a b")})
	}
	if got := lists(); got != first {
		t.Fatalf("list requests went from %d to %d", first, got)
	}
	if first != 4 {
		t.Fatalf("first refresh sent %d list requests, want 4 (tools, prompts, resources, templates)", first)
	}
}

func TestPerUserFeaturesHiddenFromServices(t *testing.T) {
	e := newRemoteEnv(t, `{"identity":"per_user"}`, nil, "echo")
	offerFeatures(e)
	ctx := context.Background()
	user := e.connect(t, "tokA", "/mcp", protoOld, nil, nil)
	res, err := user.ListPrompts(ctx, nil)
	if err != nil || len(res.Prompts) != 2 {
		t.Fatalf("user prompts = %+v, %v", res, err)
	}
	svc := e.connect(t, "tokS", "/mcp", protoOld, nil, nil)
	res, err = svc.ListPrompts(ctx, nil)
	if err != nil || len(res.Prompts) != 0 {
		t.Fatalf("service prompts/list = %+v, %v; want an empty list", res, err)
	}
	if _, err := svc.GetPrompt(ctx, &mcp.GetPromptParams{Name: "files_alpha"}); !isRPCCode(err, jsonrpc.CodeInvalidParams) {
		t.Fatalf("service prompts/get: %v", err)
	}
	if _, err := svc.ReadResource(ctx, &mcp.ReadResourceParams{URI: PrefixResourceURI("files", "file:///a b")}); !isResourceNotFound(err) {
		t.Fatalf("service resources/read: %v", err)
	}
}

func TestFeatureCallsReportUnavailable(t *testing.T) {
	e := newRemoteEnv(t, `{}`, nil, "echo")
	offerFeatures(e)
	cs := e.connect(t, "tokA", "/mcp", protoOld, nil, nil)
	ctx := context.Background()
	if _, err := cs.ListPrompts(ctx, nil); err != nil {
		t.Fatal(err)
	}
	e.router.setInject(func(*http.Request, string) (int, string, string) {
		return http.StatusServiceUnavailable, "container.unavailable", "start_timeout"
	})
	e.router.restart()
	_, err := cs.GetPrompt(ctx, &mcp.GetPromptParams{Name: "files_alpha"})
	var je *jsonrpc.Error
	if !errors.As(err, &je) || !strings.Contains(je.Message, "container_unavailable: start_timeout") {
		t.Fatalf("prompts/get while unavailable: %v", err)
	}
	_, err = cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: PrefixResourceURI("files", "file:///a b")})
	if !errors.As(err, &je) || !strings.Contains(je.Message, "container_unavailable: start_timeout") {
		t.Fatalf("resources/read while unavailable: %v", err)
	}
}

func TestPeekListWaitCoversFeatureCalls(t *testing.T) {
	post := func(endpoint, slug, body string) listWait {
		r, _ := http.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		return peekListWait(r, endpoint, slug)
	}
	for method, want := range map[string]bool{"prompts/list": true, "resources/list": true, "resources/templates/list": true, "tools/list": true, "initialize": false, "ping": false} {
		if got := post(EndpointAggregate, "", `{"jsonrpc":"2.0","id":1,"method":"`+method+`"}`).all; got != want {
			t.Errorf("%s: all = %v, want %v", method, got, want)
		}
	}
	cases := []struct{ endpoint, slug, body, want string }{
		{EndpointAggregate, "", `{"method":"prompts/get","params":{"name":"files_alpha"}}`, "files"},
		{EndpointAggregate, "", `{"method":"resources/read","params":{"uri":"mcp+gw://files/file:%2F%2F%2Fa"}}`, "files"},
		{EndpointAggregate, "", `{"method":"completion/complete","params":{"ref":{"type":"ref/prompt","name":"files_alpha"}}}`, "files"},
		{EndpointAggregate, "", `{"method":"completion/complete","params":{"ref":{"type":"ref/resource","uri":"mcp+gw://files/x"}}}`, "files"},
		{EndpointServer, "files", `{"method":"resources/read","params":{"uri":"file:///a"}}`, "files"},
		{EndpointAggregate, "", `{"method":"resources/read","params":{"uri":"file:///a"}}`, ""},
	}
	for _, c := range cases {
		if got := post(c.endpoint, c.slug, c.body).slug; got != c.want {
			t.Errorf("%s: slug = %q, want %q", c.body, got, c.want)
		}
	}
}

func TestMatchResourceTemplate(t *testing.T) {
	cases := []struct{ tail, tmpl, want string }{
		{"file:%2F%2F%2Fdir%2Fx%20y", "file:///dir/{name}", "file:///dir/x%20y"},
		{"file:%2F%2F%2Fdir%2Fa%2Fb%2Fc", "file:///dir/{+path}", "file:///dir/a%2Fb%2Fc"},
		{"db:%2F%2Fh%2F7%2Frows", "db://h/{id}/rows", "db://h/7/rows"},
		{"db:%2F%2Fh%2Fa%252Fb%2Frows", "db://h/{id}/rows", "db://h/a%252Fb/rows"},
		{"file:%2F%2F%2Fdir%2F{name}", "file:///dir/{name}", "file:///dir/{name}"},
	}
	for _, c := range cases {
		got, ok := matchResourceTemplate(c.tail, c.tmpl)
		if !ok || got != c.want {
			t.Errorf("match(%q, %q) = %q, %v; want %q", c.tail, c.tmpl, got, ok, c.want)
		}
	}
	for _, c := range [][2]string{{"other%2Fx", "file:///dir/{name}"}, {"db:%2F%2Fh%2F7%2Fcols", "db://h/{id}/rows"}} {
		if got, ok := matchResourceTemplate(c[0], c[1]); ok {
			t.Errorf("match(%q, %q) = %q, want no match", c[0], c[1], got)
		}
	}
}

// TestPromptMessageResourceURIsRewritten: an embedded resource and a
// resource link inside a prompt message get the exposed URI on /mcp and keep
// their own on the single-server endpoint.
func TestPromptMessageResourceURIsRewritten(t *testing.T) {
	e := newRemoteEnv(t, `{}`, nil, "echo")
	e.router.server.AddPrompt(&mcp.Prompt{Name: "docs"}, func(context.Context, *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		return &mcp.GetPromptResult{Messages: []*mcp.PromptMessage{
			{Role: "user", Content: &mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: "file:///a b", Text: "x"}}},
			{Role: "user", Content: &mcp.ResourceLink{URI: "file:///c", Name: "c"}},
		}}, nil
	})
	ctx := context.Background()
	uris := func(res *mcp.GetPromptResult) []string {
		var out []string
		for _, m := range res.Messages {
			switch c := m.Content.(type) {
			case *mcp.EmbeddedResource:
				out = append(out, c.Resource.URI)
			case *mcp.ResourceLink:
				out = append(out, c.URI)
			}
		}
		return out
	}
	agg := e.connect(t, "tokA", "/mcp", protoOld, nil, nil)
	_, _ = agg.ListPrompts(ctx, nil)
	res, err := agg.GetPrompt(ctx, &mcp.GetPromptParams{Name: "files_docs"})
	if err != nil {
		t.Fatal(err)
	}
	if got := uris(res); !slices.Equal(got, []string{PrefixResourceURI("files", "file:///a b"), PrefixResourceURI("files", "file:///c")}) {
		t.Fatalf("aggregate URIs = %v", got)
	}
	single := e.connect(t, "tokA", "/mcp/files", protoOld, nil, nil)
	res, err = single.GetPrompt(ctx, &mcp.GetPromptParams{Name: "docs"})
	if err != nil {
		t.Fatal(err)
	}
	if got := uris(res); !slices.Equal(got, []string{"file:///a b", "file:///c"}) {
		t.Fatalf("single-server URIs = %v", got)
	}
}

// TestUnlistableServerStopsAdvertising: a server that never lists
// successfully advertises prompts and resources only until its first refresh
// has reached the router.
func TestUnlistableServerStopsAdvertising(t *testing.T) {
	e := newRemoteEnv(t, `{}`, nil, "echo")
	e.router.setInject(func(*http.Request, string) (int, string, string) {
		return http.StatusServiceUnavailable, "container.unavailable", "start_timeout"
	})
	first := e.connect(t, "tokA", "/mcp", protoOld, nil, nil)
	if c := first.InitializeResult().Capabilities; c.Prompts == nil || c.Resources == nil {
		t.Fatalf("before any refresh: %+v", c)
	}
	_ = listNames(t, first) // waits for the failing first list
	waitIdle(t, e.g)
	if c := e.connect(t, "tokA", "/mcp", protoOld, nil, nil).InitializeResult().Capabilities; c.Prompts != nil || c.Resources != nil || c.Completions != nil {
		t.Fatalf("after a failed refresh: %+v", c)
	}
}

func TestFeatureCallsAreRateLimited(t *testing.T) {
	e := newRemoteEnv(t, `{}`, nil, "echo")
	offerFeatures(e)
	e.g.o.Settings = func(routing.McpServer) (int, string) { return 2, "" }
	ctx := context.Background()
	cs := e.connect(t, "tokA", "/mcp", protoOld, nil, nil)
	_, _ = cs.ListPrompts(ctx, nil)
	for i := 0; i < 2; i++ {
		if _, err := cs.GetPrompt(ctx, &mcp.GetPromptParams{Name: "files_alpha"}); err != nil {
			t.Fatalf("get %d: %v", i, err)
		}
	}
	_, err := cs.GetPrompt(ctx, &mcp.GetPromptParams{Name: "files_alpha"})
	var je *jsonrpc.Error
	if !errors.As(err, &je) || !strings.HasPrefix(je.Message, "rate_limited: retry after") {
		t.Fatalf("third call: %v", err)
	}
	// The bucket is the server's, shared with tools/call; none of these calls
	// was written to the call log.
	if res, _ := callText(t, cs, "files_echo"); res == nil || !res.IsError {
		t.Fatalf("tools/call over the shared limit: %+v", res)
	}
	for _, row := range e.calls.all() {
		if row.Tool == "alpha" || row.Tool == "files_alpha" {
			t.Fatalf("feature call recorded: %+v", row)
		}
	}
	if !strings.Contains(e.logs.String(), "mcp feature call") {
		t.Fatal("no structured log line for a feature call")
	}
}

func TestContainerErrorsPassThroughOnFeatureCalls(t *testing.T) {
	e := newRemoteEnv(t, `{}`, nil, "echo")
	offerFeatures(e)
	ctx := context.Background()
	cs := e.connect(t, "tokA", "/mcp", protoOld, nil, nil)
	_, _ = cs.ListPrompts(ctx, nil)
	// A prompt the container does not know: its own -32602 comes back.
	_, err := cs.GetPrompt(ctx, &mcp.GetPromptParams{Name: "files_missing"})
	var je *jsonrpc.Error
	if !errors.As(err, &je) || je.Code != jsonrpc.CodeInvalidParams || !strings.Contains(je.Message, `unknown prompt "missing"`) {
		t.Fatalf("container error = %v", err)
	}
}

func TestFeatureCallsReportMissingCredentials(t *testing.T) {
	e := newRemoteEnv(t, perUserSettings, nil, "echo")
	offerFeatures(e)
	ctx := context.Background()
	cs := e.connect(t, "tokA", "/mcp", protoOld, nil, nil)
	_, _ = cs.ListPrompts(ctx, nil)
	e.ienv.setMissing(true)
	_, err := cs.GetPrompt(ctx, &mcp.GetPromptParams{Name: "files_alpha"})
	var je *jsonrpc.Error
	if !errors.As(err, &je) || !strings.HasPrefix(je.Message, "credentials_missing") {
		t.Fatalf("prompts/get without credentials: %v", err)
	}
}

// TestPromptsResourcesNeverAdvertiseListChanged: the gateway does not signal
// prompt or resource list changes, so the capabilities say so; a failing
// sub-list keeps the previous list.
func TestFeatureCapabilitiesAndStaleSubLists(t *testing.T) {
	e := newRemoteEnv(t, `{}`, nil, "echo")
	offerFeatures(e)
	ctx := context.Background()
	cs := e.connect(t, "tokA", "/mcp", protoOld, nil, nil)
	if res, err := cs.ListPrompts(ctx, nil); err != nil || len(res.Prompts) != 2 {
		t.Fatalf("prompts = %+v, %v", res, err)
	}
	caps := e.connect(t, "tokA", "/mcp", protoOld, nil, nil).InitializeResult().Capabilities
	if caps.Prompts == nil || caps.Prompts.ListChanged || caps.Resources == nil || caps.Resources.ListChanged || caps.Resources.Subscribe {
		t.Fatalf("capabilities = %+v %+v", caps.Prompts, caps.Resources)
	}
	// The prompt list fails on the next refresh; tools succeed.
	e.router.setInject(func(_ *http.Request, rpc string) (int, string, string) {
		if rpc == "prompts/list" {
			return http.StatusServiceUnavailable, "container.unavailable", "start_timeout"
		}
		return 0, "", ""
	})
	e.clock.advance(11 * time.Minute)
	_, _ = cs.ListPrompts(ctx, nil) // starts the refresh in the background
	waitIdle(t, e.g)
	if res, err := cs.ListPrompts(ctx, nil); err != nil || len(res.Prompts) != 2 {
		t.Fatalf("prompts after a failed sub-list = %+v, %v", res, err)
	}
}

// featureServer is a container MCP server whose tools are the same for
// everyone and whose prompt, resource and template are named after who, as a
// server that lists each user's own data would.
func featureServer(who string) http.Handler {
	s := mcp.NewServer(&mcp.Implementation{Name: "fake-container", Version: "1"}, nil)
	s.AddTool(&mcp.Tool{Name: "echo", InputSchema: json.RawMessage(`{"type":"object"}`)},
		func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
		})
	s.AddPrompt(&mcp.Prompt{Name: "notes-" + who}, func(context.Context, *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		return &mcp.GetPromptResult{}, nil
	})
	read := func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: req.Params.URI, Text: who}}}, nil
	}
	s.AddResource(&mcp.Resource{URI: "repo://" + who + "/secret", Name: "secret-" + who}, read)
	s.AddResourceTemplate(&mcp.ResourceTemplate{URITemplate: "repo://" + who + "/{name}", Name: "repo-" + who}, read)
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s },
		&mcp.StreamableHTTPOptions{Stateless: true, DisableLocalhostProtection: true})
}

// TestPerPrincipalFeatureListsStayPrivate: the prompts, resources and resource
// templates of a per_user or jwt server are listed per principal. The tool
// list stays shared (the template instance), but no user ever sees another
// user's prompt, resource or template.
func TestPerPrincipalFeatureListsStayPrivate(t *testing.T) {
	for _, tc := range []struct{ name, settings string }{
		{"per_user", `{"identity":"per_user"}`},
		{"jwt", `{"identity":"jwt"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRemoteEnv(t, tc.settings, nil, "echo")
			byUser := map[string]http.Handler{"u1": featureServer("u1"), "u2": featureServer("u2")}
			e.router.mu.Lock()
			e.router.pick = func(r *http.Request, env map[string]string) http.Handler {
				if env != nil {
					return byUser[env["OP_USER_ID"]]
				}
				for user, h := range byUser {
					if strings.Contains(r.Header.Get(mcpAuthHeader), "user:"+user+".") {
						return h
					}
				}
				return featureServer("nobody")
			}
			e.router.mu.Unlock()
			ctx := context.Background()
			check := func(token, own, other string) {
				t.Helper()
				cs := e.connect(t, token, "/mcp", protoOld, nil, nil)
				if got := listNames(t, cs); !slices.Equal(got, []string{"files_echo"}) {
					t.Fatalf("%s tools = %v", token, got)
				}
				prompts, err := cs.ListPrompts(ctx, nil)
				if err != nil || len(prompts.Prompts) != 1 || prompts.Prompts[0].Name != "files_notes-"+own {
					t.Fatalf("%s prompts = %+v, %v", token, prompts, err)
				}
				res, err := cs.ListResources(ctx, nil)
				if err != nil || len(res.Resources) != 1 || res.Resources[0].Name != "secret-"+own {
					t.Fatalf("%s resources = %+v, %v", token, res, err)
				}
				tpl, err := cs.ListResourceTemplates(ctx, nil)
				if err != nil || len(tpl.ResourceTemplates) != 1 || tpl.ResourceTemplates[0].Name != "repo-"+own {
					t.Fatalf("%s templates = %+v, %v", token, tpl, err)
				}
				for _, r := range res.Resources {
					if strings.Contains(r.URI, other) {
						t.Fatalf("%s sees %s's resource %q", token, other, r.URI)
					}
				}
				read, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: PrefixResourceURI("files", "repo://"+own+"/x")})
				if err != nil || len(read.Contents) != 1 || read.Contents[0].Text != own {
					t.Fatalf("%s read = %+v, %v", token, read, err)
				}
			}
			check("tokA", "u1", "u2")
			check("tokB", "u2", "u1")
			check("tokA", "u1", "u2")
		})
	}
}
