// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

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
			// A URI expanded from the template reaches the container as its own.
			expanded := "mcp+gw://files/file:%2F%2F%2Fdir%2Fx_y"
			read, err = cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: expanded})
			if err != nil {
				t.Fatalf("template read: %v", err)
			}
			if read.Contents[0].URI != expanded {
				t.Fatalf("template read URI = %q", read.Contents[0].URI)
			}
			if got := seen.all(); !slices.Equal(got, []string{"read:file:///a b", "read:file:///dir/x_y"}) {
				t.Fatalf("container saw %v", got)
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
	if err == nil && len(res.Prompts) != 0 {
		t.Fatalf("service sees prompts %+v", res.Prompts)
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
